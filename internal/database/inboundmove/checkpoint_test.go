package inboundmove_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestMoveCheckpointsRecoverByExactReceiptAndKeepTheFence(t *testing.T) {
	path := openMoveDB(t)
	plan := newPlan(t)
	ctx, db := t.Context(), database.GetDB()
	move, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, move.OperationID, move.Epoch); err != nil {
		t.Fatal(err)
	}
	reservation := inboundmove.CheckpointAck{
		OperationID: move.OperationID, Epoch: move.Epoch, Step: inboundmove.ReserveSource,
		EvidenceDigest: strings.Repeat("a", 64),
	}
	skipped := reservation
	skipped.Step = inboundmove.StageDestination
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, skipped); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("out-of-order staging: %v", err)
	}
	if got, err := inboundmove.AcceptCheckpoint(ctx, db, reservation); err != nil || got.PendingStep != string(inboundmove.ReserveDestination) {
		t.Fatalf("source receipt = %+v, %v", got, err)
	}
	if err := inboundmove.RequireRecovery(ctx, db, move.OperationID, move.Epoch, inboundmove.ReserveSource); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("late failure of an acknowledged step triggered recovery: %v", err)
	}
	if err := inboundmove.RequireRecovery(ctx, db, move.OperationID, move.Epoch, inboundmove.ReserveDestination); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	if got, err := inboundmove.AcceptCheckpoint(ctx, db, reservation); err != nil ||
		got.Phase != inboundmove.RecoveryRequired || got.PendingStep != string(inboundmove.ReserveDestination) {
		t.Fatalf("historical acknowledgement advanced recovery: %+v, %v", got, err)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, plan.InboundID); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("restart lost the reservation: %v", err)
	}
	mismatch := reservation
	mismatch.EvidenceDigest = strings.Repeat("b", 64)
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, mismatch); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("changed replay receipt: %v", err)
	}
	dest := reservation
	dest.Step = inboundmove.ReserveDestination
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, dest); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("normal acknowledgement resumed recovery: %v", err)
	}
	if got, err := inboundmove.ResolveCheckpoint(ctx, db, dest); err != nil ||
		got.Phase != inboundmove.Executing || got.PendingStep != string(inboundmove.CaptureSource) {
		t.Fatalf("verified recovery = %+v, %v", got, err)
	}
}

