package inboundmove

import (
	"context"
	"errors"
	"slices"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type RebindProof struct {
	PreviousCoordinator string `json:"previousCoordinator"`
	PreviousParticipant string `json:"previousParticipant"`
	Reserved            bool   `json:"reserved"`
	Required            []Step `json:"required"`
	Pending             Step   `json:"pending"`
	Aborting            bool   `json:"aborting"`
	SourceDigest        string `json:"sourceDigest,omitempty"`
	DestinationDigest   string `json:"destinationDigest,omitempty"`
	Unstarted           bool   `json:"unstarted,omitempty"`
}

// RebindParticipant rotates only the exact authenticated operation after matching both ledgers.
func RebindParticipant(ctx context.Context, db *gorm.DB, p ParticipantRequest, proof RebindProof, check func(*gorm.DB, model.InboundMoveParticipant, []model.InboundMoveParticipantAction) error) error {
	if !p.KeepDisabled || !validAuthority(p.Authority) || !validBinding(p.OperationID, p.SnapshotDigest) ||
		!validDigest(proof.PreviousCoordinator) || !validDigest(proof.PreviousParticipant) || p.Epoch <= 0 ||
		p.InboundID <= 0 || !validLabel(p.Resource, 255) || len(participantSteps(p)) == 0 || check == nil {
		return ErrInvalidPlan
	}
	return write(ctx, db, func(tx *gorm.DB) error {
		if p.Authority.ParticipantIncarnation != CurrentIncarnation() {
			return ErrPeerRecovery
		}
		if err := lockPeerAuthority(tx, p.CoordinatorGUID); err != nil {
			return err
		}
		var peer model.InboundMovePeer
		if err := locked(tx).Where("coordinator_guid = ?", p.CoordinatorGUID).Take(&peer).Error; err != nil {
			return err
		}
		if peer.CredentialDigest != p.Authority.CredentialDigest ||
			peer.CoordinatorIncarnation != proof.PreviousCoordinator || peer.ParticipantIncarnation != proof.PreviousParticipant {
			return ErrIdentityMismatch
		}
		var receipt model.InboundMoveParticipant
		err := locked(tx).Where("coordinator_guid = ? AND inbound_id = ?", p.CoordinatorGUID, p.InboundID).
			Order("epoch DESC").Take(&receipt).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		mayBeAbsent := !proof.Reserved && len(proof.Required) == 0 && receipt.ActiveResource == nil &&
			(proof.Pending == "" || proof.Pending == ReserveSource || proof.Pending == ReserveDestination ||
				(proof.Aborting && proof.Pending == AbortBeforeCutover))
		if receipt.Epoch > p.Epoch || (receipt.Epoch < p.Epoch && !mayBeAbsent) ||
			(proof.Unstarted && receipt.Epoch == p.Epoch) {
			return ErrPeerRecovery
		}
		if receipt.Epoch == p.Epoch {
			previous := p
			// Another operation may already have rotated the shared enrollment.
			// Check this operation's exact binding and credential independently.
			previous.Authority.CoordinatorIncarnation = receipt.Authority.CoordinatorIncarnation
			previous.Authority.ParticipantIncarnation = receipt.Authority.ParticipantIncarnation
			found, err := findParticipant(locked(tx), previous, &receipt)
			if err != nil {
				return err
			}
			if !found {
				return ErrIdentityMismatch
			}
			var actions []model.InboundMoveParticipantAction
			if err := tx.Where("operation_id = ? AND role = ?", p.OperationID, p.Role).Find(&actions).Error; err != nil {
				return err
			}
			if err := matchRebindLedger(p, proof, receipt, actions); err != nil {
				return err
			}
			if err := check(tx, receipt, actions); err != nil {
				return err
			}
			if err := tx.Model(&receipt).Updates(map[string]any{
				"coordinator_incarnation": p.Authority.CoordinatorIncarnation,
				"participant_incarnation": p.Authority.ParticipantIncarnation,
			}).Error; err != nil {
				return err
			}
		}
		return tx.Model(&peer).Updates(map[string]any{
			"coordinator_incarnation": p.Authority.CoordinatorIncarnation,
			"participant_incarnation": p.Authority.ParticipantIncarnation,
			"recovery_required":       false,
		}).Error
	})
}

func matchRebindLedger(p ParticipantRequest, proof RebindProof, receipt model.InboundMoveParticipant, actions []model.InboundMoveParticipantAction) error {
	seen := make(map[Step]bool, len(actions))
	released := false
	for _, action := range actions {
		step := Step(action.Step)
		digest := p.SnapshotDigest
		if step == CaptureSource {
			digest = proof.SourceDigest
		}
		required := slices.Contains(proof.Required, step)
		allowedAbort := proof.Aborting && proof.Reserved && (step == CaptureSource || step == StageDestination || step == ValidateDestination)
		validStep := slices.Contains(participantSteps(p), step) || (proof.Aborting && step == AbortBeforeCutover)
		if !validStep || action.Epoch != p.Epoch || digest == "" || action.RequestDigest != digest ||
			(!required && step != proof.Pending && !allowedAbort) ||
			(action.ResultDigest != digest && (action.ResultDigest != "" || step != proof.Pending ||
				(step != QuiesceSource && step != VerifyDestination))) {
			return ErrPeerRecovery
		}
		seen[step] = action.ResultDigest != ""
		released = released || step == ReleaseSource || step == ReleaseDestination || step == AbortBeforeCutover
	}
	for _, step := range proof.Required {
		if !seen[step] {
			return ErrPeerRecovery
		}
	}
	if released == (receipt.ActiveResource != nil) {
		return ErrPeerRecovery
	}
	return nil
}

// CommitCoordinatorRebind compares the active job read by the recovery driver before rotating its bindings.
func CommitCoordinatorRebind(ctx context.Context, db *gorm.DB, job *model.InboundMoveJob, source, destination string) error {
	return write(ctx, db, func(tx *gorm.DB) error {
		current := CurrentIncarnation()
		if current == "" {
			return ErrPeerRecovery
		}
		var stored model.InboundMoveJob
		if err := locked(tx).Where("operation_id = ? AND id = ?", job.OperationID, job.Epoch).Take(&stored).Error; err != nil {
			return err
		}
		if !stored.KeepDisabled || stored.ActiveInboundID == nil || *stored.ActiveInboundID != job.InboundID ||
			stored.CoordinatorIncarnation != job.CoordinatorIncarnation || stored.Phase != job.Phase || stored.PendingStep != job.PendingStep ||
			stored.SourceBinding != job.SourceBinding || stored.DestinationBinding != job.DestinationBinding {
			return ErrPeerRecovery
		}
		if stored.Phase == Reserved {
			if stored.CoordinatorIncarnation == current || stored.PendingStep != "" || stored.StepDispatchUntil != 0 {
				return ErrPeerRecovery
			}
			var checkpoints int64
			if err := tx.Model(&model.InboundMoveCheckpoint{}).Where("operation_id = ?", stored.OperationID).Count(&checkpoints).Error; err != nil {
				return err
			}
			if checkpoints != 0 {
				return ErrPeerRecovery
			}
			if err := checkAbortSourceOwnership(tx, &stored); err != nil {
				return err
			}
			// Adopt the old reservation only for cancellation, atomically so
			// Start cannot run between rebinding and persisting the abort.
			return tx.Model(&stored).Updates(map[string]any{
				"coordinator_incarnation": current, "phase": Aborting, "pending_step": string(AbortDestination),
				"source_binding_incarnation": source, "destination_binding_incarnation": destination,
			}).Error
		}
		var finalized int64
		if err := tx.Model(&model.InboundMoveCheckpoint{}).Where("operation_id = ? AND epoch = ? AND step = ?", job.OperationID, job.Epoch, FinalizeOwnership).
			Count(&finalized).Error; err != nil {
			return err
		}
		if finalized > 0 {
			if err := checkDestinationOwnership(tx, &stored); err != nil {
				return err
			}
		} else if err := checkAbortSourceOwnership(tx, &stored); err != nil {
			return err
		}
		return tx.Model(job).Updates(map[string]any{
			"coordinator_incarnation":         current,
			"source_binding_incarnation":      source,
			"destination_binding_incarnation": destination,
		}).Error
	})
}
