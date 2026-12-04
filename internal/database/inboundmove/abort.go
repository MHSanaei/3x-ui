package inboundmove

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	Aborting                = "aborting"
	AbortDestination   Step = "abort_destination"
	AbortSource        Step = "abort_source"
	AbortBeforeCutover Step = "abort_before_cutover"
)

// CanAbortBeforeCutover deliberately excludes an uncertain quiesce: source
// availability must not be inferred from an absent coordinator acknowledgement.
func CanAbortBeforeCutover(phase string, step Step) bool {
	if phase == Aborting {
		return step == AbortDestination || step == AbortSource
	}
	return phase == RecoveryRequired && (step == CaptureSource || step == StageDestination || step == ValidateDestination)
}

func checkAbortSourceOwnership(tx *gorm.DB, job *model.InboundMoveJob) error {
	var row model.Inbound
	if err := locked(tx).Select("id", "node_id", "tag", "origin_node_guid").Take(&row, job.InboundID).Error; err != nil {
		return err
	}
	if row.Tag != job.InboundTag || inboundNodeID(row.NodeID) != job.SourceNodeID ||
		(job.SourceNodeID != 0 && row.OriginNodeGuid != "" && row.OriginNodeGuid != job.SourceNodeGUID) {
		return ErrIdentityMismatch
	}
	return nil
}

// BeginAbort persists the terminal direction before any release request. Both
// reservations must have been acknowledged; never infer that a missing reserve
// receipt means a delayed reserve cannot still arrive.
func BeginAbort(ctx context.Context, db *gorm.DB, operationID string, epoch int64) (job model.InboundMoveJob, err error) {
	err = write(ctx, db, func(tx *gorm.DB) error {
		if err := lockMoveJob(tx, operationID, epoch, &job); err != nil {
			return err
		}
		if job.Phase == Cancelled {
			return nil
		}
		if !job.KeepDisabled || job.ActiveInboundID == nil || *job.ActiveInboundID != job.InboundID ||
			!CanAbortBeforeCutover(job.Phase, Step(job.PendingStep)) {
			return ErrInvalidPhase
		}
		if err := checkAbortSourceOwnership(tx, &job); err != nil {
			return err
		}
		if job.Phase == Aborting {
			return nil
		}
		for _, step := range []Step{ReserveSource, ReserveDestination} {
			var ack model.InboundMoveCheckpoint
			if err := tx.Where("operation_id = ? AND step = ? AND epoch = ?", operationID, step, epoch).Take(&ack).Error; err != nil {
				return err
			}
			if ack.EvidenceDigest != job.SnapshotDigest {
				return ErrIdentityMismatch
			}
		}
		var cutover int64
		if err := tx.Model(&model.InboundMoveCheckpoint{}).Where("operation_id = ? AND step IN ?", operationID,
			[]Step{QuiesceSource, VerifyDestination, FinalizeOwnership, CleanupSource}).Count(&cutover).Error; err != nil {
			return err
		}
		if cutover != 0 {
			return ErrInvalidPhase
		}
		return tx.Model(&job).Updates(map[string]any{"phase": Aborting, "pending_step": string(AbortDestination), "step_dispatch_until": 0}).Error
	})
	return
}

