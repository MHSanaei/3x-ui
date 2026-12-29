package inboundmove_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestBoundParticipantKeepsReservationAcrossLocalDatabaseReplacement(t *testing.T) {
	path := openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.Authority = testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	legacy := p
	legacy.Authority = model.InboundMoveAuthority{}
	if err := inboundmove.ReleaseParticipant(ctx, db, legacy); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("unbound release of an authenticated reservation: %v", err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	if inboundmove.CurrentIncarnation() == p.Authority.ParticipantIncarnation {
		t.Fatal("reopened database reused the previous participant incarnation")
	}
	if err := inboundmove.ReleaseParticipant(ctx, db, p); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("release with previous participant incarnation: %v", err)
	}
	fresh := p.Authority
	fresh.ParticipantIncarnation = inboundmove.CurrentIncarnation()
	if err := inboundmove.ObservePeer(ctx, db, p.CoordinatorGUID, fresh); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("unverified rebinding after participant restore: %v", err)
	}
	var row model.InboundMoveParticipant
	if err := db.Where("operation_id = ?", p.OperationID).Take(&row).Error; err != nil || row.ActiveResource == nil ||
		*row.ActiveResource != p.Resource || row.Authority != p.Authority {
		t.Fatalf("reservation after reopen = %+v, %v", row, err)
	}
}

func TestObservedCoordinatorReplacementMakesOldRequestsIneligible(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.Authority = testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	clone := uuid.NewString()
	if err := inboundmove.EnrollPeer(ctx, db, clone, p.Authority); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("one credential enrolling a second coordinator: %v", err)
	}
	mismatch := p.Authority
	mismatch.CredentialDigest = strings.Repeat("f", 64)
	if err := inboundmove.ObservePeer(ctx, db, p.CoordinatorGUID, mismatch); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("foreign credential replacing coordinator binding: %v", err)
	}
	restored := p.Authority
	restored.CoordinatorIncarnation = strings.Repeat("c", 64)
	if err := inboundmove.ObservePeer(ctx, db, p.CoordinatorGUID, restored); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("unverified coordinator replacement: %v", err)
	}
	if err := inboundmove.ReleaseParticipant(ctx, db, p); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("late release after discovery of restored coordinator: %v", err)
	}
	next := p
	next.OperationID, next.Epoch, next.Authority = uuid.NewString(), p.Epoch+1, restored
	if _, err := inboundmove.ReserveParticipant(ctx, db, next); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("new authority bypassed recovery: %v", err)
	}
	var row model.InboundMoveParticipant
	if err := db.Where("operation_id = ?", p.OperationID).Take(&row).Error; err != nil || row.ActiveResource == nil {
		t.Fatalf("frozen participant lost its reservation: %+v, %v", row, err)
	}
}

func TestRestoringBeforePeerEnrollmentRejectsNewNegotiation(t *testing.T) {
	openMoveDB(t)
	if database.IsPostgres() {
		t.Skip("uses a SQLite backup from before enrollment")
	}
	ctx, db := t.Context(), database.GetDB()
	backup := filepath.Join(t.TempDir(), "before-enrollment.db")
	if err := database.BackupSQLite(backup); err != nil {
		t.Fatal(err)
	}
	p := newParticipantRequest()
	p.Authority = testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(backup); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	p.Authority.ParticipantIncarnation = inboundmove.CurrentIncarnation()
	if err := inboundmove.ObservePeer(ctx, db, p.CoordinatorGUID, p.Authority); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("observation enrolled a peer with missing history: %v", err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("new reservation after restoring before enrollment: %v", err)
	}
	var rows int64
	if err := db.Model(&model.InboundMovePeer{}).Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("restored peer count = %d, %v", rows, err)
	}
}

func TestCoordinatorDatabaseReplacementKeepsPendingIntentFenced(t *testing.T) {
	path := openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	plan := newPlan(t)
	plan.CoordinatorIncarnation = inboundmove.CurrentIncarnation()
	move, err := inboundmove.Reserve(ctx, db, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, move.OperationID, move.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	ack := inboundmove.CheckpointAck{
		OperationID: move.OperationID, Epoch: move.Epoch, Step: inboundmove.ReserveSource,
		EvidenceDigest: strings.Repeat("d", 64),
	}
	if _, err := inboundmove.AcceptCheckpoint(ctx, db, ack); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("old coordinator acknowledgement after database replacement: %v", err)
	}
	if _, err := inboundmove.ResolveCheckpoint(ctx, db, ack); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("unreconciled recovery acknowledgement: %v", err)
	}
	if _, err := inboundmove.Reserve(ctx, db, plan); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("replaying old coordinator plan after database replacement: %v", err)
	}
	var current model.InboundMoveJob
	if err := db.First(&current, move.Epoch).Error; err != nil || current.ActiveInboundID == nil ||
		current.PendingStep != string(inboundmove.ReserveSource) {
		t.Fatalf("persisted intent after restore = %+v, %v", current, err)
	}
}

