package service

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

const externalSubHwidKey = "externalSubHwid"

// The permit serializes first-time creation and lets a waiting fetch meet its deadline.
var externalSubHwidPermit = make(chan struct{}, 1)

// ExternalSubscriptionHwid is the X-HWID every subscription fetch sends, so an
// HWID-limited provider counts this panel as one device. Empty: DB unreachable.
func ExternalSubscriptionHwid() string {
	hwid, _ := ExternalSubscriptionHwidContext(context.Background())
	return hwid
}

// ExternalSubscriptionHwidContext bounds both admission and the database lookup.
// A database failure keeps the historical empty-header fallback.
func ExternalSubscriptionHwidContext(ctx context.Context) (string, error) {
	select {
	case externalSubHwidPermit <- struct{}{}:
		defer func() { <-externalSubHwidPermit }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	db := database.GetDB()
	if db == nil {
		return "", nil
	}
	db = db.WithContext(ctx)
	var row model.Setting
	err := db.Where("key = ?", externalSubHwidKey).First(&row).Error
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", err
	}
	if value := strings.TrimSpace(row.Value); err == nil && value != "" {
		return value, nil
	}
	hwid := "3x-ui-server-" + uuid.NewString()
	row = model.Setting{Key: externalSubHwidKey, Value: hwid}
	if err := db.Where(model.Setting{Key: externalSubHwidKey}).FirstOrCreate(&row).Error; err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		logger.Warningf("persisting the external subscription hwid failed: %v", err)
		return "", nil
	}
	InvalidateSettingKey(externalSubHwidKey)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(row.Value) == "" {
		return hwid, nil
	}
	return strings.TrimSpace(row.Value), nil
}
