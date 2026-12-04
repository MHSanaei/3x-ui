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
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, ack); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("accepted an ownership receipt while still hosted by the source: %v", err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", plan.InboundID).
		Update("node_id", plan.DestinationNodeID).Error; err != nil {
		t.Fatal(err)
	}
	if got := accept(inboundmove.FinalizeOwnership); got.Phase != inboundmove.CleanupPending || got.ActiveInboundID == nil {
		t.Fatalf("ownership checkpoint = %+v, want cleanup pending with reservation intact", got)
	}
	if _, err := inboundmove.BeginPostMoveRestart(ctx, db, move.OperationID, move.Epoch); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("restart during cleanup: %v", err)
	}
	if err := inboundmove.RequireRecovery(ctx, db, move.OperationID, move.Epoch, inboundmove.CleanupSource); err != nil {
		t.Fatalf("record uncertain cleanup: %v", err)
	}
	ack.Step = inboundmove.CleanupSource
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
