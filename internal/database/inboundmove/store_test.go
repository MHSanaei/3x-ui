package inboundmove_test

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func openMoveDB(t *testing.T) string {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("inbound_move")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	path := filepath.Join(t.TempDir(), "inbound-move.db")
	dbtest.InitDB(t, path)
	return path
}

func newPlan(t *testing.T) inboundmove.Plan {
	t.Helper()
	db := database.GetDB()
	inbound := model.Inbound{Tag: "move-source", Port: 443, Settings: `{"clients":[]}`}
	dest := model.Node{Name: "destination", Address: "192.0.2.1", Port: 2053, Enable: true, Guid: uuid.NewString()}
	for _, row := range []any{&inbound, &dest} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	return inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, DestinationNodeID: dest.Id,
		SnapshotDigest: strings.Repeat("a", 64),
	}
}

func TestPostgresRejectsStaleInboundMoveEpochs(t *testing.T) {
	openMoveDB(t)
	db := database.GetDB()
	if db.Name() != database.DialectPostgres {
		t.Skip("requires PostgreSQL sequences")
	}
	plan := newPlan(t)
	const highWater = int64(9000)
	historical := model.InboundMoveJob{
		Epoch: highWater, OperationID: uuid.NewString(), InboundID: plan.InboundID,
		DestinationNodeID: plan.DestinationNodeID, SnapshotDigest: plan.SnapshotDigest, Phase: inboundmove.Cancelled,
	}
	if err := db.Create(&historical).Error; err != nil {
		t.Fatal(err)
	}
	for _, restart := range []string{
		"ALTER SEQUENCE inbound_move_jobs_id_seq RESTART WITH 5000", // unoccupied past epoch
		"ALTER SEQUENCE inbound_move_jobs_id_seq RESTART WITH 9000", // occupied past epoch
	} {
		if err := db.Exec(restart).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := inboundmove.Reserve(t.Context(), db, plan); !errors.Is(err, inboundmove.ErrEpochSequence) {
			t.Fatalf("stale sequence was accepted or misreported as contention: %v", err)
		}
		if err := inboundmove.CheckInboundFence(t.Context(), db, plan.InboundID); err != nil {
			t.Fatalf("failed allocation left a fence: %v", err)
		}
	}
	if err := db.Exec("ALTER SEQUENCE inbound_move_jobs_id_seq RESTART WITH 9001").Error; err != nil {
		t.Fatal(err)
	}
	job, err := inboundmove.Reserve(t.Context(), db, plan)
	if err != nil || job.Epoch <= highWater {
		t.Fatalf("reservation after repair = %+v, %v", job, err)
	}
	replay, err := inboundmove.Reserve(t.Context(), db, plan)
	if err != nil || replay.Epoch != job.Epoch {
		t.Fatalf("idempotent retry after repair = %+v, %v", replay, err)
	}
}

func TestReservationsSurviveLostReplyAndProcessRestart(t *testing.T) {
	path := openMoveDB(t)
	plan := newPlan(t)
	ctx := t.Context()
	job, err := inboundmove.Reserve(ctx, database.GetDB(), plan)
	if err != nil || job.Epoch <= 0 || job.Phase != inboundmove.Reserved {
		t.Fatalf("initial reservation = %+v, %v", job, err)
	}
	// Lose the response after commit, reopen the panel, and retry the same operation ID.
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	resumed, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil || resumed.Epoch != job.Epoch || resumed.Phase != inboundmove.Reserved {
		t.Fatalf("reservation replay = %+v, %v", resumed, err)
	}
	changed := plan
	changed.SnapshotDigest = strings.Repeat("b", 64)
	if _, err := inboundmove.Reserve(ctx, db, changed); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("operation ID reused with a different snapshot: %v", err)
	}
	other := plan
	other.OperationID = uuid.NewString()
	if _, err := inboundmove.Reserve(ctx, db, other); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("competing reservation: %v", err)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, plan.InboundID); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("live fence after restart: %v", err)
	}
	if err := inboundmove.BeginExecution(ctx, db, plan.OperationID, job.Epoch+1); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("stale execution epoch: %v", err)
	}
	if err := inboundmove.BeginExecution(ctx, db, plan.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.RequireRecovery(ctx, db, plan.OperationID, job.Epoch, inboundmove.ReserveSource); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.CancelBeforeExecution(ctx, db, plan.OperationID, job.Epoch); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("cancel after uncertain execution: %v", err)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, plan.InboundID); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("recovery lost the fence: %v", err)
	}
}