func testMoveAuthority() model.InboundMoveAuthority {
	return model.InboundMoveAuthority{
		CoordinatorIncarnation: strings.Repeat("a", 64),
		ParticipantIncarnation: inboundmove.CurrentIncarnation(),
		CredentialDigest:       strings.Repeat("b", 64),
	}
}

func TestRebindParticipantRequiresAuthenticatedMatchingHistory(t *testing.T) {
	path := openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.KeepDisabled = true
	p.Authority = testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	current := p
	current.Authority.CoordinatorIncarnation = strings.Repeat("c", 64)
	current.Authority.ParticipantIncarnation = inboundmove.CurrentIncarnation()
	proof := inboundmove.RebindProof{
		PreviousCoordinator: p.Authority.CoordinatorIncarnation,
		PreviousParticipant: p.Authority.ParticipantIncarnation,
		Reserved:            true,
	}
	check := func(_ *gorm.DB, receipt model.InboundMoveParticipant, _ []model.InboundMoveParticipantAction) error {
		if receipt.ActiveResource == nil || *receipt.ActiveResource != p.Resource {
			return inboundmove.ErrPeerRecovery
		}
		return nil
	}
	foreign := current
	foreign.Authority.CredentialDigest = strings.Repeat("f", 64)
	if err := inboundmove.RebindParticipant(ctx, db, foreign, proof, check); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("foreign credential rebound reservation: %v", err)
	}
	for _, epoch := range []int64{p.Epoch - 1, p.Epoch + 1} {
		wrong := current
		wrong.Epoch = epoch
		if err := inboundmove.RebindParticipant(ctx, db, wrong, proof, check); !errors.Is(err, inboundmove.ErrPeerRecovery) {
			t.Fatalf("rebind accepted mismatched epoch %d: %v", epoch, err)
		}
	}
	missing := proof
	missing.Required = []inboundmove.Step{inboundmove.StageDestination}
	if err := inboundmove.RebindParticipant(ctx, db, current, missing, check); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("rebind accepted missing acknowledged stage: %v", err)
	}
	if err := inboundmove.RebindParticipant(ctx, db, current, proof, check); err != nil {
		t.Fatal(err)
	}
	if _, _, err := inboundmove.ReadPeerStepStatus(ctx, db, inboundmove.ParticipantIntent{Participant: p}); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("stale generation could read operation: %v", err)
	}
	receipt, _, err := inboundmove.ReadPeerStepStatus(ctx, db, inboundmove.ParticipantIntent{Participant: current})
	if err != nil || receipt.ActiveResource == nil || receipt.Authority != current.Authority {
		t.Fatalf("new generation did not retain the reservation: %+v, %v", receipt, err)
	}
}

func TestDisabledMoveCancelsOldUnstartedReservation(t *testing.T) {
	path := openMoveDB(t)
	ctx := t.Context()
	plan := newPlan(t)
	plan.KeepDisabled = true
	plan.CoordinatorIncarnation = inboundmove.CurrentIncarnation()
	job, err := inboundmove.Reserve(ctx, database.GetDB(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	stale := model.InboundMoveCheckpoint{OperationID: job.OperationID, Epoch: job.Epoch, Step: string(inboundmove.ReserveSource), EvidenceDigest: plan.SnapshotDigest}
	if err := db.Create(&stale).Error; err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.CommitCoordinatorRebind(ctx, db, &job, "", ""); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("allowed cancellation with prior history: %v", err)
	}
	if err := db.Delete(&stale).Error; err != nil {
		t.Fatal(err)
	}
	startErr, cancelErr := contend(
		func() error { return inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch) },
		func() error { return inboundmove.CommitCoordinatorRebind(ctx, db, &job, "", "") },
	)
	if startErr == nil || cancelErr != nil {
		t.Fatalf("old Start raced with cancellation: start=%v cancel=%v", startErr, cancelErr)
	}
	for _, step := range []inboundmove.Step{inboundmove.AbortDestination, inboundmove.AbortSource} {
		ack := inboundmove.CheckpointAck{OperationID: job.OperationID, Epoch: job.Epoch, Step: step, EvidenceDigest: job.SnapshotDigest}
		if _, err := inboundmove.AcceptAbort(ctx, db, ack); err != nil {
			t.Fatal(err)
		}
	}
	if err := inboundmove.CheckInboundFence(ctx, db, plan.InboundID); err != nil {
		t.Fatal(err)
	}
}

