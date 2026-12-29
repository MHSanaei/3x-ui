package inboundmove

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

var (
	processIncarnation = uuid.NewString()
	ErrPeerRecovery    = errors.New("inbound move peer requires authenticated recovery")
)

// CurrentIncarnation changes when the process or its published database pool is replaced.
func CurrentIncarnation() string {
	if database.GetDB() == nil {
		return ""
	}
	value := sha256.Sum256([]byte(processIncarnation + ":" + strconv.FormatUint(database.ConnectionGeneration(), 10)))
	return hex.EncodeToString(value[:])
}

func checkCoordinatorIncarnation(incarnation string) error {
	if incarnation != "" && incarnation != CurrentIncarnation() {
		return ErrPeerRecovery
	}
	return nil
}

// EnrollPeer records an administrator-approved binding after verifying the peer's existing state.
// Wire negotiations must use ObservePeer so that a missing row after restore cannot act as enrollment.
func EnrollPeer(ctx context.Context, db *gorm.DB, guid string, auth model.InboundMoveAuthority) error {
	if !validLabel(guid, 128) || !validAuthority(auth) {
		return ErrInvalidPlan
	}
	return write(ctx, db, func(tx *gorm.DB) error {
		if auth.ParticipantIncarnation != CurrentIncarnation() {
			return ErrPeerRecovery
		}
		if err := lockPeerAuthority(tx, guid); err != nil {
			return err
		}
		peer := model.InboundMovePeer{
			CoordinatorGUID: guid, CoordinatorIncarnation: auth.CoordinatorIncarnation,
			ParticipantIncarnation: auth.ParticipantIncarnation, CredentialDigest: auth.CredentialDigest,
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&peer)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrIdentityMismatch
		}
		return nil
	})
}

// RefreshIdlePeerEnrollment allows explicit re-enrollment, also after the coordinator's
// credential was replaced, while preserving the participant epoch history.
func RefreshIdlePeerEnrollment(ctx context.Context, db *gorm.DB, guid string, auth model.InboundMoveAuthority) error {
	if !validLabel(guid, 128) || !validAuthority(auth) || auth.ParticipantIncarnation != CurrentIncarnation() {
		return ErrInvalidPlan
	}
	return write(ctx, db, func(tx *gorm.DB) error {
		if err := lockPeerAuthority(tx, guid); err != nil {
			return err
		}
		var peer model.InboundMovePeer
		if err := locked(tx).Where("coordinator_guid = ?", guid).Take(&peer).Error; err != nil {
			return err
		}
		var other int64
		if err := tx.Model(&model.InboundMovePeer{}).Where("credential_digest = ? AND coordinator_guid <> ?", auth.CredentialDigest, guid).
			Count(&other).Error; err != nil {
			return err
		}
		if other != 0 {
			return ErrIdentityMismatch
		}
		var active int64
		if err := tx.Model(&model.InboundMoveParticipant{}).Where("coordinator_guid = ? AND active_resource IS NOT NULL", guid).
			Count(&active).Error; err != nil {
			return err
		}
		if active != 0 {
			return ErrPeerRecovery
		}
		return tx.Model(&peer).Updates(map[string]any{
			"coordinator_incarnation": auth.CoordinatorIncarnation,
			"participant_incarnation": auth.ParticipantIncarnation,
			"credential_digest":       auth.CredentialDigest,
			"recovery_required":       false,
		}).Error
	})
}

// ObservePeer checks an authenticated negotiation against enrollment and freezes changed generations.
// CredentialDigest must be derived from the verified connection by the caller.
func ObservePeer(ctx context.Context, db *gorm.DB, guid string, auth model.InboundMoveAuthority) error {
	if !validLabel(guid, 128) || !validAuthority(auth) {
		return ErrInvalidPlan
	}
	if auth.ParticipantIncarnation != CurrentIncarnation() {
		return ErrPeerRecovery
	}
	var recoveryRequired bool
	err := write(ctx, db, func(tx *gorm.DB) error {
		if auth.ParticipantIncarnation != CurrentIncarnation() {
			return ErrPeerRecovery
		}
		if err := lockPeerAuthority(tx, guid); err != nil {
			return err
		}
		var peer model.InboundMovePeer
		err := locked(tx).Where("coordinator_guid = ?", guid).Take(&peer).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrPeerRecovery
		}
		if err != nil {
			return err
		}
		if peer.CredentialDigest != auth.CredentialDigest {
			return ErrIdentityMismatch
		}
		if peer.RecoveryRequired {
			recoveryRequired = true
			return nil
		}
		if peer.CoordinatorIncarnation != auth.CoordinatorIncarnation || peer.ParticipantIncarnation != auth.ParticipantIncarnation {
			recoveryRequired = true
			return tx.Model(&peer).Update("recovery_required", true).Error
		}
		return nil
	})
	if err == nil && recoveryRequired {
		return ErrPeerRecovery
	}
	return err
}

func authorizePeerAction(tx *gorm.DB, p ParticipantRequest) error {
	bound := p.Authority != (model.InboundMoveAuthority{})
	if bound {
		if !validAuthority(p.Authority) {
			return ErrInvalidPlan
		}
		if p.Authority.ParticipantIncarnation != CurrentIncarnation() {
			return ErrPeerRecovery
		}
	}
	if err := lockPeerAuthority(tx, p.CoordinatorGUID); err != nil {
		return err
	}
	var peer model.InboundMovePeer
	err := locked(tx).Where("coordinator_guid = ?", p.CoordinatorGUID).Take(&peer).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if bound {
			return ErrPeerRecovery
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !bound || peer.CredentialDigest != p.Authority.CredentialDigest {
		return ErrIdentityMismatch
	}
	if peer.RecoveryRequired || peer.CoordinatorIncarnation != p.Authority.CoordinatorIncarnation ||
		peer.ParticipantIncarnation != p.Authority.ParticipantIncarnation {
		return ErrPeerRecovery
	}
	return nil
}

func validAuthority(auth model.InboundMoveAuthority) bool {
	return validDigest(auth.CoordinatorIncarnation) && validDigest(auth.ParticipantIncarnation) && validDigest(auth.CredentialDigest)
}

func lockPeerAuthority(tx *gorm.DB, guid string) error {
	if tx.Name() != database.DialectPostgres {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(?, hashtext(?))", 0x584d4155, guid).Error
}