func TestOwnershipAndCleanupMustFinishBeforePostMoveRestart(t *testing.T) {
	path := openMoveDB(t)
	plan := newPlan(t)
	ctx, db := t.Context(), database.GetDB()
	var destination model.Node
	if err := db.First(&destination, plan.DestinationNodeID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&destination).Update("inbound_sync_mode", "selected").Error; err != nil {
		t.Fatal(err)
	}
	// The panel's tag for an inbound can carry the prefix of its node, which the node itself never sees.
	panelTag := model.NodeTagPrefix(plan.DestinationNodeID) + "move-source"
	if err := db.Model(&model.Inbound{}).Where("id = ?", plan.InboundID).Update("tag", panelTag).Error; err != nil {
		t.Fatal(err)
	}
	move, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, move.OperationID, move.Epoch); err != nil {
		t.Fatal(err)
	}
	ack := inboundmove.CheckpointAck{
		OperationID: move.OperationID, Epoch: move.Epoch, EvidenceDigest: strings.Repeat("e", 64),
	}
	accept := func(step inboundmove.Step) model.InboundMoveJob {
		t.Helper()
		ack.Step = step
		got, err := inboundmove.AcceptCheckpoint(ctx, db, ack)
		if err != nil {
			t.Fatalf("accept %s: %v", step, err)
		}
		return got
	}
	for _, step := range []inboundmove.Step{
		inboundmove.ReserveSource, inboundmove.ReserveDestination, inboundmove.CaptureSource,
		inboundmove.StageDestination, inboundmove.ValidateDestination, inboundmove.QuiesceSource,
		inboundmove.AccountSource, inboundmove.ActivateDestination, inboundmove.VerifyDestination,
	} {
		accept(step)
	}
	ack.Step = inboundmove.FinalizeOwnership
	forged := ack
	forged.EvidenceDigest = strings.Repeat("f", 64)
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, forged); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("accepted ownership with different verification evidence: %v", err)
	}
	if err := db.Model(&destination).Update("guid", uuid.NewString()).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, ack); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("accepted ownership after replacement of the destination GUID: %v", err)
	}
	if err := db.Model(&destination).Update("guid", move.DestinationNodeGUID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE inbounds SET node_delivered_fp = ?, node_counter_up = 500, node_counter_epoch = 7 WHERE id = ?", strings.Repeat("d", 64), plan.InboundID).Error; err != nil {
		t.Fatal(err)
	}
	failed := failMoveUpdate(t, db, "inbound_move_jobs")
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, ack); !errors.Is(err, failed) {
		t.Fatalf("finalization did not report the injected commit failure: %v", err)
	}
	var inbound model.Inbound
	if err := db.First(&inbound, plan.InboundID).Error; err != nil || inbound.NodeID != nil || inbound.OriginNodeGuid != "" || inbound.NodeDeliveredFp != strings.Repeat("d", 64) {
		t.Fatalf("failed finalization changed ownership or baseline: %+v, %v", inbound, err)
	}
	if err := db.First(&destination, plan.DestinationNodeID).Error; err != nil || len(destination.InboundTags) != 0 {
		t.Fatalf("failed finalization changed selected destination tags: %v, %v", destination.InboundTags, err)
	}
	if got := accept(inboundmove.FinalizeOwnership); got.Phase != inboundmove.CleanupPending || got.ActiveInboundID == nil {
		t.Fatalf("ownership checkpoint = %+v, want cleanup pending with reservation intact", got)
	}
	if err := db.First(&inbound, plan.InboundID).Error; err != nil || inbound.NodeID == nil ||
		*inbound.NodeID != plan.DestinationNodeID || inbound.Tag != panelTag || inbound.OriginNodeGuid != move.DestinationNodeGUID || inbound.NodeDeliveredFp != "" {
		t.Fatalf("finalized inbound = %+v, %v", inbound, err)
	}
	// The new copy counts from zero in its first epoch: held against the old node's count, its usage went missing.
	if inbound.NodeCounterUp != 0 || inbound.NodeCounterDown != 0 || inbound.NodeCounterEpoch != 1 {
		t.Fatalf("counting on the destination goes on from %d/%d of epoch %d, want 0/0 of epoch 1", inbound.NodeCounterUp, inbound.NodeCounterDown, inbound.NodeCounterEpoch)
	}
	if err := db.First(&destination, plan.DestinationNodeID).Error; err != nil || len(destination.InboundTags) != 1 || destination.InboundTags[0] != "move-source" {
		t.Fatalf("selected destination tags = %v, %v", destination.InboundTags, err)
	}
	if _, err := inboundmove.BeginPostMoveRestart(ctx, db, move.OperationID, move.Epoch); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("restart during cleanup: %v", err)
	}
	if err := inboundmove.RequireRecovery(ctx, db, move.OperationID, move.Epoch, inboundmove.CleanupSource); err != nil {
		t.Fatalf("record uncertain cleanup: %v", err)
	}
	ack.Step = inboundmove.CleanupSource
	if err := db.Model(&destination).Update("guid", uuid.NewString()).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ResolveCheckpoint(ctx, db, ack); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("accepted cleanup after replacement of the destination GUID: %v", err)
	}
	if err := db.Model(&destination).Update("guid", move.DestinationNodeGUID).Error; err != nil {
		t.Fatal(err)
	}
	if got, err := inboundmove.ResolveCheckpoint(ctx, db, ack); err != nil || got.Phase != inboundmove.CleanupPending || got.ActiveInboundID == nil {
		t.Fatalf("verified cleanup = %+v, %v, want ownership and release fence intact", got, err)
	}
	accept(inboundmove.ReleaseSource)
	if got := accept(inboundmove.ReleaseDestination); got.Phase != inboundmove.Completed || got.ActiveInboundID != nil || got.PendingStep != "" {
		t.Fatalf("completion = %+v, want no remaining reservation", got)
	}
	other := model.Inbound{Tag: "other-restarting-inbound"}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	otherPlan := plan
	otherPlan.OperationID, otherPlan.InboundID = uuid.NewString(), other.Id
	otherJob, err := inboundmove.Reserve(ctx, db, otherPlan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.BeginPostMoveRestart(ctx, db, move.OperationID, move.Epoch); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("restart during another local move: %v", err)
	}
	if err := inboundmove.CancelBeforeExecution(ctx, db, otherJob.OperationID, otherJob.Epoch); err != nil {
		t.Fatal(err)
	}
	startRestart := func() error {
		_, err := inboundmove.BeginPostMoveRestart(ctx, db, move.OperationID, move.Epoch)
		return err
	}
	a, b := contend(startRestart, startRestart)
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, inboundmove.ErrRestartUncertain) {
		t.Fatalf("concurrent restart claims = %v and %v", a, b)
	}
	otherPlan.OperationID = uuid.NewString()
	if _, err := inboundmove.Reserve(ctx, db, otherPlan); !errors.Is(err, inboundmove.ErrRestartUncertain) {
		t.Fatalf("new local move during restart: %v", err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	if _, err := inboundmove.BeginPostMoveRestart(ctx, db, move.OperationID, move.Epoch); !errors.Is(err, inboundmove.ErrRestartUncertain) {
		t.Fatalf("restart retry before verified result: %v", err)
	}
	if err := inboundmove.FinishPostMoveRestart(ctx, db, move.OperationID, move.Epoch, true); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.BeginPostMoveRestart(ctx, db, move.OperationID, move.Epoch); !errors.Is(err, inboundmove.ErrRestartRecorded) {
		t.Fatalf("repeating a completed restart: %v", err)
	}
}

func TestDisabledMoveSafeAbortRequiresBothReceipts(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	plan := newPlan(t)
	plan.KeepDisabled = true
	job, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	ack := inboundmove.CheckpointAck{OperationID: job.OperationID, Epoch: job.Epoch, EvidenceDigest: plan.SnapshotDigest}
	ack.Step = inboundmove.ReserveSource
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, ack); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.RequireRecovery(ctx, db, job.OperationID, job.Epoch, inboundmove.ReserveDestination); err != nil {
		t.Fatal(err)
	}
	if got, err := inboundmove.BeginAbort(ctx, db, job.OperationID, job.Epoch); err != nil || got.Phase != inboundmove.Aborting {
		t.Fatalf("begin abort: %+v %v", got, err)
	}
	ack.Step = inboundmove.AbortSource
	if _, err := inboundmove.AcceptAbort(ctx, db, ack); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("source released first: %v", err)
	}
	ack.Step = inboundmove.AbortDestination
	if _, err := inboundmove.AcceptAbort(ctx, db, ack); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, plan.InboundID); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("central fence released early: %v", err)
	}
	if got, err := inboundmove.BeginAbort(ctx, db, job.OperationID, job.Epoch); err != nil || got.PendingStep != string(inboundmove.AbortSource) {
		t.Fatalf("abort resume: %+v %v", got, err)
	}
	ack.Step = inboundmove.AbortSource
	if got, err := inboundmove.AcceptAbort(ctx, db, ack); err != nil || got.Phase != inboundmove.Cancelled || got.ActiveInboundID != nil {
		t.Fatalf("abort final: %+v %v", got, err)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, plan.InboundID); err != nil {
		t.Fatal(err)
	}
	plan.OperationID = uuid.NewString()
	if next, err := inboundmove.Reserve(ctx, db, plan); err != nil || next.Epoch <= job.Epoch {
		t.Fatalf("new reservation: %+v %v", next, err)
	}
}

