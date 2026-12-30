package service

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

type clientAlreadyAbsentError struct{ error }

// IsClientAlreadyAbsent identifies the specific desired-state absence returned by DeleteByEmail.
func IsClientAlreadyAbsent(err error) bool {
	var absent *clientAlreadyAbsentError
	return errors.As(err, &absent)
}

// Keep the bound row until matching runtime-only VLESS credentials have been removed.
// A restart before this finishes leaves the receiver able to validate and retry the original binding.
func (s *ClientService) removeBoundVLESSRemnants(ctx context.Context, record *model.ClientRecord, target clientDeleteTarget) error {
	if record.UUID == "" || record.CreatedAt <= 0 {
		return nil
	}
	mgr := runtime.GetManager()
	if mgr == nil {
		return runtime.DeleteInventoryUnavailable
	}
	local, ok := mgr.Local().(*runtime.Local)
	if !ok || currentXrayProcess() == nil {
		return runtime.DeleteInventoryUnavailable
	}
	if !lock.TryLock() {
		return runtime.DeleteInventoryUnavailable
	}
	defer lock.Unlock()
	if pendingXrayRestart.Load() != nil || isNeedXrayReconcile.Load() {
		return runtime.DeleteInventoryUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := local.RemoveBoundVLESSRemnants(ctx, record.Email, record.UUID, func() error {
		// The local mutation lock prevents a newer runtime add between this proof and removal.
		// Keep the traffic writer free while inventory and gRPC removal are in flight.
		return readNodeSnapshot(database.GetDB().WithContext(ctx), func(tx *gorm.DB) error {
			if err := target.check(tx, record.Email); err != nil {
				return err
			}
			var attached bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM client_inbounds WHERE client_id = ?)", record.Id).Scan(&attached).Error; err != nil {
				return err
			}
			if attached {
				return runtime.DeleteDesiredRecordPresent
			}
			memberships, err := s.findInboundIdsByClientEmail(tx, record.Email)
			if err != nil {
				return err
			}
			if len(memberships) != 0 {
				return runtime.DeleteLegacyMembership
			}
			return nil
		})
	})
	var reason runtime.DeletePendingReason
	if err != nil && !errors.Is(err, errClientDeleteIncarnationChanged) && !errors.As(err, &reason) {
		return errors.Join(runtime.DeleteInventoryUnavailable, err)
	}
	return err
}

// VerifyNodeClientDeletion checks the running core and outstanding child deletes.
func (s *XrayService) VerifyNodeClientDeletion(ctx context.Context, email string) (bool, error) {
	return s.verifyClientGone(ctx, email, func(tx *gorm.DB) error {
		return refuseLegacyMembership(tx, email, runtime.DeleteLegacyMembership)
	})
}

// VerifyNodeReplicaRetirement is the same for a retired copy, and tells of a child that refuses to retire its own.
func (s *XrayService) VerifyNodeReplicaRetirement(ctx context.Context, email string) (bool, error) {
	return s.verifyClientGone(ctx, email, func(tx *gorm.DB) error {
		var refused bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM node_pending_replica_retirements WHERE email = ? AND recovery_state NOT IN ('', ?))",
			email, replicaRetireStateUnsupported).Scan(&refused).Error; err != nil {
			return err
		}
		if refused {
			return runtime.ReplicaConflictChildConflict
		}
		return refuseLegacyMembership(tx, email, runtime.ReplicaConflictHasMemberships)
	})
}

// refuseLegacyMembership is reason while the settings of an inbound still name email.
func refuseLegacyMembership(tx *gorm.DB, email string, reason error) error {
	inbounds, err := (&ClientService{}).findInboundIdsByClientEmail(tx, email)
	if err != nil || len(inbounds) == 0 {
		return err
	}
	return reason
}

// verifyClientGone reports whether nothing here or below holds email any more: storage, the queues to the
// children and the running core, which must not change during the check. remnant looks for what else would count.
func (s *XrayService) verifyClientGone(ctx context.Context, email string, remnant func(tx *gorm.DB) error) (bool, error) {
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
		if err := tx.Raw("SELECT CASE WHEN EXISTS(SELECT 1 FROM clients WHERE email = ?) THEN 'desired_record_present' "+
			"WHEN EXISTS(SELECT 1 FROM node_pending_client_deletes WHERE email = ?) THEN 'child_delete_pending' "+
			"WHEN EXISTS(SELECT 1 FROM node_pending_replica_retirements WHERE email = ? AND recovery_state IN ('', ?)) THEN 'child_delete_pending' ELSE '' END",
			email, email, email, replicaRetireStateUnsupported).Scan(&blocked).Error; err != nil {
			return err
		}
		if blocked != "" {
			return runtime.DeletePendingReason(blocked)
		}
		return remnant(tx)
	}); err != nil {
		return false, err
	}
	if !absent {
		// Reconcile only after ruling out desired records, memberships and child work.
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
