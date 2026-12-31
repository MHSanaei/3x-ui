package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type inboundMoveDriverProbe struct {
	sent        []inboundmove.Step
	queried     []inboundmove.Step
	ack         inboundmove.CheckpointAck
	loseReply   bool
	wrongStatus bool
}

func (d *inboundMoveDriverProbe) ExecuteMoveStep(_ context.Context, job model.InboundMoveJob, step inboundmove.Step, snapshot *inboundMoveSnapshot) (inboundmove.CheckpointAck, error) {
	if step == inboundmove.CaptureSource && (snapshot == nil || snapshot.Inbound.Id != job.InboundID) {
		return inboundmove.CheckpointAck{}, inboundmove.ErrIdentityMismatch
	}
	if job.KeepDisabled && step == inboundmove.StageDestination &&
		(snapshot == nil || snapshot.Inbound.Id != job.InboundID || snapshot.Inbound.Enable ||
			snapshot.Inbound.Up != 0 || snapshot.Inbound.Down != 0 ||
			len(snapshot.Traffic) != 0 || len(snapshot.NodeBaselines) != 0) {
		return inboundmove.CheckpointAck{}, inboundmove.ErrInvalidPhase
	}
	d.sent = append(d.sent, step)
	d.ack = inboundmove.CheckpointAck{
		OperationID: job.OperationID, Epoch: job.Epoch, Step: step, EvidenceDigest: strings.Repeat("b", 64),
	}
	if d.loseReply {
		return inboundmove.CheckpointAck{}, context.DeadlineExceeded
	}
	return d.ack, nil
}

func (d *inboundMoveDriverProbe) LookupMoveStep(_ context.Context, _ model.InboundMoveJob, step inboundmove.Step) (inboundmove.CheckpointAck, error) {
	d.queried = append(d.queried, step)
	ack := d.ack
	if d.wrongStatus {
		ack.Step = inboundmove.StageDestination
	}
	return ack, nil
}

func TestInboundMoveExecutorResolvesLostActivationWithoutRepeatingIt(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-executor.db")
	inbound := model.Inbound{Tag: "moving", Port: 443, Protocol: model.VLESS}
	node := model.Node{Name: "dest", Address: "192.0.2.1", Port: 2053, Enable: true, Guid: uuid.NewString()}
	for _, row := range []any{&inbound, &node} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	plan := inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, DestinationNodeID: node.Id,
		SnapshotDigest: strings.Repeat("a", 64),
	}
	job, err := (&InboundService{}).ReserveInboundMove(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	driver := &inboundMoveDriverProbe{}
	advance := func() (model.InboundMoveJob, error) {
		return advanceInboundMove(ctx, db, driver, job.OperationID, job.Epoch)
	}
	for _, next := range []inboundmove.Step{
		inboundmove.ReserveDestination, inboundmove.CaptureSource, inboundmove.StageDestination,
		inboundmove.ValidateDestination, inboundmove.QuiesceSource, inboundmove.AccountSource,
		inboundmove.ActivateDestination,
	} {
		got, err := advance()
		if err != nil || got.PendingStep != string(next) {
			t.Fatalf("advance to %s: %+v, %v", next, got, err)
		}
	}
	driver.loseReply = true
	if _, err := advance(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected lost activation response, got %v", err)
	}
	driver.wrongStatus = true
	if _, err := advance(); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("mismatched status advanced activation: %v", err)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, inbound.Id); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("ambiguous activation released the reservation: %v", err)
	}
	driver.wrongStatus = false
	if got, err := advance(); err != nil || got.PendingStep != string(inboundmove.VerifyDestination) {
		t.Fatalf("verified activation status = %+v, %v", got, err)
	}
	if len(driver.sent) != 8 || len(driver.queried) != 2 ||
		driver.queried[0] != inboundmove.ActivateDestination || driver.queried[1] != inboundmove.ActivateDestination {
		t.Fatalf("activation dispatched again or queried the wrong stage: sent=%v queried=%v", driver.sent, driver.queried)
	}
	driver.loseReply = false
	if got, err := advance(); err != nil || got.PendingStep != string(inboundmove.FinalizeOwnership) {
		t.Fatalf("destination verification = %+v, %v", got, err)
	}
	if got, err := advance(); err != nil || got.Phase != inboundmove.CleanupPending {
		t.Fatalf("atomic ownership finalization = %+v, %v", got, err)
	}
	if len(driver.sent) != 9 {
		t.Fatalf("ownership finalization should use the verified checkpoint locally: %v", driver.sent)
	}
	for range 3 {
		if _, err := advance(); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := advance(); err != nil || got.Phase != inboundmove.Completed || got.ActiveInboundID != nil || len(driver.sent) != 12 {
		t.Fatalf("completed operation replay = %+v, %v, sent=%v", got, err, driver.sent)
	}
}