func TestConcurrentReservationsHaveOneWinnerAndCancellationKeepsHistory(t *testing.T) {
	openMoveDB(t)
	first := newPlan(t)
	db := database.GetDB()
	second := first
	second.OperationID = uuid.NewString()
	start := make(chan struct{})
	type result struct {
		job model.InboundMoveJob
		err error
	}
	results := make(chan result, 2)
	var workers sync.WaitGroup
	for _, plan := range []inboundmove.Plan{first, second} {
		workers.Go(func() {
			<-start
			job, err := inboundmove.Reserve(t.Context(), db, plan)
			results <- result{job, err}
		})
	}
	close(start)
	workers.Wait()
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, inboundmove.ErrReserved) {
		t.Fatalf("want one reservation and one conflict, got %v and %v", a.err, b.err)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, a.job.OperationID, a.job.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.CheckInboundFence(t.Context(), db, first.InboundID); err != nil {
		t.Fatalf("cancelled job still holds inbound: %v", err)
	}
	if first.OperationID != a.job.OperationID {
		first, second = second, first
	}
	next, err := inboundmove.Reserve(t.Context(), db, second)
	if err != nil || next.Epoch <= a.job.Epoch {
		t.Fatalf("new reservation = %+v, %v, want a later epoch", next, err)
	}
	old, err := inboundmove.Reserve(t.Context(), db, first)
	if err != nil || old.Phase != inboundmove.Cancelled || old.Epoch != a.job.Epoch {
		t.Fatalf("old request should replay its cancellation: %+v, %v", old, err)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, first.OperationID, old.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.CheckInboundFence(t.Context(), db, first.InboundID); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("old cancellation released a newer reservation: %v", err)
	}
}

func TestParticipantRejectsStaleEpochAndKeepsReleasedReceipts(t *testing.T) {
	path := openMoveDB(t)
	ctx := t.Context()
	first := newParticipantRequest()
	db := database.GetDB()
	if receipt, err := inboundmove.ReserveParticipant(ctx, db, first); err != nil || receipt.ActiveResource == nil {
		t.Fatalf("initial participant receipt = %+v, %v", receipt, err)
	}
	competing := first
	competing.OperationID = uuid.NewString()
	competing.Epoch++
	competing.Resource = "tag:another-target"
	if _, err := inboundmove.ReserveParticipant(ctx, db, competing); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("competing participant on another resource: %v", err)
	}
	otherCoordinator := first
	otherCoordinator.OperationID = uuid.NewString()
	otherCoordinator.CoordinatorGUID = uuid.NewString()
	if _, err := inboundmove.ReserveParticipant(ctx, db, otherCoordinator); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("competing coordinator on the same resource: %v", err)
	}
	if err := inboundmove.ReleaseParticipant(ctx, db, first); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	if receipt, err := inboundmove.ReserveParticipant(ctx, db, first); err != nil || receipt.ActiveResource != nil {
		t.Fatalf("participant replay resurrected its reservation: %+v, %v", receipt, err)
	}
	stale := first
	stale.OperationID = uuid.NewString()
	stale.Epoch--
	if _, err := inboundmove.ReserveParticipant(ctx, db, stale); !errors.Is(err, inboundmove.ErrStaleEpoch) {
		t.Fatalf("unknown delayed operation with stale epoch: %v", err)
	}
	if receipt, err := inboundmove.ReserveParticipant(ctx, db, competing); err != nil || receipt.ActiveResource == nil {
		t.Fatalf("new epoch failed to reserve: %+v, %v", receipt, err)
	}
	if receipt, err := inboundmove.ReserveParticipant(ctx, db, first); err != nil || receipt.ActiveResource != nil || receipt.Epoch != first.Epoch {
		t.Fatalf("delayed replay should return only released history: %+v, %v", receipt, err)
	}
	for _, tc := range []struct {
		name   string
		change func(*inboundmove.ParticipantRequest)
	}{
		{"coordinator", func(p *inboundmove.ParticipantRequest) { p.CoordinatorGUID = uuid.NewString() }},
		{"epoch", func(p *inboundmove.ParticipantRequest) { p.Epoch++ }},
		{"inbound", func(p *inboundmove.ParticipantRequest) { p.InboundID++ }},
		{"resource", func(p *inboundmove.ParticipantRequest) { p.Resource = competing.Resource }},
		{"digest", func(p *inboundmove.ParticipantRequest) { p.SnapshotDigest = strings.Repeat("b", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := first
			tc.change(&changed)
			if _, err := inboundmove.ReserveParticipant(t.Context(), db, changed); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
				t.Fatalf("changed reservation binding: %v", err)
			}
			if err := inboundmove.ReleaseParticipant(t.Context(), db, changed); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
				t.Fatalf("changed release binding: %v", err)
			}
		})
	}
	if err := inboundmove.ReleaseParticipant(ctx, db, first); err != nil {
		t.Fatal(err)
	}
	if receipt, err := inboundmove.ReserveParticipant(ctx, db, competing); err != nil || receipt.ActiveResource == nil {
		t.Fatalf("old release altered the current participant: %+v, %v", receipt, err)
	}
}

