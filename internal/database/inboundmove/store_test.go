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
	dest := model.Node{Name: "destination", Address: "192.0.2.1", Port: 2053, Enable: true}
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
	if err := inboundmove.RequireRecovery(ctx, db, plan.OperationID, job.Epoch); err != nil {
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
	first := inboundmove.ParticipantRequest{
		OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), Epoch: 5, InboundID: 17,
		Role: inboundmove.Destination, Resource: "tag:target", SnapshotDigest: strings.Repeat("a", 64),
	}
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
	const hook = "test:fail_move_before_commit"
	failed := errors.New("injected failure after the cancellation write")
	updates := db.Callback().Update()
	if err := updates.After("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbound_move_jobs" {
			tx.AddError(failed)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = updates.Remove(hook) })
	if err := inboundmove.CancelBeforeExecution(ctx, db, plan.OperationID, job.Epoch); !errors.Is(err, failed) {
		t.Fatalf("cancellation did not report the injected failure: %v", err)
	}
	replayed, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil || replayed.Phase != inboundmove.Reserved || replayed.ActiveInboundID == nil {
		t.Fatalf("failed cancellation changed the phase or fence: %+v, %v", replayed, err)
	}
}
