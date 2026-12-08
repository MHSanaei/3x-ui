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

var (
	errXrayRecoveryStale     = errors.New("Xray recovery skipped because the desired configuration could have changed")
	errXrayRecoveryDBTimeout = errors.New("Xray recovery is waiting for database access")
)

const xrayRecoveryPendingReason = "candidate failed to start; Xray recovery is waiting for database access"

type xrayRecoveryCandidate struct {
	config     *xray.Config
	generation uint64
}

func (s *XrayService) attemptXrayRecovery(candidate *xrayRecoveryCandidate, event *xray.LifecycleEvent) (*xray.Process, error) {
	recovered, err := s.restoreAdditiveXrayConfig(candidate)
	switch {
	case errors.Is(err, errXrayRecoveryDBTimeout):
		xrayState.setPendingRecovery(candidate)
		event.Event, event.Reason = "recovery_deferred", "database_timeout"
	case recovered != nil:
		event.Event, event.Reason = "restored", "candidate_start_failed"
		event.NewPID, _ = recovered.LifecycleState()
		xrayState.holdBack("candidate failed to start; previous authorized inbounds were restored")
		s.SetToNeedReconcile()
	default:
		xrayState.setPendingRecovery(nil)
	}
	return recovered, err
}

// restoreAdditiveXrayConfig only restores prior handlers still authorized by
// desired state. Revalidate after preflight and fence the final process launch.
func (s *XrayService) restoreAdditiveXrayConfig(candidate *xrayRecoveryCandidate) (*xray.Process, error) {
	end, allowed := BeginDatabaseWork()
	if !allowed {
		return nil, ErrDatabaseRestoring
	}
	defer end()
	if candidate.generation != database.ConnectionGeneration() {
		return nil, nil
	}

	prior := candidate.config
	desired, err := s.GetXrayConfig()
	if err != nil || !retainsPriorXrayConfig(desired, prior) {
		return nil, nil
	}
	if err := xray.PreflightConfig(prior); err != nil {
		return nil, errors.New("Xray refused the recovery config")
	}
	db := database.GetDB()
	acquireCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var recovery *xray.Process
	err = db.WithContext(acquireCtx).Connection(func(conn *gorm.DB) error {
		conn = conn.WithContext(context.Background())
		revision, err := xrayRecoveryRevision(conn)
		if err != nil {
			return err
		}
		// Use the pinned connection for the fresh read, including on a one-slot pool.
		desired, err := s.getXrayConfig(conn, true)
		if err != nil || !retainsPriorXrayConfig(desired, prior) {
			return nil
		}
		if s.beforeRecoveryCommit != nil {
			s.beforeRecoveryCommit()
		}
		restored := xray.NewProcess(prior)
		if err := restored.StartFenced(func(launch func() error) error {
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
				timedOut := errors.Is(lockCtx.Err(), context.DeadlineExceeded)
				cancelLock()
				if err != nil {
					if timedOut && !errors.Is(err, context.DeadlineExceeded) {
						err = errors.Join(context.DeadlineExceeded, err)
					}
					return fmt.Errorf("lock Xray config inputs for recovery: %w", err)
				}
			}
			current, err := xrayRecoveryRevision(tx)
			if err != nil {
				return err
			}
			if candidate.generation != database.ConnectionGeneration() {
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
		recovery = restored
		return nil
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = errors.Join(errXrayRecoveryDBTimeout, err)
		}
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
