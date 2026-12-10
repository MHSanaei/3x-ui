package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// RetireManagedReplica conditionally retires an unattached receiver client row
// only when durable upstream ownership, frozen original identity, and zero
// surviving memberships all hold under the serialized writer and parent lock.
func (s *ClientService) RetireManagedReplica(ctx context.Context, req runtime.RetireReplicaRequest) (downstreamPending bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		return false, &clientAlreadyAbsentError{errors.New("replica retirement requires a client email")}
	}
	if req.Identity == "" {
		return false, runtime.ReplicaConflictOriginalUnknown
	}
	masterGuid := strings.TrimSpace(req.MasterGuid)
	if masterGuid == "" {
		return false, runtime.ReplicaConflictMasterRequired
	}

	generation := database.ConnectionGeneration()
	db := database.GetDB().WithContext(ctx)

	existing, err := s.GetRecordByEmail(db, email)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		legacyMemberships, legacyErr := s.findInboundIdsByClientEmail(db, email)
		if legacyErr != nil {
			return false, legacyErr
		}
		if len(legacyMemberships) != 0 {
			return false, runtime.ReplicaConflictHasMemberships
		}
		return false, &clientAlreadyAbsentError{errors.New("managed replica already absent")}
	}
	if err != nil {
		return false, err
	}
	if conflict := checkManagedReplicaEligibility(db, s, existing, masterGuid, req.Identity, ""); conflict != nil {
		return false, conflict
	}

	boundVersion := existing.ClientDeleteVersion()
	target := clientDeleteTarget{id: existing.Id, identity: boundVersion}
	if existing.UUID != "" && existing.CreatedAt > 0 {
		if remErr := s.removeBoundVLESSRemnants(ctx, existing, target); remErr != nil {
			if errors.Is(remErr, errClientDeleteIncarnationChanged) {
				return false, runtime.ReplicaConflictIdentityMismatch
			}
			if errors.Is(remErr, runtime.DeleteDesiredRecordPresent) || errors.Is(remErr, runtime.DeleteLegacyMembership) {
				return false, runtime.ReplicaConflictHasMemberships
			}
			return false, remErr
		}
	}

	var promotedNodes []int
	var retired bool
	err = runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if generation != database.ConnectionGeneration() {
			return ErrDatabaseRestoring
		}
		var current model.ClientRecord
		q := tx.Where("id = ?", existing.Id)
		if tx.Name() == database.DialectPostgres {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Take(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				var replacement int
				if scanErr := tx.Model(&model.ClientRecord{}).Select("id").Where("email = ?", email).Scan(&replacement).Error; scanErr != nil {
					return scanErr
				}
				if replacement != 0 {
					return runtime.ReplicaConflictIdentityMismatch
				}
				return &clientAlreadyAbsentError{errors.New("managed replica already absent")}
			}
			return err
		}
		if current.Email != email {
			return runtime.ReplicaConflictIdentityMismatch
		}
		if conflict := checkManagedReplicaEligibility(tx, s, &current, masterGuid, req.Identity, boundVersion); conflict != nil {
			return conflict
		}

		var promoteErr error
		promotedNodes, promoteErr = promoteClientReplicaRetirementsTx(tx, []int{current.Id})
		if promoteErr != nil {
			return promoteErr
		}
		if err := adjustGroupBaselinesForRemovedTraffic(tx, []string{current.Email}); err != nil {
			return err
		}
		if err := tx.Where("client_id = ?", current.Id).Delete(&model.ClientExternalLink{}).Error; err != nil {
			return err
		}
		res := tx.Where("id = ? AND email = ? AND replica_owner_guid = ?", current.Id, current.Email, masterGuid).
			Where(noClientMembership).Delete(&model.ClientRecord{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return runtime.ReplicaConflictHasMemberships
		}
		if subID := strings.TrimSpace(current.SubID); subID != "" {
			if err := deleteUnownedOrphanHWIDs(tx, []string{subID}); err != nil {
				return err
			}
		}
		if err := deleteFinalOrphanTraffic(tx, []string{current.Email}); err != nil {
			return err
		}
		retired = true
		return nil
	}, func() {
		NotifyReplicaRetirementsPending(promotedNodes...)
	})
	if err != nil {
		return false, err
	}
	if retired {
		InvalidateSubData()
	}
	return len(promotedNodes) > 0, nil
}