func TestInboundMoveLeavesDestinationDisabledForManualActivation(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-disabled.db")
	source := model.Node{Name: "source", Address: "192.0.2.2", Port: 2053, Enable: true, Guid: uuid.NewString()}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{Tag: "moving-disabled", Port: 443, Protocol: model.VLESS, Enable: true, Up: 100, Down: 200, NodeID: &source.Id}
	node := model.Node{Name: "dest", Address: "192.0.2.1", Port: 2053, Enable: true, Guid: uuid.NewString()}
	for _, row := range []any{&inbound, &node} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	job, err := (&InboundService{}).ReserveInboundMove(ctx, inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, SourceNodeID: source.Id, DestinationNodeID: node.Id,
		SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	driver := &inboundMoveDriverProbe{}
	for _, want := range []inboundmove.Step{
		inboundmove.ReserveDestination, inboundmove.CaptureSource, inboundmove.StageDestination,
		inboundmove.ValidateDestination, inboundmove.QuiesceSource, inboundmove.VerifyDestination,
		inboundmove.FinalizeOwnership, inboundmove.CleanupSource, inboundmove.ReleaseSource,
		inboundmove.ReleaseDestination, "",
	} {
		job, err = advanceInboundMove(ctx, db, driver, job.OperationID, job.Epoch)
		if err != nil || job.PendingStep != string(want) {
			t.Fatalf("advance to %q: %+v, %v", want, job, err)
		}
		if want == inboundmove.QuiesceSource || want == inboundmove.VerifyDestination {
			var stored model.Inbound
			if err := db.First(&stored, inbound.Id).Error; err != nil || stored.Enable != (want == inboundmove.QuiesceSource) ||
				stored.NodeID == nil || *stored.NodeID != source.Id {
				t.Fatalf("source had the wrong state at %s: enabled=%t, %v", want, stored.Enable, err)
			}
		}
		if want == inboundmove.CleanupSource {
			if _, err := (&InboundService{}).SetInboundEnable(inbound.Id, true); !errors.Is(err, inboundmove.ErrReserved) {
				t.Fatalf("manual activation should wait for cleanup: %v", err)
			}
		}
	}
	var moved model.Inbound
	if err := db.First(&moved, inbound.Id).Error; err != nil || moved.Enable || moved.NodeID == nil ||
		*moved.NodeID != node.Id || moved.Up != 100 || moved.Down != 200 || job.Phase != inboundmove.Completed {
		t.Fatalf("completed disabled move = %+v, phase=%q, %v", moved, job.Phase, err)
	}
	if _, err := inboundmove.BeginPostMoveRestart(ctx, db, job.OperationID, job.Epoch); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("disabled move unexpectedly authorized an automatic restart: %v", err)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, inbound.Id); err != nil {
		t.Fatalf("completed move still fences manual edits: %v", err)
	}
}

// A backup of the source from before the move brings the copy back there, which ran next to the moved one and
// was imported as another inbound.
func TestSourceRestoredFromBeforeAMoveDropsItsCopyAgain(t *testing.T) {
	backup := []model.Inbound{identityInbound("in-443-tcp", 443, "moved", oursUUID, 700), identityInbound("in-444-tcp", 444, "stays", heldUUID, 5)}
	n := newSyncedNode(t, "all", nil, backup...)
	db := database.GetDB()
	source, inbound := reloadNode(t, n.node.Id), n.row("moved")
	if err := db.Model(source).Update("guid", uuid.NewString()).Error; err != nil {
		t.Fatal(err)
	}
	n.remote.guid = source.Guid
	n.sync()
	dest := model.Node{Name: "dest", Address: "192.0.2.1", Port: 2053, Enable: true, Guid: uuid.NewString()}
	if err := db.Create(&dest).Error; err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	job, err := n.svc.ReserveInboundMove(ctx, inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, SourceNodeID: source.Id, DestinationNodeID: dest.Id,
		SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	for driver := (&inboundMoveDriverProbe{}); job.Phase != inboundmove.Completed; {
		if job, err = advanceInboundMove(ctx, db, driver, job.OperationID, job.Epoch); err != nil {
			t.Fatal(err)
		}
		if job.PendingStep == string(inboundmove.ReleaseSource) {
			n.remote.mu.Lock()
			delete(n.remote.rows, 1)
			n.remote.mu.Unlock()
		}
	}
	n.sync()
	if got := n.remote.state(); got != "2:in-444-tcp:444:stays:5" {
		t.Fatalf("after the move the source holds %q", got)
	}
	n.remote.restore(3, backup...)
	n.sequence = 1
	n.sync()
	n.sync()
	if got := n.remote.state(); got != "2:in-444-tcp:444:stays:5" {
		t.Errorf("the restored source holds %q, want only the inbound that stays", got)
	}
	if got := n.panel(); got != "443:moved:700 444:stays:5" {
		t.Errorf("the panel holds %q, want the moved inbound once", got)
	}
	if got := n.row("moved"); got.NodeID == nil || *got.NodeID != dest.Id {
		t.Errorf("the moved inbound is on node %v, want %d", got.NodeID, dest.Id)
	}
}

// Two of these on one move at once would send its servers contradicting steps.
func TestAMoveThatIsBeingWorkedOnTakesNoOtherOrder(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-orders.db")
	inbound := model.Inbound{UserId: 1, Tag: "moving", Port: 443, Protocol: model.VLESS}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	job := model.InboundMoveJob{
		OperationID: uuid.NewString(), InboundID: inbound.Id, DestinationNodeID: 1, KeepDisabled: true, Phase: inboundmove.RecoveryRequired,
		CoordinatorIncarnation: inboundmove.CurrentIncarnation(), PendingStep: string(inboundmove.StageDestination),
	}
	if err := db.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	release, err := acquireDisabledMoveDriver(job.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, order := range []string{"recover", "cancel", "abandon"} {
		t.Run(order, func(t *testing.T) {
			if err := ChangeDisabledInboundMove(t.Context(), 1, job.OperationID, order); !errors.Is(err, inboundmove.ErrDispatchInProgress) {
				t.Fatalf("the order ended with %v, want it refused", err)
			}
			var after model.InboundMoveJob
			if err := db.Take(&after, job.Epoch).Error; err != nil || after != job {
				t.Fatalf("the move is now %+v (%v), want %+v", after, err, job)
			}
		})
	}
}
