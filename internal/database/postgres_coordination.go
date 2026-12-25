package database

import (
	"context"
	"database/sql"
	"errors"
	"sync"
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

// PostgresCoordinationOwner identifies the live PostgreSQL backend holding exclusive coordination.
type PostgresCoordinationOwner struct {
	PID          int32
	BackendStart int64
}

// ExclusiveOwner returns the live backend identity for an exclusively held coordination lease.
func (c *PostgresCoordination) ExclusiveOwner(ctx context.Context) (PostgresCoordinationOwner, error) {
	if c == nil || c.lease == nil || c.lock == nil {
		return PostgresCoordinationOwner{}, ErrMaintenanceUnavailable
	}
	c.lock.mu.Lock()
	held := c.lock.held && c.lock.exclusive
	c.lock.mu.Unlock()
	if !held {
		return PostgresCoordinationOwner{}, ErrMaintenanceUnavailable
	}
	if err := c.Check(ctx); err != nil {
		return PostgresCoordinationOwner{}, err
	}
	fence, err := c.lease.postgresFence(false)
	if err != nil {
		return PostgresCoordinationOwner{}, err
	}
	return PostgresCoordinationOwner{PID: fence.pid, BackendStart: fence.start}, nil
}

type sqlRowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// VerifyExclusivePostgresCoordination proves owner holds both advisory locks on q's database.
func VerifyExclusivePostgresCoordination(ctx context.Context, q sqlRowQuerier, owner PostgresCoordinationOwner) error {
	if owner.PID <= 0 || owner.BackendStart <= 0 {
		return ErrMaintenanceUnavailable
	}
	var held bool
	err := q.QueryRowContext(ctx, `SELECT
		EXISTS (
			SELECT 1 FROM pg_catalog.pg_locks AS l JOIN pg_catalog.pg_stat_activity AS s USING (pid)
			WHERE l.locktype = 'advisory' AND l.mode = 'ShareLock' AND l.granted
			  AND l.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database())
			  AND l.classid = $1 AND l.objid = $2 AND l.objsubid = 1
			  AND l.pid = $3 AND (extract(epoch FROM s.backend_start) * 1000000)::bigint = $4
		) AND EXISTS (
			SELECT 1 FROM pg_catalog.pg_locks AS l JOIN pg_catalog.pg_stat_activity AS s USING (pid)
			WHERE l.locktype = 'advisory' AND l.mode = 'ExclusiveLock' AND l.granted
			  AND l.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database())
			  AND l.classid = $5 AND l.objid = $6 AND l.objsubid = 1
			  AND l.pid = $3 AND (extract(epoch FROM s.backend_start) * 1000000)::bigint = $4
		)`,
		uint64(postgresMaintenanceKey)>>32, uint32(postgresMaintenanceKey&0xffffffff),
		owner.PID, owner.BackendStart,
		uint64(postgresBackupMaintenanceKey)>>32, uint32(postgresBackupMaintenanceKey&0xffffffff),
	).Scan(&held)
	if err != nil || !held {
		return errors.Join(ErrMaintenanceUnavailable, err)
	}
	return nil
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
