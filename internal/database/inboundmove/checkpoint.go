package inboundmove

import (
	"context"
	"errors"
	"slices"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type Step string

const (
	ReserveSource       Step = "reserve_source"
	ReserveDestination  Step = "reserve_destination"
	CaptureSource       Step = "capture_source"
	StageDestination    Step = "stage_destination"
	ValidateDestination Step = "validate_destination"
	QuiesceSource       Step = "quiesce_source"
	AccountSource       Step = "account_source"
	ActivateDestination Step = "activate_destination"
	VerifyDestination   Step = "verify_destination"
	FinalizeOwnership   Step = "finalize_ownership"
	CleanupSource       Step = "cleanup_source"
	ReleaseSource       Step = "release_source"
	ReleaseDestination  Step = "release_destination"

	CleanupPending = "cleanup_pending"
	Completed      = "completed"
)

var checkpointOrder = [...]Step{
	ReserveSource, ReserveDestination, CaptureSource, StageDestination, ValidateDestination,
	QuiesceSource, AccountSource, ActivateDestination, VerifyDestination, FinalizeOwnership,
	CleanupSource, ReleaseSource, ReleaseDestination,
}

var disabledCheckpointOrder = [...]Step{
	ReserveSource, ReserveDestination, CaptureSource, StageDestination, ValidateDestination,
	QuiesceSource, VerifyDestination, FinalizeOwnership, CleanupSource, ReleaseSource, ReleaseDestination,
}

func moveCheckpointOrder(job *model.InboundMoveJob) []Step {
	if job.KeepDisabled {
		return disabledCheckpointOrder[:]
	}
	return checkpointOrder[:]
}

type CheckpointAck struct {
	OperationID    string
	Epoch          int64
	Step           Step
	EvidenceDigest string
}

// AcceptCheckpoint advances exactly one durable intent after the caller verifies its acknowledgement.
func AcceptCheckpoint(ctx context.Context, db *gorm.DB, ack CheckpointAck) (model.InboundMoveJob, error) {
	return acceptCheckpoint(ctx, db, ack, false)
}

// ResolveCheckpoint accepts fresh evidence for the uncertain step after a recovery status query.
func ResolveCheckpoint(ctx context.Context, db *gorm.DB, ack CheckpointAck) (model.InboundMoveJob, error) {
	return acceptCheckpoint(ctx, db, ack, true)
}

func acceptCheckpoint(ctx context.Context, db *gorm.DB, ack CheckpointAck, recovering bool) (job model.InboundMoveJob, err error) {
	if ack.Epoch <= 0 || !validBinding(ack.OperationID, ack.EvidenceDigest) {
		return job, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		if err := lockMoveJob(tx, ack.OperationID, ack.Epoch, &job); err != nil {
			return err
		}
		order := moveCheckpointOrder(&job)
		index := slices.Index(order, ack.Step)
		if index < 0 {
			return ErrInvalidPhase
		}
		finalizeIndex := slices.Index(order, FinalizeOwnership)
		var prior model.InboundMoveCheckpoint
		err := tx.Where("operation_id = ? AND step = ?", ack.OperationID, ack.Step).Take(&prior).Error
		switch {
		case err == nil:
			if prior.Epoch != ack.Epoch || prior.EvidenceDigest != ack.EvidenceDigest {
				return ErrIdentityMismatch
			}
			return nil
		case !errors.Is(err, gorm.ErrRecordNotFound):
			return err
		}
		if job.ActiveInboundID == nil || *job.ActiveInboundID != job.InboundID || job.PendingStep != string(ack.Step) {
			return ErrInvalidPhase
		}
		if recovering {
			if job.Phase != RecoveryRequired {
				return ErrInvalidPhase
			}
		} else if job.Phase != Executing && job.Phase != CleanupPending {
			return ErrInvalidPhase
		}
		if ack.Step == QuiesceSource && job.KeepDisabled && job.SourceNodeID != 0 {
			if err := setMoveSourceDisabled(tx, &job); err != nil {
				return err
			}
		}
		if ack.Step == FinalizeOwnership {
			if err := finalizeOwnership(tx, &job, ack.EvidenceDigest); err != nil {
				return err
			}
		} else if index > finalizeIndex {
			if err := checkDestinationOwnership(tx, &job); err != nil {
				return err
			}
		}

		if err := tx.Create(&model.InboundMoveCheckpoint{
			OperationID: ack.OperationID, Step: string(ack.Step), Epoch: ack.Epoch, EvidenceDigest: ack.EvidenceDigest,
		}).Error; err != nil {
			return err
		}
		updates := map[string]any{"step_dispatch_until": 0}
		if ack.Step == ReleaseDestination {
			updates["phase"], updates["pending_step"], updates["active_inbound_id"] = Completed, "", nil
		} else {
			phase := Executing
			if index >= finalizeIndex {
				phase = CleanupPending
			}
			updates["phase"], updates["pending_step"] = phase, string(order[index+1])
		}
		return tx.Model(&job).Updates(updates).Error
	})
	if err != nil {
		return model.InboundMoveJob{}, err
	}
	return job, nil
}

func lockMoveJob(tx *gorm.DB, operationID string, epoch int64, job *model.InboundMoveJob) error {
	if err := locked(tx).Where("operation_id = ?", operationID).Take(job).Error; err != nil {
		return err
	}
	if job.Epoch != epoch {
		return ErrIdentityMismatch
	}
	return checkCoordinatorIncarnation(job.CoordinatorIncarnation)
}

func checkDestinationOwnership(tx *gorm.DB, job *model.InboundMoveJob) error {
	var inbound model.Inbound
	if err := locked(tx).Select("id", "node_id", "tag", "origin_node_guid", "enable").Take(&inbound, job.InboundID).Error; err != nil {
		return err
	}
	if inboundNodeID(inbound.NodeID) != job.DestinationNodeID || (job.KeepDisabled && inbound.Enable) {
		return ErrInvalidPhase
	}
	if job.InboundTag != "" && (inbound.Tag != job.InboundTag || inbound.OriginNodeGuid != job.DestinationNodeGUID) {
		return ErrIdentityMismatch
	}
	if job.DestinationNodeGUID != "" {
		var node model.Node
		if err := locked(tx).Select("id", "guid", "enable").Take(&node, job.DestinationNodeID).Error; err != nil {
			return err
		}
		if node.Guid != job.DestinationNodeGUID || !node.Enable {
			return ErrIdentityMismatch
		}
	}
	return nil
}
