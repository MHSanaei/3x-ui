package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const xrayRecoveryLockWait = 3 * time.Second

var errXrayRecoveryStale = errors.New("Xray recovery skipped because the desired configuration could have changed")

// restoreAdditiveXrayConfig only restores prior handlers still authorized by
// desired state. Revalidate after preflight and fence the final process launch.
func (s *XrayService) restoreAdditiveXrayConfig(prior *xray.Config) (*xray.Process, error) {
	end, allowed := BeginDatabaseWork()
	if !allowed {
		return nil, ErrDatabaseRestoring
	}
	defer end()

	desired, err := s.GetXrayConfig()
	if err != nil || !retainsPriorXrayConfig(desired, prior) {
		return nil, nil
	}
	if err := xray.PreflightConfig(prior); err != nil {
		return nil, errors.New("Xray refused the recovery config")
	}
	db := database.GetDB()
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	// The fenced connection and the config builder's reads need separate slots.
	if pool.Stats().MaxOpenConnections == 1 {
		return nil, nil
	}
	poolGeneration := database.ConnectionGeneration()
	acquireCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var recovery *xray.Process
	err = db.WithContext(acquireCtx).Connection(func(conn *gorm.DB) error {
		conn = conn.WithContext(context.Background())
		revision, err := xrayRecoveryRevision(conn)
		if err != nil {
			return err
		}
		// The preflight and direct SQL edits can outpace the settings cache.
		InvalidateSettingKey("xrayTemplateConfig")
		InvalidateSettingKey("panelOutbound")
		desired, err := s.getXrayConfig(db, true)
		if err != nil || !retainsPriorXrayConfig(desired, prior) {
			return nil
		}
		if s.beforeRecoveryCommit != nil {
			s.beforeRecoveryCommit()
		}
		candidate := xray.NewProcess(prior)
		if err := candidate.StartFenced(func(launch func() error) error {
			tx := conn.Begin()
			if tx.Error != nil {
				return tx.Error
			}
			defer tx.Rollback()
			// SQLite uses BEGIN IMMEDIATE. PostgreSQL excludes concurrent writers
			// of the inputs to GetXrayConfig until the child has been launched.
			if tx.Name() == database.DialectPostgres {
				const lockInputs = "LOCK TABLE settings, inbounds, clients, client_inbounds, client_traffics, " +
					"inbound_fallbacks, outbound_subscriptions, nodes IN SHARE MODE"
				// Let an in-flight accounting tick finish before checking authorization.
				lockCtx, cancelLock := context.WithTimeout(context.Background(), xrayRecoveryLockWait)
				err := tx.WithContext(lockCtx).Exec(lockInputs).Error
				cancelLock()
				if err != nil {
					return fmt.Errorf("lock Xray config inputs for recovery: %w", err)
				}
			}
			current, err := xrayRecoveryRevision(tx)
			if err != nil {
				return err
			}
			if poolGeneration != database.ConnectionGeneration() {
				return errXrayRecoveryStale
			}
			// The database token detects writes across the pool. When it changes,
			// check the effective config again using the same transaction that
			// excludes its writers through launch. Traffic and unrelated commits
			// can advance the token without changing which handlers are authorized.
			if current != revision {
				desired, err := s.getXrayConfig(tx, true)
				if err != nil || !retainsPriorXrayConfig(desired, prior) {
					return errXrayRecoveryStale
				}
			}
			return launch()
		}); err != nil {
			return err
		}
		recovery = candidate
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("restore Xray: %w", err)
	}
	if recovery == nil {
		return nil, nil
	}
	if err := recovery.CheckStartup(xrayStartupWindow); err != nil {
		return nil, fmt.Errorf("restore Xray: %w", err)
	}
	xrayState.replace(recovery)
	return recovery, publishTuicRelayReadiness(prior)
}

// Both tokens detect writes even if the original configuration is restored
// between checks. SQLite's data version must be read on the same connection.
// PostgreSQL's snapshot also captures transactions that finished since the read.
func xrayRecoveryRevision(conn *gorm.DB) (string, error) {
	query := "PRAGMA data_version"
	if conn.Name() == database.DialectPostgres {
		query = "SELECT pg_current_snapshot()::text"
	}
	var revision string
	err := conn.Raw(query).Row().Scan(&revision)
	return revision, err
}