// Back on the panel an inbound follows its clock directly, also after the panel's time zone changes.
func TestInboundMovedToThePanelLeavesItsResetZone(t *testing.T) {
	openMoveDB(t)
	plan := newPlan(t)
	ctx, db := t.Context(), database.GetDB()
	plan.SourceNodeID, plan.DestinationNodeID = plan.DestinationNodeID, 0
	if err := db.Model(&model.Inbound{}).Where("id = ?", plan.InboundID).
		Updates(map[string]any{"node_id": plan.SourceNodeID, "traffic_reset_zone": "Asia/Tehran"}).Error; err != nil {
		t.Fatal(err)
	}
	move, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, move.OperationID, move.Epoch); err != nil {
		t.Fatal(err)
	}
	for _, step := range []inboundmove.Step{
		inboundmove.ReserveSource, inboundmove.ReserveDestination, inboundmove.CaptureSource,
		inboundmove.StageDestination, inboundmove.ValidateDestination, inboundmove.QuiesceSource,
		inboundmove.AccountSource, inboundmove.ActivateDestination, inboundmove.VerifyDestination, inboundmove.FinalizeOwnership,
	} {
		if _, err := inboundmove.AcceptCheckpoint(ctx, db, inboundmove.CheckpointAck{
			OperationID: move.OperationID, Epoch: move.Epoch, Step: step, EvidenceDigest: strings.Repeat("e", 64),
		}); err != nil {
			t.Fatalf("accept %s: %v", step, err)
		}
	}
	var inbound model.Inbound
	if err := db.First(&inbound, plan.InboundID).Error; err != nil || inbound.NodeID != nil || inbound.TrafficResetZone != "" {
		t.Fatalf("on the panel (node %v) it is reset by %q (%v), want the panel's own clock", inbound.NodeID, inbound.TrafficResetZone, err)
	}
}
