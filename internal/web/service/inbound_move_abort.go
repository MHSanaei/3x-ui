package service

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// abortMoveParticipant is serialized with forward participant actions. It
// never deletes the source; only an exact, disabled staged destination.
func abortMoveParticipant(ctx context.Context, intent inboundmove.ParticipantIntent) (receipt model.InboundMoveParticipant, action model.InboundMoveParticipantAction, err error) {
	db := database.GetDB()
	prior, evidence, err := inboundmove.ReadPeerStepStatus(ctx, db, intent)
	if err == nil {
		if prior.ActiveResource != nil || evidence.ResultDigest != intent.RequestDigest || intent.RequestDigest != intent.Participant.SnapshotDigest {
			return receipt, action, inboundmove.ErrIdentityMismatch
		}
		return prior, evidence, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return receipt, action, err
	}
	p := intent.Participant
	prior, _, err = inboundmove.ReadPeerStepStatus(ctx, db, inboundmove.ParticipantIntent{Participant: p})
	missing := errors.Is(err, gorm.ErrRecordNotFound) && intent.AllowUnreservedAbort
	if err != nil && !missing {
		return receipt, action, err
	}
	if !missing && prior.ActiveResource == nil {
		return receipt, action, inboundmove.ErrInvalidPhase
	}
	if p.Role == inboundmove.Destination && prior.LocalInboundID != 0 {
		row, err := readMoveParticipantInbound(db.WithContext(ctx), &prior)
		if err != nil {
			return receipt, action, err
		}
		if row.Enable {
			return receipt, action, inboundmove.ErrInvalidPhase
		}
		if err := checkMoveSourceListener(ctx, row.Tag, false); err != nil {
			return receipt, action, err
		}
	}
	err = submitTrafficWrite(func() error {
		receipt, action, err = inboundmove.ApplyParticipantAbort(ctx, db, intent, func(tx *gorm.DB, current *model.InboundMoveParticipant) error {
			if !missing && current.LocalInboundID != prior.LocalInboundID {
				return inboundmove.ErrIdentityMismatch
			}
			if p.Role == inboundmove.Destination && current.LocalInboundID == 0 {
				return nil
			}
			row, err := readMoveParticipantInbound(tx, current)
			if err != nil {
				return err
			}
			if p.Role == inboundmove.Source {
				return nil
			}
			if row.Enable {
				return inboundmove.ErrInvalidPhase
			}
			// Do not erase usage or canonical clients: normal inbound deletion
			// preserves traffic rows across detach/re-attach, including shared clients.
			_, err = (&InboundService{}).deleteInboundRow(tx, row.Id)
			return err
		})
		return err
	})
	if err == nil {
		InvalidateSubData()
	}
	return
}

// abortDisabledInboundMove resumes durable destination-then-source release.
// It shares the per-operation exclusion with explicit and background recovery.
func abortDisabledInboundMove(ctx context.Context, db *gorm.DB, operationID string, epoch int64) error {
	release, err := acquireDisabledMoveDriver(operationID)
	if err != nil {
		return err
	}
	defer release()
	var job model.InboundMoveJob
	if err := db.WithContext(ctx).Where("operation_id = ? AND id = ?", operationID, epoch).Take(&job).Error; err != nil {
		return err
	}
	if job.Phase == inboundmove.Cancelled {
		return nil
	}
	unstarted := job.Phase == inboundmove.Reserved && job.CoordinatorIncarnation != inboundmove.CurrentIncarnation()
	if !unstarted && !inboundmove.CanAbortBeforeCutover(job.Phase, inboundmove.Step(job.PendingStep)) {
		return inboundmove.ErrInvalidPhase
	}
	guid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		return err
	}
	if err := reconcileDisabledMoveAuthority(ctx, db, &job, guid); err != nil {
		return err
	}
	if err := submitTrafficWrite(func() error {
		job, err = inboundmove.BeginAbort(ctx, db, operationID, epoch)
		return err
	}); err != nil {
		return err
	}
	if job.Phase == inboundmove.Cancelled {
		return nil
	}
	for range 2 {
		step := inboundmove.Step(job.PendingStep)
		id, peerGUID, binding, role := job.DestinationNodeID, job.DestinationNodeGUID, job.DestinationBinding, inboundmove.Destination
		if step == inboundmove.AbortSource {
			id, peerGUID, binding, role = job.SourceNodeID, job.SourceNodeGUID, job.SourceBinding, inboundmove.Source
		} else if step != inboundmove.AbortDestination {
			return inboundmove.ErrInvalidPhase
		}
		if id != 0 {
			var node model.Node
			if err := db.WithContext(ctx).Where("guid = ? AND enable = ?", peerGUID, true).Take(&node, id).Error; err != nil {
				return err
			}
			remote, err := runtime.GetManager().RemoteFor(&node)
			if err != nil {
				return err
			}
			reserveStep := inboundmove.ReserveDestination
			if role == inboundmove.Source {
				reserveStep = inboundmove.ReserveSource
			}
			var reservation model.InboundMoveCheckpoint
			err = db.WithContext(ctx).Where("operation_id = ? AND step = ?", operationID, reserveStep).Take(&reservation).Error
			unacknowledged := errors.Is(err, gorm.ErrRecordNotFound)
			if err != nil && !unacknowledged {
				return err
			}
			if !unacknowledged && (reservation.Epoch != epoch || reservation.EvidenceDigest != job.SnapshotDigest) {
				return inboundmove.ErrIdentityMismatch
			}
			req := runtime.InboundMovePeerRequest{
				AllowUnreservedAbort: unacknowledged,
				Peer:                 runtime.InboundMovePeerIdentity{Version: runtime.InboundMovePeerVersion, GUID: peerGUID, Incarnation: binding.Incarnation},
				CoordinatorGUID:      guid, CoordinatorIncarnation: job.CoordinatorIncarnation, OperationID: job.OperationID, Epoch: job.Epoch,
				InboundID: job.InboundID, Role: role, Resource: binding.Resource, ExpectedLocalID: binding.InboundID, KeepDisabled: true,
				SnapshotDigest: job.SnapshotDigest, Step: string(inboundmove.AbortBeforeCutover), RequestDigest: job.SnapshotDigest,
			}
			status, err := remote.ApplyInboundMovePeer(ctx, req)
			if err != nil {
				return err
			}
			if status.Active || status.EvidenceDigest != req.RequestDigest || (role == inboundmove.Source && status.LocalInboundID != binding.InboundID) {
				return inboundmove.ErrIdentityMismatch
			}
		}
		// The master has no separate staged row to release before ownership commits.
		if err := submitTrafficWrite(func() error {
			job, err = inboundmove.AcceptAbort(ctx, db, inboundmove.CheckpointAck{OperationID: operationID, Epoch: epoch, Step: step, EvidenceDigest: job.SnapshotDigest})
			return err
		}); err != nil {
			return err
		}
		if job.Phase == inboundmove.Cancelled {
			InvalidateSubData()
			return nil
		}
	}
	return inboundmove.ErrInvalidPhase
}
