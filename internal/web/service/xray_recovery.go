package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const xrayRecoveryReadWait = 3 * time.Second

var xrayRecoveryLockWait = 3 * time.Second

var (
	errXrayRecoveryStale         = errors.New("Xray recovery skipped because the desired configuration could have changed")
	errXrayRecoveryDBUnavailable = errors.New("Xray recovery is waiting for database access")
)

const xrayRecoveryPendingReason = "candidate failed to start; Xray recovery is waiting for database access"

type xrayRecoveryCandidate struct {
	config     *xray.Config
	generation uint64
}

func (s *XrayService) attemptXrayRecovery(candidate *xrayRecoveryCandidate, event *xray.LifecycleEvent) (*xray.Process, error) {
	recovered, err := s.restoreAdditiveXrayConfig(candidate)
	switch {
	case recovered != nil:
		event.NewPID, _ = recovered.LifecycleState()
		xrayState.protectRecoveredCore(candidate.generation)
		s.SetToNeedReconcile()
		if err != nil {
			event.Event, event.Reason = "apply_failed", "tuic_relay_unready"
			// Each slot must stay readable alone: the mismatch text omits the
			// restore clause the TUIC text carries.
			xrayState.setMismatchCause("candidate failed to start")
			xrayState.setTuicCause("previous authorized inbounds were restored, but a TUIC relay is not ready")
		} else {
			event.Event, event.Reason = "restored", "candidate_start_failed"
			xrayState.setMismatchCause("candidate failed to start; previous authorized inbounds were restored")
		}
	case retryableXrayRecoveryDBError(err):
		err = errors.Join(errXrayRecoveryDBUnavailable, err)
		xrayState.setPendingRecovery(candidate)
		event.Event, event.Reason = "recovery_deferred", "database_unavailable"
	default:
		xrayState.setPendingRecovery(nil)
	}
	return recovered, err
}

