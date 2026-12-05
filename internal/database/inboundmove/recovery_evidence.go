package inboundmove

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type PeerRecoveryEvidence struct {
	CoordinatorGUID        string `json:"coordinatorGuid"`
	CoordinatorIncarnation string `json:"coordinatorIncarnation"`
	ParticipantIncarnation string `json:"participantIncarnation"`
	InboundID              int    `json:"inboundId"`
	HighWaterEpoch         int64  `json:"highWaterEpoch"`
	OperationID            string `json:"operationId,omitempty"`
	Role                   string `json:"role,omitempty"`
	Resource               string `json:"resource,omitempty"`
	SnapshotDigest         string `json:"snapshotDigest,omitempty"`
	KeepDisabled           bool   `json:"keepDisabled"`
	Active                 bool   `json:"active"`
	RecoveryRequired       bool   `json:"recoveryRequired"`
}

// ReadPeerRecoveryEvidence allows the enrolled credential to inspect history
// during recovery. It cannot update enrollment, grant a lease or release a
// reservation. A DB receipt alone says nothing about the running listener.
func ReadPeerRecoveryEvidence(ctx context.Context, db *gorm.DB, coordinator, credential string, inboundID int) (evidence PeerRecoveryEvidence, err error) {
	if !validLabel(coordinator, 128) || !validDigest(credential) || inboundID <= 0 {
		return evidence, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		if err := lockPeerAuthority(tx, coordinator); err != nil {
			return err
		}
		var peer model.InboundMovePeer
		err := locked(tx).Where("coordinator_guid = ?", coordinator).Take(&peer).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrPeerRecovery
		}
		if err != nil {
			return err
		}
		if peer.CredentialDigest != credential {
			return ErrIdentityMismatch
		}
		evidence = PeerRecoveryEvidence{
			CoordinatorGUID: coordinator, CoordinatorIncarnation: peer.CoordinatorIncarnation,
			ParticipantIncarnation: peer.ParticipantIncarnation, InboundID: inboundID,
			RecoveryRequired: peer.RecoveryRequired || peer.ParticipantIncarnation != CurrentIncarnation(),
		}
		var latest model.InboundMoveParticipant
		err = tx.Where("coordinator_guid = ? AND inbound_id = ?", coordinator, inboundID).Order("epoch DESC").Take(&latest).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		evidence.HighWaterEpoch, evidence.OperationID = latest.Epoch, latest.OperationID
		evidence.Role, evidence.Resource, evidence.SnapshotDigest = latest.Role, latest.Resource, latest.SnapshotDigest
		evidence.KeepDisabled = latest.KeepDisabled
		evidence.Active = latest.ActiveResource != nil
		evidence.RecoveryRequired = evidence.RecoveryRequired ||
			latest.Authority.CoordinatorIncarnation != peer.CoordinatorIncarnation ||
			latest.Authority.ParticipantIncarnation != peer.ParticipantIncarnation
		return nil
	})
	if err != nil {
		return PeerRecoveryEvidence{}, err
	}
	return evidence, nil
}
