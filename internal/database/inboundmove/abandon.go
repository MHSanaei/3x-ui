package inboundmove

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// AbandonMove frees the reservation of a participant whose coordinator gave the move up.
const AbandonMove Step = "abandon_move"

// CanAbandon leaves out a running move: its driver still sends commands to the participants.
func CanAbandon(phase string) bool {
	return phase == Reserved || phase == RecoveryRequired || phase == Aborting
}

// Abandon ends a move without asking its participants: the inbound stays with the host on record, and each node a
// command may have reached is owed a release. settle runs in the same transaction, told whether the hosts changed.
func Abandon(ctx context.Context, db *gorm.DB, operationID string, epoch int64, settle func(tx *gorm.DB, job model.InboundMoveJob, moved bool) error) (job model.InboundMoveJob, err error) {
	err = write(ctx, db, func(tx *gorm.DB) error {
		// The incarnation is not compared: an abandoned move never resumes, whichever process began it.
		if err := locked(tx).Where("operation_id = ? AND id = ?", operationID, epoch).Take(&job).Error; err != nil {
			return err
		}
		if job.ActiveInboundID == nil && (job.Phase == Completed || job.Phase == Cancelled) {
			return nil
		}
		if !job.KeepDisabled || !CanAbandon(job.Phase) {
			return ErrInvalidPhase
		}
		var steps []Step
		if err := tx.Model(&model.InboundMoveCheckpoint{}).Where("operation_id = ? AND epoch = ?", operationID, epoch).
			Pluck("step", &steps).Error; err != nil {
			return err
		}
		done := make(map[Step]bool, len(steps))
		for _, step := range steps {
			done[step] = true
		}
		if err := settle(tx, job, done[FinalizeOwnership]); err != nil {
			return err
		}
		phase := Cancelled
		if done[FinalizeOwnership] {
			phase = Completed
		}
		contacted := job.Phase != Reserved
		return tx.Model(&job).Updates(map[string]any{
			"phase": phase, "pending_step": "", "active_inbound_id": nil, "step_dispatch_until": 0,
			"source_release_owed":      contacted && job.SourceNodeID != 0 && !done[ReleaseSource] && !done[AbortSource],
			"destination_release_owed": contacted && job.DestinationNodeID != 0 && !done[AbortDestination],
		}).Error
	})
	return job, err
}

// OwedReleases lists the abandoned moves whose reservation a node may still hold. A node that is
// another server by now holds none of them.
func OwedReleases(ctx context.Context, db *gorm.DB, nodeID int, guid string) ([]model.InboundMoveJob, error) {
	var jobs []model.InboundMoveJob
	err := db.WithContext(ctx).
		Where("(source_release_owed = ? AND source_node_id = ? AND source_node_guid = ?) OR (destination_release_owed = ? AND destination_node_id = ? AND destination_node_guid = ?)",
			true, nodeID, guid, true, nodeID, guid).
		Order("id").Find(&jobs).Error
	return jobs, err
}

// AcceptRelease records that the participant in role no longer holds the reservation.
func AcceptRelease(ctx context.Context, db *gorm.DB, epoch int64, role string) error {
	column := "destination_release_owed"
	if role == Source {
		column = "source_release_owed"
	}
	return write(ctx, db, func(tx *gorm.DB) error {
		return tx.Model(&model.InboundMoveJob{}).Where("id = ?", epoch).Update(column, false).Error
	})
}

// ReleaseAbandoned frees the reservation of a move its coordinator gave up, at whatever step it stopped. The
// generations are not compared, as either panel may have restarted since: the credential and the exact binding are.
func ReleaseAbandoned(ctx context.Context, db *gorm.DB, p ParticipantRequest) (receipt model.InboundMoveParticipant, err error) {
	if !p.KeepDisabled || !validBinding(p.OperationID, p.SnapshotDigest) || !validAuthority(p.Authority) ||
		!validLabel(p.CoordinatorGUID, 128) || !validLabel(p.Resource, 255) || p.Epoch <= 0 || p.InboundID <= 0 ||
		len(participantSteps(p)) == 0 {
		return receipt, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		if err := lockPeerAuthority(tx, p.CoordinatorGUID); err != nil {
			return err
		}
		err := locked(tx).Where("operation_id = ? AND role = ?", p.OperationID, p.Role).Take(&receipt).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Nobody else can have a reservation here, or make one later: there is nothing to free or to remember.
			if enrolled, err := isEnrolledPeer(tx, p); err != nil || !enrolled {
				return err
			}
			// A newer move of this inbound already refuses a reservation that arrives late.
			if receipt, err = sealUnreservedParticipant(tx, p); errors.Is(err, ErrPeerRecovery) {
				receipt, err = model.InboundMoveParticipant{}, nil
			}
			return err
		}
		if err != nil || receipt.ActiveResource == nil {
			return err
		}
		if receipt.CoordinatorGUID != p.CoordinatorGUID || receipt.InboundID != p.InboundID || receipt.Epoch != p.Epoch ||
			receipt.Resource != p.Resource || receipt.SnapshotDigest != p.SnapshotDigest ||
			receipt.Authority.CredentialDigest != p.Authority.CredentialDigest {
			return ErrIdentityMismatch
		}
		return tx.Model(&receipt).Update("active_resource", nil).Error
	})
	return receipt, err
}

func isEnrolledPeer(tx *gorm.DB, p ParticipantRequest) (bool, error) {
	var rows int64
	err := tx.Model(&model.InboundMovePeer{}).
		Where("coordinator_guid = ? AND credential_digest = ?", p.CoordinatorGUID, p.Authority.CredentialDigest).Count(&rows).Error
	return rows != 0, err
}

// HeldElsewhere is a reservation on this panel that another panel's move holds.
func HeldElsewhere(db *gorm.DB) *gorm.DB {
	return db.Model(&model.InboundMoveParticipant{}).Where("keep_disabled = ? AND active_resource IS NOT NULL", true)
}

// ReleaseHeldElsewhere frees such a reservation without its coordinator, for a panel that is gone. The inbound
// stays as it is, and a coordinator that comes back is refused every further step.
func ReleaseHeldElsewhere(ctx context.Context, db *gorm.DB, operationID string, epoch int64) error {
	return write(ctx, db, func(tx *gorm.DB) error {
		return HeldElsewhere(tx).Where("operation_id = ? AND epoch = ?", operationID, epoch).Update("active_resource", nil).Error
	})
}