func checkManagedReplicaEligibility(tx *gorm.DB, s *ClientService, record *model.ClientRecord, masterGuid, identity, boundVersion string) error {
	if record.ReplicaOwnerGuid == "" {
		return runtime.ReplicaConflictNotOwned
	}
	if record.ReplicaOwnerGuid != masterGuid {
		return runtime.ReplicaConflictOwnerMismatch
	}
	if record.ClientDeleteIdentity() != identity {
		return runtime.ReplicaConflictIdentityMismatch
	}
	if boundVersion != "" && record.ClientDeleteVersion() != boundVersion {
		return runtime.ReplicaConflictIdentityMismatch
	}
	var attached bool
	if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM client_inbounds WHERE client_id = ?)", record.Id).Scan(&attached).Error; err != nil {
		return err
	}
	if attached {
		return runtime.ReplicaConflictHasMemberships
	}
	legacyMemberships, err := s.findInboundIdsByClientEmail(tx, record.Email)
	if err != nil {
		return err
	}
	if len(legacyMemberships) != 0 {
		return runtime.ReplicaConflictHasMemberships
	}
	return nil
}

// VerifyNodeReplicaRetirement verifies that the retired replica is absent from
// storage, downstream queues, legacy memberships, and the running Xray core.
func (s *XrayService) VerifyNodeReplicaRetirement(ctx context.Context, email string) (bool, error) {
	mgr := runtime.GetManager()
	if mgr == nil {
		return false, nil
	}
	verifier, ok := mgr.Local().(interface {
		VerifyClientAbsent(context.Context, string) (bool, error)
		ClientCredentialEpoch() [5]uint64
	})
	if !ok {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	db := database.GetDB().WithContext(ctx)
	process := currentXrayProcess()
	if process == nil || pendingXrayRestart.Load() != nil || isNeedXrayReconcile.Load() {
		return false, nil
	}
	appliedConfig := process.GetConfig()
	credentialEpoch := verifier.ClientCredentialEpoch()
	for _, epoch := range credentialEpoch {
		if epoch%2 != 0 {
			return false, nil
		}
	}
	absent, err := verifier.VerifyClientAbsent(ctx, email)
	if err != nil {
		return false, err
	}
	if err := readNodeSnapshot(db, func(tx *gorm.DB) error {
		var blocked string
		if err := tx.Raw(
			"SELECT CASE "+
				"WHEN EXISTS(SELECT 1 FROM clients WHERE email = ?) THEN 'desired_record_present' "+
				"WHEN EXISTS(SELECT 1 FROM node_pending_client_deletes WHERE email = ?) THEN 'child_delete_pending' "+
				"WHEN EXISTS(SELECT 1 FROM node_pending_replica_retirements WHERE email = ? AND recovery_state IN ('', ?)) THEN 'child_delete_pending' "+
				"WHEN EXISTS(SELECT 1 FROM node_pending_replica_retirements WHERE email = ? AND recovery_state NOT IN ('', ?)) THEN 'child_replica_conflict' "+
				"ELSE '' END",
			email, email, email, replicaRetireStateUnsupported, email, replicaRetireStateUnsupported,
		).Scan(&blocked).Error; err != nil {
			return err
		}
		if blocked == string(runtime.ReplicaConflictChildConflict) {
			return runtime.ReplicaConflictChildConflict
		}
		if blocked != "" {
			return runtime.DeletePendingReason(blocked)
		}
		legacyMemberships, err := (&ClientService{}).findInboundIdsByClientEmail(tx, email)
		if err != nil {
			return err
		}
		if len(legacyMemberships) != 0 {
			return runtime.ReplicaConflictHasMemberships
		}
		return nil
	}); err != nil {
		return false, err
	}
	if !absent {
		s.SetToNeedReconcile()
		return false, runtime.DeleteRuntimeRemnant
	}
	if !lock.TryLock() {
		return false, nil
	}
	defer lock.Unlock()
	return process == currentXrayProcess() && appliedConfig == process.GetConfig() &&
		pendingXrayRestart.Load() == nil && !isNeedXrayReconcile.Load() &&
		credentialEpoch == verifier.ClientCredentialEpoch(), ctx.Err()
}
