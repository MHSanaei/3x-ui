package service

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const inboundMoveRPCTimeout = 10 * time.Second

// inboundMoveStepDriver returns validated evidence from the bound participant.
// Looking up a step must be read-only even when the participant has no receipt.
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
	record := func(ctx context.Context, ack inboundmove.CheckpointAck) (job model.InboundMoveJob, err error) {
		err = submitTrafficWrite(func() error {
			job, err = accept(ctx, db, ack)
			return err
		})
		return job, err
	}
	if step == inboundmove.FinalizeOwnership {
		return record(ctx, inboundmove.CheckpointAck{
			OperationID: operationID, Epoch: epoch, Step: step, EvidenceDigest: dispatch.VerifiedDigest,
		})
	}

	stepCtx, cancel := context.WithTimeout(ctx, inboundMoveRPCTimeout)
	defer cancel()
	var ack inboundmove.CheckpointAck
	if dispatch.LookupOnly {
		ack, err = driver.LookupMoveStep(stepCtx, dispatch.Job, step)
	} else {
		var snapshot *inboundMoveSnapshot
		if step == inboundmove.CaptureSource {
			var captured inboundMoveSnapshot
			captured, err = readInboundMoveSnapshot(stepCtx, db, operationID, epoch)
			snapshot = &captured
		}
		if err == nil {
			ack, err = driver.ExecuteMoveStep(stepCtx, dispatch.Job, step, snapshot)
		}
	}
	if err == nil && (ack.OperationID != operationID || ack.Epoch != epoch || ack.Step != step) {
		err = inboundmove.ErrIdentityMismatch
	}
	recordCtx, stopRecording := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stopRecording()
	if err == nil {
		if job, acceptErr := record(recordCtx, ack); acceptErr == nil {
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
