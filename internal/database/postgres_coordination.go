package database

import (
	"context"
	"errors"
	"sync"

	"github.com/jackc/pgx/v5"
)

// Distinct from the runtime lease key and its work-fence key.
const postgresBackupMaintenanceKey int64 = 0x3378756964626d76

var ErrBackupCompactionBusy = errors.New("PostgreSQL backup/compaction lock is busy")

// PostgresBackupCompactionLock holds the backup-versus-compaction advisory lock
// on the maintenance lease's dedicated connection.
type PostgresBackupCompactionLock struct {
	lease     *MaintenanceLease
	exclusive bool
	unlockSQL string
	mu        sync.Mutex
	held      bool
}

// AcquireBackupCompactionLock acquires the second lock after the maintenance lease.
// Waiters are bounded by ctx and release the partial acquisition by closing the lease.
func (l *MaintenanceLease) AcquireBackupCompactionLock(ctx context.Context, exclusive bool) (*PostgresBackupCompactionLock, error) {
	if l == nil {
		return nil, ErrMaintenanceUnavailable
	}
	pg, ok := l.backend.(*postgresMaintenance)
	if !ok {
		return nil, ErrMaintenanceUnavailable
	}
	lockSQL := "SELECT pg_try_advisory_lock_shared($1)"
	unlockSQL := "SELECT pg_advisory_unlock_shared($1)"
	if exclusive {
		lockSQL = "SELECT pg_try_advisory_lock($1)"
		unlockSQL = "SELECT pg_advisory_unlock($1)"
	}
	err := waitMaintenance(ctx, func() (bool, error) {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		if pg.conn == nil || pg.closed || !pg.held {
			return false, ErrMaintenanceUnavailable
		}
		var locked bool
		if err := pg.conn.QueryRow(ctx, lockSQL, postgresBackupMaintenanceKey).Scan(&locked); err != nil {
			return false, errors.Join(ErrMaintenanceUnavailable, err, pg.dropConnection())
		}
		return locked, nil
	})
	if err != nil {
		if errors.Is(err, ErrMaintenanceBusy) {
			return nil, errors.Join(ErrBackupCompactionBusy, err)
		}
		return nil, err
	}
	lock := &PostgresBackupCompactionLock{lease: l, exclusive: exclusive, unlockSQL: unlockSQL, held: true}
	return lock, nil
}

func (l *PostgresBackupCompactionLock) Release(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return nil
	}
	pg, ok := l.lease.backend.(*postgresMaintenance)
	if !ok {
		l.held = false
		return ErrMaintenanceUnavailable
	}
	pg.mu.Lock()
	defer pg.mu.Unlock()
	if pg.conn == nil || pg.closed {
		l.held = false
		return ErrMaintenanceUnavailable
	}
	var released bool
	err := pg.conn.QueryRow(ctx, l.unlockSQL, postgresBackupMaintenanceKey).Scan(&released)
	if err != nil || !released {
		err = errors.Join(ErrMaintenanceUnavailable, errors.New("could not release PostgreSQL backup/compaction lock"), err)
		_ = pg.dropConnection()
	}
	l.held = false
	return err
}

// PostgresCoordination combines the shared maintenance lease with the
// backup/compaction lock, acquiring them in the required global order.
type PostgresCoordination struct {
	lease *MaintenanceLease
	lock  *PostgresBackupCompactionLock
}

func AcquirePostgresCoordination(ctx context.Context, dsn string, exclusive bool) (*PostgresCoordination, error) {
	lease, err := AcquirePostgresMaintenance(ctx, dsn, false)
	if err != nil {
		return nil, err
	}
	lock, err := lease.AcquireBackupCompactionLock(ctx, exclusive)
	if err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	return &PostgresCoordination{lease: lease, lock: lock}, nil
}

func (c *PostgresCoordination) Check(ctx context.Context) error {
	if c == nil || c.lease == nil {
		return ErrMaintenanceUnavailable
	}
	return c.lease.CheckRuntimeConnection(ctx)
}

func (c *PostgresCoordination) Close() error {
	if c == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), MaintenanceWait)
	defer cancel()
	var releaseErr error
	if c.lock != nil {
		releaseErr = c.lock.Release(ctx)
	}
	var closeErr error
	if c.lease != nil {
		closeErr = c.lease.Close()
	}
	return errors.Join(releaseErr, closeErr)
}

// CheckPostgresCoordinationContention reports whether an independent session
// holds the backup/compaction key. It uses a dedicated connection and releases it.
func CheckPostgresCoordinationContention(ctx context.Context, cfg *pgx.ConnConfig, exclusive bool) (bool, error) {
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer conn.Close(context.Background())
	query := "SELECT pg_try_advisory_lock_shared($1)"
	unlock := "SELECT pg_advisory_unlock_shared($1)"
	if exclusive {
		query = "SELECT pg_try_advisory_lock($1)"
		unlock = "SELECT pg_advisory_unlock($1)"
	}
	var locked bool
	if err := conn.QueryRow(ctx, query, postgresBackupMaintenanceKey).Scan(&locked); err != nil {
		return false, err
	}
	if locked {
		var released bool
		if err := conn.QueryRow(ctx, unlock, postgresBackupMaintenanceKey).Scan(&released); err != nil || !released {
			return false, errors.Join(errors.New("could not release coordination probe"), err)
		}
	}
	return !locked, nil
}