func TestFailedCancellationRollsBackPhaseAndFence(t *testing.T) {
	openMoveDB(t)
	plan := newPlan(t)
	db := database.GetDB()
	ctx := t.Context()
	job, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil {
		t.Fatal(err)
	}
	failed := failMoveUpdate(t, db, "inbound_move_jobs")
	if err := inboundmove.CancelBeforeExecution(ctx, db, plan.OperationID, job.Epoch); !errors.Is(err, failed) {
		t.Fatalf("cancellation did not report the injected failure: %v", err)
	}
	replayed, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil || replayed.Phase != inboundmove.Reserved || replayed.ActiveInboundID == nil {
		t.Fatalf("failed cancellation changed the phase or fence: %+v, %v", replayed, err)
	}
}

func TestBeginExecutionAndCancellationHaveOneWinner(t *testing.T) {
	openMoveDB(t)
	plan := newPlan(t)
	db, ctx := database.GetDB(), t.Context()
	job, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil {
		t.Fatal(err)
	}
	beginErr, cancelErr := contend(
		func() error { return inboundmove.BeginExecution(ctx, db, plan.OperationID, job.Epoch) },
		func() error { return inboundmove.CancelBeforeExecution(ctx, db, plan.OperationID, job.Epoch) },
	)
	var phase string
	var fenceErr error
	switch {
	case beginErr == nil && errors.Is(cancelErr, inboundmove.ErrInvalidPhase):
		phase, fenceErr = inboundmove.Executing, inboundmove.ErrReserved
	case cancelErr == nil && errors.Is(beginErr, inboundmove.ErrInvalidPhase):
		phase = inboundmove.Cancelled
	default:
		t.Fatalf("expected one valid transition: begin=%v cancel=%v", beginErr, cancelErr)
	}
	got, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil || got.Epoch != job.Epoch || got.Phase != phase {
		t.Fatalf("winning phase = %+v, %v, want %s at epoch %d", got, err, phase, job.Epoch)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, plan.InboundID); !errors.Is(err, fenceErr) {
		t.Fatalf("fence after %s = %v, want %v", phase, err, fenceErr)
	}
}

func TestConcurrentParticipantReservationsHaveOneWinner(t *testing.T) {
	for _, scenario := range []string{"same inbound different resources", "different coordinators same resource"} {
		t.Run(scenario, func(t *testing.T) {
			openMoveDB(t)
			db, ctx := database.GetDB(), t.Context()
			first := newParticipantRequest()
			second := first
			second.OperationID = uuid.NewString()
			if scenario == "same inbound different resources" {
				second.Resource, second.Epoch = "tag:other", first.Epoch+1
			} else {
				second.CoordinatorGUID = uuid.NewString()
			}
			a, b := contend(
				func() error { _, err := inboundmove.ReserveParticipant(ctx, db, first); return err },
				func() error { _, err := inboundmove.ReserveParticipant(ctx, db, second); return err },
			)
			if a != nil {
				first, second, a, b = second, first, b, a
			}
			want := inboundmove.ErrReserved
			if first.CoordinatorGUID == second.CoordinatorGUID && first.Epoch > second.Epoch {
				want = inboundmove.ErrStaleEpoch
			}
			if a != nil || !errors.Is(b, want) {
				t.Fatalf("expected one active receipt and %v, got %v and %v", want, a, b)
			}
			var receipts []model.InboundMoveParticipant
			if err := db.Find(&receipts).Error; err != nil {
				t.Fatal(err)
			}
			if len(receipts) != 1 || receipts[0].OperationID != first.OperationID ||
				receipts[0].ActiveResource == nil || *receipts[0].ActiveResource != first.Resource {
				t.Fatalf("unexpected winning reservation: %+v", receipts)
			}
		})
	}
}