// restoreAdditiveXrayConfig only restores prior handlers still authorized by
// desired state. Revalidate after preflight and fence the final process launch.
func (s *XrayService) restoreAdditiveXrayConfig(candidate *xrayRecoveryCandidate) (*xray.Process, error) {
	if reaped, _, reapErr := s.reapUnreapedChildrenLocked(); !reaped {
		return nil, fmt.Errorf("restore Xray: %w", reapErr)
	}
	end, allowed := BeginDatabaseWork()
	if !allowed {
		return nil, ErrDatabaseRestoring
	}
	defer end()
	if candidate.generation != database.ConnectionGeneration() {
		return nil, nil
	}

	prior := candidate.config
	db := database.GetDB()
	retained := false
	if err := withXrayRecoveryConnection(db, func(conn *gorm.DB) (err error) {
		retained, err = s.retainsPriorXrayConfigOn(context.Background(), conn, prior)
		return err
	}); err != nil {
		return nil, err
	}
	if !retained {
		return nil, nil
	}
	if err := xray.PreflightConfig(prior); err != nil {
		// The fixed category names the failure without authorizing the
		// candidate or changing the recovery decision.
		return nil, fmt.Errorf("Xray refused the recovery config: %s", xray.ConfigTestMessage(err))
	}

	startStopSeq := xrayState.currentStopSeq()
	startRevocationGen := xrayState.currentRevocationGen()
	restored := xray.NewProcess(prior)
	launched := false
	fence := func(launch func() error) error {
		return withXrayRecoveryConnection(db, func(conn *gorm.DB) error {
			revision, err := xrayRecoveryRevision(conn)
			if err != nil {
				return err
			}
			// Use the pinned connection for the fresh read, including on a one-slot pool.
			retained, err := s.retainsPriorXrayConfigOn(context.Background(), conn, prior)
			if err != nil {
				return err
			}
			if !retained {
				return nil
			}
			if s.beforeRecoveryCommit != nil {
				s.beforeRecoveryCommit()
			}
			tx := conn.Begin()
			if tx.Error != nil {
				return tx.Error
			}
			defer tx.Rollback()
			// SQLite uses BEGIN IMMEDIATE. PostgreSQL excludes concurrent writers
			// of the inputs to GetXrayConfig until the child has been launched.
			if tx.Name() == database.DialectPostgres {
				const lockInputs = "LOCK TABLE settings, inbounds, clients, client_inbounds, client_traffics, client_global_traffics, " +
					"inbound_fallbacks, outbound_subscriptions, nodes, master_routings IN SHARE MODE"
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
			dropGen := sessionDropRequestedGen.Load()
			if pendingXraySessionDrop.Load() || (dropGen != 0 && sessionDropStillUncovered(dropGen)) {
				return errXrayRecoveryStale
			}
			if xrayState.currentRevocationGen() > startRevocationGen {
				return errXrayRecoveryStale
			}
			if isManuallyStopped.Load() || xrayState.currentStopSeq() != startStopSeq {
				return ErrXrayNotRunning
			}
			// The database token detects writes across the pool. When it changes,
			// check the effective config again using the same transaction that
			// excludes its writers through launch. Traffic and unrelated commits
			// can advance the token without changing which handlers are authorized.
			if current != revision {
				retained, err := s.retainsPriorXrayConfigOn(context.Background(), tx, prior)
				if err != nil {
					return err
				}
				if !retained {
					return errXrayRecoveryStale
				}
			}
			// Time can cross an expiry without changing a database revision.
			// Until the accounting worker commits the cutoff, even a matching
			// effective config is insufficient evidence for recovery.
			if err := checkXrayRecoveryCutoffs(tx); err != nil {
				return err
			}
			launched = true
			return launch()
		})
	}
	postVerify := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if databaseRestoring() {
			return ErrDatabaseRestoring
		}
		if candidate.generation != database.ConnectionGeneration() {
			return errXrayRecoveryStale
		}
		return withXrayRecoveryConnectionCtx(ctx, db, func(conn *gorm.DB) error {
			retained, err := s.retainsPriorXrayConfigOn(ctx, conn, prior)
			if err != nil {
				return err
			}
			if !retained {
				return errXrayRecoveryStale
			}
			return checkXrayRecoveryCutoffs(conn.WithContext(ctx))
		})
	}
	auth := xrayLaunchAuthority{
		stopSeq:       startStopSeq,
		generation:    candidate.generation,
		revocationGen: startRevocationGen,
		recovery:      true,
		checkRevoke:   true,
	}
	// Run StartFenced directly first when recovery decides not to launch (retainsPriorXrayConfig false).
	_, _, err := s.startAndVerifyCandidate(restored, true, func(launch func() error) error {
		if err := fence(launch); err != nil {
			return err
		}
		if !launched {
			return errXrayRecoveryNotNeeded
		}
		return nil
	}, postVerify, auth)
	if errors.Is(err, errXrayRecoveryNotNeeded) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("restore Xray: %w", err)
	}
	panelOpenVPN.Apply(prior.OpenVPN)
	return restored, publishTuicRelayReadiness(prior)
}

var errXrayRecoveryNotNeeded = errors.New("Xray recovery skipped because prior config is no longer retained")

func checkXrayRecoveryCutoffs(tx *gorm.DB) error {
	ctx, cancel := context.WithTimeout(tx.Statement.Context, xrayRecoveryReadWait)
	defer cancel()
	now := tx.NowFunc()
	var due []int
	err := tx.WithContext(ctx).Model(&xray.ClientTraffic{}).
		Where("client_traffics.enable = ?", true).
		Where(depletedClientsScanCond, now.UnixMilli(), globalTrafficFreshSince(now)).
		Where(`EXISTS (
			SELECT 1 FROM clients c JOIN client_inbounds ci ON ci.client_id = c.id
			JOIN inbounds i ON i.id = ci.inbound_id
			WHERE c.email = client_traffics.email AND c.enable AND i.enable AND i.node_id IS NULL
		)`).
		Limit(1).Pluck("client_traffics.id", &due).Error
	if err != nil {
		return errors.Join(err, ctx.Err())
	}
	if len(due) != 0 {
		return errXrayRecoveryStale
	}
	return nil
}

