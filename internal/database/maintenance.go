package database

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
)

// PostgreSQL scopes advisory keys to a database. Share this key with writer transactions.
const postgresMaintenanceKey int64 = 0x3378756964626d74

const MaintenanceWait = 5 * time.Second

var ErrMaintenanceBusy = errors.New("database maintenance lock is busy; the database is in use by another process")

type maintenanceBackend interface {
	setMode(context.Context, bool) error
	close() error
}

// MaintenanceLease holds a shared runtime or exclusive maintenance lock independently of the app pool.
type MaintenanceLease struct {
	backend maintenanceBackend
}

var runtimeMaintenanceLease atomic.Pointer[MaintenanceLease]

func SetRuntimeMaintenanceLease(lease *MaintenanceLease) {
	runtimeMaintenanceLease.Store(lease)
}

func AcquireConfiguredMaintenance(ctx context.Context, exclusive bool) (*MaintenanceLease, error) {
	if config.GetDBKind() == DialectPostgres {
		return AcquirePostgresMaintenance(ctx, config.GetDBDSN(), exclusive)
	}
	return AcquireSQLiteMaintenance(ctx, config.GetDBPath(), exclusive)
}

// TryConfiguredMaintenance checks once for contention but still bounds connection setup by ctx.
func TryConfiguredMaintenance(ctx context.Context, exclusive bool) (*MaintenanceLease, error) {
	return AcquireConfiguredMaintenance(context.WithValue(ctx, noMaintenanceRetry{}, true), exclusive)
}

type noMaintenanceRetry struct{}

func AcquirePostgresMaintenance(ctx context.Context, dsn string, exclusive bool) (*MaintenanceLease, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("configure PostgreSQL maintenance connection: %w", err)
	}
	cfg.RuntimeParams["application_name"] = "3x-ui-maintenance"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect for PostgreSQL maintenance: %w", err)
	}
	return acquireMaintenance(ctx, &postgresMaintenance{conn: conn}, exclusive)
}

// SQLiteDatabasePath resolves the file that a restore must replace. Its
// maintenance sidecars must keep the same path before and after replacement.
func SQLiteDatabasePath(dbPath string) (string, error) {
	target, err := filepath.Abs(dbPath)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return "", err
	}
	target = filepath.Join(parent, filepath.Base(target))
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return target, nil
}

func AcquireSQLiteMaintenance(ctx context.Context, dbPath string, exclusive bool) (*MaintenanceLease, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, err
	}
	target, err := SQLiteDatabasePath(dbPath)
	if err != nil {
		return nil, err
	}
	intent, err := os.OpenFile(target+".maintenance-intent", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	owner, err := os.OpenFile(target+".maintenance-lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		_ = intent.Close()
		return nil, err
	}
	return acquireMaintenance(ctx, &sqliteMaintenance{owner: owner, intent: intent}, exclusive)
}

func acquireMaintenance(ctx context.Context, backend maintenanceBackend, exclusive bool) (*MaintenanceLease, error) {
	lease := &MaintenanceLease{backend: backend}
	if err := lease.SetExclusive(ctx, exclusive); err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	return lease, nil
}

func (l *MaintenanceLease) SetExclusive(ctx context.Context, exclusive bool) error {
	started := time.Now()
	err := l.backend.setMode(ctx, exclusive)
	if exclusive {
		log.Printf("database maintenance: pid=%d lock_wait_ms=%d acquired=%t", os.Getpid(), time.Since(started).Milliseconds(), err == nil)
	}
	return err
}

func (l *MaintenanceLease) Close() error { return l.backend.close() }

// AcquireRestoreMaintenance upgrades the panel's lease after local work has drained.
func AcquireRestoreMaintenance(ctx context.Context) (func() error, error) {
	if lease := runtimeMaintenanceLease.Load(); lease != nil {
		if err := lease.SetExclusive(ctx, true); err != nil {
			return nil, err
		}
		return func() error {
			timeout, cancel := context.WithTimeout(context.Background(), MaintenanceWait)
			defer cancel()
			return lease.SetExclusive(timeout, false)
		}, nil
	}
	lease, err := AcquireConfiguredMaintenance(ctx, true)
	if err != nil {
		return nil, err
	}
	return lease.Close, nil
}

