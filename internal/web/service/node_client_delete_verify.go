package service

import (
	"context"
	"errors"
	"time"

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

// VerifyNodeClientDeletion checks the running core and outstanding child deletes.
func (s *XrayService) VerifyNodeClientDeletion(ctx context.Context, email string) (bool, error) {
	mgr := runtime.GetManager()
	if mgr == nil {
		return false, nil
	}
	verifier, ok := mgr.Local().(interface {
		VerifyClientAbsent(context.Context, string) (bool, error)
	})
	if !ok {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	db := database.GetDB().WithContext(ctx)
	var sidecar int
	// Configured sidecars can still own credentials before their managers are reattached.
	if err := db.Model(&model.Inbound{}).Select("1").Where("node_id IS NULL AND protocol IN ?",
		[]model.Protocol{model.MTProto, model.TUIC, model.AmneziaWG}).Limit(1).Scan(&sidecar).Error; err != nil || sidecar != 0 {
		return false, err
	}
	process := currentXrayProcess()
	absent, err := verifier.VerifyClientAbsent(ctx, email)
	if err != nil {
		return false, err
	}
	if !absent {
		// Retry through the normal reconciler when the live core still has the user.
		s.SetToNeedReconcile()
		return false, nil
	}
	var obligation int
	if err := db.Model(&model.NodePendingClientDelete{}).Select("1").Where("email = ?", email).Limit(1).Scan(&obligation).Error; err != nil {
		return false, err
	}
	var desired int64
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Count(&desired).Error; err != nil {
		return false, err
	}
	return obligation == 0 && desired == 0 && process == currentXrayProcess(), ctx.Err()
}
