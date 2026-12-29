package service

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const inboundMoveRPCTimeout = 10 * time.Second

// inboundMoveStepDriver returns validated evidence from the bound participant.
// Background lookup is read-only; an explicit recovery driver may retry the same bound intent.
type inboundMoveStepDriver interface {
	ExecuteMoveStep(context.Context, model.InboundMoveJob, inboundmove.Step, *inboundMoveSnapshot) (inboundmove.CheckpointAck, error)
	LookupMoveStep(context.Context, model.InboundMoveJob, inboundmove.Step) (inboundmove.CheckpointAck, error)
}

// advanceInboundMove performs at most one transition. Remote side effects run
// outside the database transaction and any ambiguous outcome retains the fence.
func advanceInboundMove(ctx context.Context, db *gorm.DB, driver inboundMoveStepDriver, operationID string, epoch int64) (model.InboundMoveJob, error) {
	if driver == nil {
		return model.InboundMoveJob{}, inboundmove.ErrInvalidPlan
	}
	dispatch, err := inboundmove.ClaimPendingStep(ctx, db, operationID, epoch, inboundMoveRPCTimeout)
	if err != nil || dispatch.Step == "" {
		return dispatch.Job, err
	}
	step := dispatch.Step
	accept := inboundmove.AcceptCheckpoint
	if dispatch.LookupOnly {
		accept = inboundmove.ResolveCheckpoint
	}
	if step == inboundmove.FinalizeOwnership {
		accept = finalizeInboundMove(accept)
	}
	record := func(ctx context.Context, ack inboundmove.CheckpointAck) (job model.InboundMoveJob, err error) {
		err = submitTrafficWrite(func() error {
			job, err = accept(ctx, db, ack)
			return err
		})
		return job, err
	}
	if step == inboundmove.FinalizeOwnership {
		job, err := record(ctx, inboundmove.CheckpointAck{
			OperationID: operationID, Epoch: epoch, Step: step, EvidenceDigest: dispatch.VerifiedDigest,
		})
		if err == nil {
			InvalidateSubData()
		}
		return job, err
	}

	stepCtx, cancel := context.WithTimeout(ctx, inboundMoveRPCTimeout)
	defer cancel()
	quiescing := dispatch.Job.KeepDisabled && step == inboundmove.QuiesceSource
	if quiescing && dispatch.Job.SourceNodeID == 0 && !dispatch.LookupOnly {
		err = submitTrafficWrite(func() error {
			return inboundmove.DisableSourceForMove(stepCtx, db, operationID, epoch)
		})
		if err == nil {
			InvalidateSubData()
		}
	}
	var ack inboundmove.CheckpointAck
	if err == nil {
		switch {
		case quiescing && dispatch.Job.SourceNodeID == 0:
			if recovery, ok := driver.(interface {
				RecoverLocalQuiescence(context.Context, model.InboundMoveJob) error
			}); dispatch.LookupOnly && ok {
				err = recovery.RecoverLocalQuiescence(stepCtx, dispatch.Job)
			}
			if err == nil {
				ack, err = quiesceLocalMoveSource(stepCtx, dispatch)
			}
		case dispatch.LookupOnly:
			ack, err = driver.LookupMoveStep(stepCtx, dispatch.Job, step)
		default:
			ack, err = executeMoveStep(stepCtx, db, driver, dispatch)
		}
	}
	if err == nil && (ack.OperationID != operationID || ack.Epoch != epoch || ack.Step != step) {
		err = inboundmove.ErrIdentityMismatch
	}
	recordCtx, stopRecording := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stopRecording()
	if err == nil {
		if job, acceptErr := record(recordCtx, ack); acceptErr == nil {
			if quiescing && dispatch.Job.SourceNodeID != 0 {
				InvalidateSubData()
			}
			return job, nil
		} else {
			err = acceptErr
		}
	}
	if !dispatch.LookupOnly {
		err = errors.Join(err, inboundmove.RequireRecovery(recordCtx, db, operationID, epoch, step))
	}
	return model.InboundMoveJob{}, err
}

type acceptMoveCheckpoint func(context.Context, *gorm.DB, inboundmove.CheckpointAck) (model.InboundMoveJob, error)

// finalizeInboundMove keeps on file, with the change of owner, which copy the source has to drop. A repeated
// checkpoint finds the inbound on its destination and records nothing.
func finalizeInboundMove(accept acceptMoveCheckpoint) acceptMoveCheckpoint {
	return func(ctx context.Context, db *gorm.DB, ack inboundmove.CheckpointAck) (job model.InboundMoveJob, err error) {
		err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := database.LockPostgresWriter(tx); err != nil {
				return err
			}
			var move model.InboundMoveJob
			if err := tx.Select("inbound_id", "source_node_id").Where("operation_id = ?", ack.OperationID).Take(&move).Error; err != nil {
				return err
			}
			var moving []model.Inbound
			if err := tx.Where("id = ? AND node_id = ?", move.InboundID, move.SourceNodeID).Limit(1).Find(&moving).Error; err != nil {
				return err
			}
			for i := range moving {
				if err := recordNodeInboundMovedTx(tx, &moving[i]); err != nil {
					return err
				}
			}
			job, err = accept(ctx, tx, ack)
			return err
		})
		return job, err
	}
}

func executeMoveStep(ctx context.Context, db *gorm.DB, driver inboundMoveStepDriver, dispatch inboundmove.Dispatch) (inboundmove.CheckpointAck, error) {
	job, step := dispatch.Job, dispatch.Step
	var snapshot *inboundMoveSnapshot
	if step == inboundmove.CaptureSource || (job.KeepDisabled && step == inboundmove.StageDestination) {
		captured, err := readInboundMoveSnapshot(ctx, db, job.OperationID, job.Epoch, step)
		if err != nil {
			return inboundmove.CheckpointAck{}, err
		}
		snapshot = &captured
	}
	return driver.ExecuteMoveStep(ctx, job, step, snapshot)
}

func quiesceLocalMoveSource(ctx context.Context, dispatch inboundmove.Dispatch) (inboundmove.CheckpointAck, error) {
	job := dispatch.Job
	xraySvc := new(XrayService)
	var err error
	if dispatch.LookupOnly {
		err = xraySvc.verifyLocalInboundMoveSourceDisabled(ctx, job.OperationID, job.Epoch)
	} else {
		err = xraySvc.QuiesceLocalInboundMoveSource(ctx, job.OperationID, job.Epoch)
	}
	if err != nil {
		return inboundmove.CheckpointAck{}, err
	}
	return inboundmove.CheckpointAck{
		OperationID: job.OperationID, Epoch: job.Epoch, Step: inboundmove.QuiesceSource, EvidenceDigest: job.SnapshotDigest,
	}, nil
}
