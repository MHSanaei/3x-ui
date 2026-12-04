package service

import (
	"context"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
	"gorm.io/gorm"
)

const subscriptionFetchAdmissionTimeout = 100 * time.Millisecond

// QueueSubscriptionFetch advances the timestamp for clients sharing a subscription.
// The returned channel reports completion, or is nil for an empty subscription ID.
func QueueSubscriptionFetch(ctx context.Context, subID string, observedAt int64) (<-chan error, error) {
	if strings.TrimSpace(subID) == "" {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	end, allowed := beginDatabaseWork(true)
	if !allowed {
		return nil, ErrDatabaseRestoring
	}
	req := &trafficWriteRequest{done: make(chan error, 1), apply: func() (writeErr error) {
		defer end()
		defer func() {
			if writeErr != nil {
				logger.Warning("Failed to persist subscription fetch timestamp")
			}
		}()
		// A completed response no longer owns the accepted timestamp write.
		writeCtx, cancel := context.WithTimeout(context.Background(), trafficWriterSubmitTimeout)
		defer cancel()
		return database.GetDB().WithContext(writeCtx).Transaction(func(tx *gorm.DB) error {
			if err := database.LockPostgresWriter(tx); err != nil {
				return err
			}
			return tx.Model(&xray.ClientTraffic{}).
				Where("email IN (SELECT email FROM clients WHERE sub_id = ?)", subID).
				Where("(last_sub_fetch IS NULL OR last_sub_fetch < ?)", observedAt).
				Update("last_sub_fetch", observedAt).Error
		})
	}}
	admissionCtx, cancel := context.WithTimeout(ctx, subscriptionFetchAdmissionTimeout)
	defer cancel()
	queued, err := enqueueTrafficWrite(admissionCtx, req, true)
	if err != nil {
		end()
		return nil, err
	}
	if !queued {
		req.done <- safeApply(req.apply)
	}
	return req.done, nil
}