func (s *XrayService) retainsPriorXrayConfigOn(ctx context.Context, db *gorm.DB, prior *xray.Config) (bool, error) {
	desired, err := s.readXrayRecoveryConfigCtx(ctx, db)
	if err != nil {
		return false, err
	}
	defer panelOpenVPN.Release(desired.OpenVPN)
	return retainsPriorXrayConfig(desired, prior), nil
}

func (s *XrayService) readXrayRecoveryConfigCtx(parent context.Context, db *gorm.DB) (*xray.Config, error) {
	ctx, cancel := context.WithTimeout(parent, xrayRecoveryReadWait)
	defer cancel()
	config, err := s.getXrayConfig(db.WithContext(ctx), true)
	if err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	return config, ctx.Err()
}

func retryableXrayRecoveryDBError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDatabaseRestoring) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op != nil {
		return true
	}
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok {
		return sqliteErr.Code == sqlite3.ErrBusy || sqliteErr.Code == sqlite3.ErrLocked || sqliteErr.Code == sqlite3.ErrInterrupt
	}
	if pgErr, ok := errors.AsType[interface {
		error
		SQLState() string
	}](err); ok {
		code := pgErr.SQLState()
		switch code {
		case "40001", "40P01", "55P03", "57014", "57P01", "57P02", "57P03", "53300":
			return true
		}
		return strings.HasPrefix(code, "08")
	}
	return false
}

// A shorter SQLite busy timeout bounds BEGIN IMMEDIATE as well as requests
// that are already waiting in the driver's busy handler.
func withXrayRecoveryConnection(db *gorm.DB, work func(*gorm.DB) error) error {
	return withXrayRecoveryConnectionCtx(context.Background(), db, work)
}

func withXrayRecoveryConnectionCtx(parent context.Context, db *gorm.DB, work func(*gorm.DB) error) error {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	return db.WithContext(ctx).Connection(func(pinned *gorm.DB) error {
		conn := pinned.WithContext(parent)
		if conn.Name() != database.DialectSQLite {
			return work(conn)
		}
		var busyMS int
		if err := conn.Raw("PRAGMA busy_timeout").Row().Scan(&busyMS); err != nil {
			return err
		}
		if int64(busyMS) <= xrayRecoveryLockWait.Milliseconds() {
			return work(conn)
		}
		if err := conn.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", xrayRecoveryLockWait.Milliseconds())).Error; err != nil {
			return err
		}
		defer func() {
			if err := conn.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", busyMS)).Error; err != nil {
				// Do not return a modified connection to the general pool.
				if raw, ok := conn.Statement.ConnPool.(*sql.Conn); ok {
					_ = raw.Raw(func(any) error { return driver.ErrBadConn })
				}
				logger.Warning("could not restore the SQLite connection timeout after Xray recovery")
			}
		}()
		return work(conn)
	})
}

// Both tokens detect writes even if the original configuration is restored
// between checks. SQLite's data version must be read on the same connection.
// PostgreSQL's snapshot also captures transactions that finished since the read.
func xrayRecoveryRevision(conn *gorm.DB) (string, error) {
	query := "PRAGMA data_version"
	if conn.Name() == database.DialectPostgres {
		query = "SELECT pg_current_snapshot()::text"
	}
	ctx, cancel := context.WithTimeout(context.Background(), xrayRecoveryReadWait)
	defer cancel()
	var revision string
	err := conn.WithContext(ctx).Raw(query).Row().Scan(&revision)
	return revision, errors.Join(err, ctx.Err())
}
