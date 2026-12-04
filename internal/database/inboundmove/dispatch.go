package inboundmove

import (
	"context"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

var ErrDispatchInProgress = errors.New("inbound move step already has a live dispatch")

type Dispatch struct {
	Job            model.InboundMoveJob
	Step           Step
	LookupOnly     bool
	VerifiedDigest string
}

// ClaimPendingStep serializes permission to send the command, then releases the
// transaction. An expired dispatch only authorizes an evidence lookup.
func ClaimPendingStep(ctx context.Context, db *gorm.DB, operationID string, epoch int64, timeout time.Duration) (dispatch Dispatch, err error) {
	if timeout <= 0 {
		return dispatch, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		job := &dispatch.Job
		if err := lockMoveJob(tx, operationID, epoch, job); err != nil {
			return err
		}
		if job.Phase == Completed || job.Phase == Cancelled {
			return nil
		}
		if job.ActiveInboundID == nil || *job.ActiveInboundID != job.InboundID ||
			(job.Phase != Executing && job.Phase != CleanupPending && job.Phase != RecoveryRequired) {
			return ErrInvalidPhase
		}
		dispatch.Step = Step(job.PendingStep)
		if !slices.Contains(moveCheckpointOrder(job), dispatch.Step) {
			return ErrInvalidPhase
		}
		dispatch.LookupOnly = job.Phase == RecoveryRequired
		if dispatch.Step == FinalizeOwnership {
			var verified model.InboundMoveCheckpoint
			if err := tx.Where("operation_id = ? AND step = ? AND epoch = ?", operationID, VerifyDestination, epoch).Take(&verified).Error; err != nil {
				return err
			}
			dispatch.VerifiedDigest = verified.EvidenceDigest
			return nil
		}
		if dispatch.LookupOnly {
			return nil
		}
		now := time.Now()
		if job.StepDispatchUntil > now.UnixMilli() {
			return ErrDispatchInProgress
		}
		if job.StepDispatchUntil != 0 {
			dispatch.LookupOnly = true
			return tx.Model(job).Update("phase", RecoveryRequired).Error
		}
		return tx.Model(job).Update("step_dispatch_until", now.Add(timeout).UnixMilli()).Error
	})
	if err != nil {
		return Dispatch{}, err
	}
	return dispatch, nil
}