// AcceptAbort releases the central fence only after exact destination and source
// abort receipts. A failed transaction leaves the phase resumable.
func AcceptAbort(ctx context.Context, db *gorm.DB, ack CheckpointAck) (job model.InboundMoveJob, err error) {
	err = write(ctx, db, func(tx *gorm.DB) error {
		if err := lockMoveJob(tx, ack.OperationID, ack.Epoch, &job); err != nil {
			return err
		}
		if !job.KeepDisabled || ack.EvidenceDigest != job.SnapshotDigest || (ack.Step != AbortDestination && ack.Step != AbortSource) {
			return ErrIdentityMismatch
		}
		var prior model.InboundMoveCheckpoint
		err := tx.Where("operation_id = ? AND step = ?", ack.OperationID, ack.Step).Take(&prior).Error
		if err == nil {
			if prior.Epoch != ack.Epoch || prior.EvidenceDigest != ack.EvidenceDigest {
				return ErrIdentityMismatch
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if job.Phase != Aborting || job.PendingStep != string(ack.Step) || job.ActiveInboundID == nil || *job.ActiveInboundID != job.InboundID {
			return ErrInvalidPhase
		}
		if err := checkAbortSourceOwnership(tx, &job); err != nil {
			return err
		}
		if ack.Step == AbortSource {
			var dest model.InboundMoveCheckpoint
			if err := tx.Where("operation_id = ? AND step = ? AND epoch = ?", ack.OperationID, AbortDestination, ack.Epoch).Take(&dest).Error; err != nil {
				return err
			}
			if dest.EvidenceDigest != job.SnapshotDigest {
				return ErrIdentityMismatch
			}
		}
		if err := tx.Create(&model.InboundMoveCheckpoint{OperationID: ack.OperationID, Epoch: ack.Epoch, Step: string(ack.Step), EvidenceDigest: ack.EvidenceDigest}).Error; err != nil {
			return err
		}
		if ack.Step == AbortDestination {
			return tx.Model(&job).Update("pending_step", string(AbortSource)).Error
		}
		return tx.Model(&job).Updates(map[string]any{"phase": Cancelled, "pending_step": "", "active_inbound_id": nil, "step_dispatch_until": 0}).Error
	})
	return
}

// ApplyParticipantAbort atomically records a terminal receipt and releases the
// exact reservation. No new forward action can run after active_resource is cleared.
func ApplyParticipantAbort(ctx context.Context, db *gorm.DB, intent ParticipantIntent, apply func(*gorm.DB, *model.InboundMoveParticipant) error) (receipt model.InboundMoveParticipant, action model.InboundMoveParticipantAction, err error) {
	p := intent.Participant
	if !p.KeepDisabled || !validAuthority(p.Authority) || !validBinding(p.OperationID, p.SnapshotDigest) ||
		intent.Step != AbortBeforeCutover || intent.RequestDigest != p.SnapshotDigest || apply == nil ||
		(p.Role != Source && p.Role != Destination) {
		return receipt, action, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		var err error
		receipt, err = lockAuthorizedParticipant(tx, p)
		if err != nil {
			return err
		}
		action, err = readParticipantAction(tx, p, AbortBeforeCutover)
		if err == nil {
			if action.RequestDigest != intent.RequestDigest || action.ResultDigest != intent.RequestDigest || receipt.ActiveResource != nil {
				return ErrIdentityMismatch
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if receipt.ActiveResource == nil {
			return ErrInvalidPhase
		}
		var prior []model.InboundMoveParticipantAction
		if err := tx.Where("operation_id = ? AND role = ?", p.OperationID, p.Role).Find(&prior).Error; err != nil {
			return err
		}
		staged := false
		for _, item := range prior {
			if item.Epoch != p.Epoch || item.ResultDigest == "" {
				return ErrInvalidPhase
			}
			step := Step(item.Step)
			if step == StageDestination {
				staged = true
			}
			if (p.Role == Source && step != CaptureSource) || (p.Role == Destination && step != StageDestination && step != ValidateDestination) {
				return ErrInvalidPhase
			}
		}
		if p.Role == Destination && staged != (receipt.LocalInboundID > 0) {
			return ErrIdentityMismatch
		}
		if err := apply(tx, &receipt); err != nil {
			return err
		}
		action = model.InboundMoveParticipantAction{OperationID: p.OperationID, Role: p.Role, Epoch: p.Epoch, Step: string(AbortBeforeCutover), RequestDigest: intent.RequestDigest, ResultDigest: intent.RequestDigest}
		if err := tx.Create(&action).Error; err != nil {
			return err
		}
		return tx.Model(&receipt).Update("active_resource", nil).Error
	})
	if err != nil {
		return model.InboundMoveParticipant{}, model.InboundMoveParticipantAction{}, err
	}
	return
}