func TestDisabledMovePartialAbortSealsDelayedReserve(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	for _, reserveArrived := range []bool{false, true} {
		p := newParticipantRequest()
		p.Resource = "tag:" + p.OperationID
		p.KeepDisabled = true
		p.Authority = testMoveAuthority()
		p.Authority.CredentialDigest = p.SnapshotDigest
		if reserveArrived {
			p.Authority.CredentialDigest = strings.Repeat("d", 64)
		}
		if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
			t.Fatal(err)
		}
		if reserveArrived {
			if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
				t.Fatal(err)
			}
		}
		intent := inboundmove.ParticipantIntent{Participant: p, Step: inboundmove.AbortBeforeCutover, RequestDigest: p.SnapshotDigest}
		unmodified := func(_ *gorm.DB, row *model.InboundMoveParticipant) error {
			if row.LocalInboundID != 0 {
				return inboundmove.ErrInvalidPhase
			}
			return nil
		}
		if !reserveArrived {
			if _, _, err := inboundmove.ApplyParticipantAbort(ctx, db, intent, unmodified); !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatalf("missing acknowledged receipt was accepted: %v", err)
			}
		}
		intent.AllowUnreservedAbort = true
		for range 2 {
			receipt, action, err := inboundmove.ApplyParticipantAbort(ctx, db, intent, unmodified)
			if err != nil || receipt.ActiveResource != nil || action.ResultDigest != p.SnapshotDigest {
				t.Fatalf("terminal abort failed after reserve arrived=%t: %+v %+v %v", reserveArrived, receipt, action, err)
			}
		}
		receipt, err := inboundmove.ReserveParticipant(ctx, db, p)
		if err != nil || receipt.ActiveResource != nil {
			t.Fatalf("delayed reserve revived a cancelled participant: %+v %v", receipt, err)
		}
	}
}

// Replacing a node's API token changes the credential; refusing it for good left "Authorize
// moves" failing on that node with no way to repair it.
func TestIdlePeerCanBeEnrolledAgainWithANewCredential(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.Authority, p.KeepDisabled = testMoveAuthority(), true
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	other := testMoveAuthority()
	other.CredentialDigest = strings.Repeat("d", 64)
	if err := inboundmove.EnrollPeer(ctx, db, uuid.NewString(), other); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	rotated := p.Authority
	rotated.CredentialDigest = strings.Repeat("e", 64)
	if err := inboundmove.RefreshIdlePeerEnrollment(ctx, db, p.CoordinatorGUID, rotated); !errors.Is(err, inboundmove.ErrPeerRecovery) {
		t.Fatalf("new credential during a move: %v, want ErrPeerRecovery", err)
	}
	abort := inboundmove.ParticipantIntent{Participant: p, Step: inboundmove.AbortBeforeCutover, RequestDigest: p.SnapshotDigest}
	nothingStaged := func(*gorm.DB, *model.InboundMoveParticipant) error { return nil }
	if _, _, err := inboundmove.ApplyParticipantAbort(ctx, db, abort, nothingStaged); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.RefreshIdlePeerEnrollment(ctx, db, p.CoordinatorGUID, other); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("the credential of another coordinator: %v, want ErrIdentityMismatch", err)
	}

	if err := inboundmove.RefreshIdlePeerEnrollment(ctx, db, p.CoordinatorGUID, rotated); err != nil {
		t.Fatalf("new credential on an idle peer: %v", err)
	}
	next := p
	next.OperationID, next.Epoch, next.Authority = uuid.NewString(), p.Epoch+1, rotated
	if _, err := inboundmove.ReserveParticipant(ctx, db, next); err != nil {
		t.Fatalf("reserve with the new credential: %v", err)
	}
	if err := inboundmove.ObservePeer(ctx, db, p.CoordinatorGUID, p.Authority); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("the replaced credential: %v, want ErrIdentityMismatch", err)
	}
}