// CheckRuntimeConnection lets the panel fail closed if its advisory-lock connection is lost.
func (l *MaintenanceLease) CheckRuntimeConnection(ctx context.Context) error {
	pg, ok := l.backend.(*postgresMaintenance)
	if !ok {
		return nil
	}
	pg.mu.Lock()
	defer pg.mu.Unlock()
	return pg.conn.Ping(ctx)
}

// LockPostgresWriter keeps a conflicting transaction protected even if the
// runtime's dedicated connection drops while the transaction is in flight.
func LockPostgresWriter(tx *gorm.DB) error {
	if tx.Error != nil {
		return tx.Error
	}
	if tx.Name() != DialectPostgres {
		return nil
	}
	var locked bool
	if err := tx.Raw("SELECT pg_try_advisory_xact_lock_shared(?)", postgresMaintenanceKey).Scan(&locked).Error; err != nil {
		return err
	}
	if !locked {
		return ErrMaintenanceBusy
	}
	return nil
}

func waitMaintenance(ctx context.Context, try func() (bool, error)) error {
	busy := false
	for {
		if err := ctx.Err(); err != nil {
			if busy {
				return errors.Join(ErrMaintenanceBusy, err)
			}
			return err
		}
		ok, err := try()
		if err != nil {
			if busy && ctx.Err() != nil {
				return errors.Join(ErrMaintenanceBusy, ctx.Err())
			}
			return err
		}
		if ok {
			return nil
		}
		if ctx.Value(noMaintenanceRetry{}) != nil {
			return ErrMaintenanceBusy
		}
		busy = true
		select {
		case <-ctx.Done():
			return errors.Join(ErrMaintenanceBusy, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

type postgresMaintenance struct {
	mu        sync.Mutex
	conn      *pgx.Conn
	held      bool
	exclusive bool
}

func (p *postgresMaintenance) setMode(ctx context.Context, exclusive bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held && p.exclusive == exclusive {
		return nil
	}
	lock, unlockOld := "SELECT pg_try_advisory_lock_shared($1)", "SELECT pg_advisory_unlock($1)"
	if exclusive {
		lock, unlockOld = "SELECT pg_try_advisory_lock($1)", "SELECT pg_advisory_unlock_shared($1)"
	}
	if err := waitMaintenance(ctx, func() (bool, error) {
		var ok bool
		err := p.conn.QueryRow(ctx, lock, postgresMaintenanceKey).Scan(&ok)
		return ok, err
	}); err != nil {
		return err
	}
	if p.held {
		var released bool
		if err := p.conn.QueryRow(ctx, unlockOld, postgresMaintenanceKey).Scan(&released); err != nil || !released {
			closeCtx, cancel := context.WithTimeout(context.Background(), MaintenanceWait)
			defer cancel()
			return errors.Join(errors.New("could not release previous PostgreSQL maintenance mode"), err, p.conn.Close(closeCtx))
		}
	}
	p.held, p.exclusive = true, exclusive
	return nil
}

func (p *postgresMaintenance) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), MaintenanceWait)
	defer cancel()
	return p.conn.Close(ctx)
}

type sqliteMaintenance struct {
	mu            sync.Mutex
	owner, intent *os.File
	held          bool
	exclusive     bool
}

func (s *sqliteMaintenance) setMode(ctx context.Context, exclusive bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held && s.exclusive == exclusive {
		return nil
	}
	if err := waitMaintenance(ctx, func() (bool, error) { return s.tryMode(exclusive) }); err != nil {
		return err
	}
	s.held, s.exclusive = true, exclusive
	return nil
}

func (s *sqliteMaintenance) tryMode(exclusive bool) (locked bool, err error) {
	intent, err := tryMaintenanceFileLock(s.intent, true)
	if !intent || err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, unlockMaintenanceFile(s.intent)) }()
	if s.held {
		if err := unlockMaintenanceFile(s.owner); err != nil {
			return false, err
		}
	}
	locked, err = tryMaintenanceFileLock(s.owner, exclusive)
	if !locked && s.held {
		// Restore the old mode before letting another process try to acquire.
		ok, relock := tryMaintenanceFileLock(s.owner, s.exclusive)
		if !ok || relock != nil {
			return false, errors.Join(err, errors.New("lost previous SQLite maintenance mode"), relock)
		}
	}
	return locked, err
}

func (s *sqliteMaintenance) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.Join(s.owner.Close(), s.intent.Close())
}