func TestFailedParticipantReleasePreservesActiveReceipt(t *testing.T) {
	openMoveDB(t)
	db, ctx := database.GetDB(), t.Context()
	first := newParticipantRequest()
	receipt, err := inboundmove.ReserveParticipant(ctx, db, first)
	if err != nil {
		t.Fatal(err)
	}
	failed := failMoveUpdate(t, db, "inbound_move_participants")
	if err := inboundmove.ReleaseParticipant(ctx, db, first); !errors.Is(err, failed) {
		t.Fatalf("release did not report the injected failure: %v", err)
	}
	got, err := inboundmove.ReserveParticipant(ctx, db, first)
	if err != nil || got.ActiveResource == nil || *got.ActiveResource != first.Resource || got.UpdatedAt != receipt.UpdatedAt {
		t.Fatalf("failed release changed its receipt: %+v, %v", got, err)
	}
	other := first
	other.OperationID, other.CoordinatorGUID = uuid.NewString(), uuid.NewString()
	if _, err := inboundmove.ReserveParticipant(ctx, db, other); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("failed release freed the shared resource: %v", err)
	}
}

func TestInboundFenceFailsClosedOnReadError(t *testing.T) {
	openMoveDB(t)
	db := database.GetDB()
	if err := db.Migrator().DropTable(&model.InboundMoveJob{}); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.CheckInboundFence(t.Context(), db, 1); err == nil || errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("expected a database read error, got %v", err)
	}
}

func TestReserveValidatesCurrentSourceAndDestination(t *testing.T) {
	openMoveDB(t)
	db := database.GetDB()
	plan := newPlan(t)
	for _, tc := range []struct {
		name   string
		change func(*inboundmove.Plan)
		err    error
	}{
		{"same host", func(p *inboundmove.Plan) { p.DestinationNodeID = p.SourceNodeID }, inboundmove.ErrInvalidPlan},
		{"wrong source", func(p *inboundmove.Plan) { p.SourceNodeID, p.DestinationNodeID = p.DestinationNodeID, 0 }, inboundmove.ErrIdentityMismatch},
		{"missing destination", func(p *inboundmove.Plan) { p.DestinationNodeID += 100 }, gorm.ErrRecordNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := plan
			tc.change(&request)
			if _, err := inboundmove.Reserve(t.Context(), db, request); !errors.Is(err, tc.err) {
				t.Fatalf("reserve = %v, want %v", err, tc.err)
			}
		})
	}
	if err := db.Model(&model.Node{}).Where("id = ?", plan.DestinationNodeID).Update("guid", "").Error; err != nil {
		t.Fatal(err)
	}
	bound := plan
	bound.CoordinatorIncarnation = inboundmove.CurrentIncarnation()
	if _, err := inboundmove.Reserve(t.Context(), db, bound); !errors.Is(err, inboundmove.ErrInvalidPlan) {
		t.Fatalf("bound reservation accepted an unidentified destination: %v", err)
	}
	if err := db.Model(&model.Node{}).Where("id = ?", plan.DestinationNodeID).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.Reserve(t.Context(), db, plan); !errors.Is(err, inboundmove.ErrInvalidPlan) {
		t.Fatalf("disabled destination: %v", err)
	}
	if err := inboundmove.CheckInboundFence(t.Context(), db, plan.InboundID); err != nil {
		t.Fatalf("invalid move left a fence: %v", err)
	}
}

func newParticipantRequest() inboundmove.ParticipantRequest {
	return inboundmove.ParticipantRequest{
		OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), Epoch: 5, InboundID: 17,
		Role: inboundmove.Destination, Resource: "tag:target", SnapshotDigest: strings.Repeat("a", 64),
	}
}

func contend(a, b func() error) (aErr, bErr error) {
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Go(func() { <-start; aErr = a() })
	workers.Go(func() { <-start; bErr = b() })
	close(start)
	workers.Wait()
	return aErr, bErr
}

func failMoveUpdate(t *testing.T, db *gorm.DB, table string) error {
	t.Helper()
	const hook = "test:fail_move_before_commit"
	failed := errors.New("injected failure after the move write")
	injected := false
	updates := db.Callback().Update()
	if err := updates.After("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == table && !injected {
			injected = true
			tx.AddError(failed)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = updates.Remove(hook) })
	return failed
}

func TestReserveRefusesAnInboundAnotherPanelIsMoving(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	plan := newPlan(t)
	p := newParticipantRequest()
	p.Role, p.Resource, p.KeepDisabled, p.ExpectedLocalID, p.Authority = inboundmove.Source, "tag:move-source", true, plan.InboundID, testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveBoundParticipant(ctx, db, p, func(*gorm.DB) (int, error) { return plan.InboundID, nil }); err != nil {
		t.Fatal(err)
	}
	if job, err := inboundmove.Reserve(ctx, db, plan); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("two panels move one inbound: %+v, %v", job, err)
	}
	if err := inboundmove.ReleaseHeldElsewhere(ctx, db, p.OperationID, p.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.Reserve(ctx, db, plan); err != nil {
		t.Fatalf("reserve after the other panel let go: %v", err)
	}
}
