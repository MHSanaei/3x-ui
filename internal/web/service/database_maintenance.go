package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
)

var ErrDatabaseRestoring = errors.New("database restore in progress")

var databaseWork struct {
	sync.Mutex
	active      int
	writers     int
	drained     chan struct{}
	drainCtx    context.Context
	drainCancel context.CancelFunc
	serverCtx   context.Context
}

// SetServerContext links admitted service operations to panel shutdown.
func SetServerContext(ctx context.Context) {
	databaseWork.Lock()
	databaseWork.serverCtx = ctx
	databaseWork.Unlock()
}

// ClearServerContext detaches ctx after HTTP shutdown drains so subsequent runs start fresh.
func ClearServerContext(ctx context.Context) {
	databaseWork.Lock()
	if databaseWork.serverCtx == ctx {
		databaseWork.serverCtx = nil
	}
	databaseWork.Unlock()
}

// databaseWorkContext returns a bounded context that cancels on panel shutdown or restore drain.
func databaseWorkContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	databaseWork.Lock()
	if databaseWork.drainCtx == nil {
		databaseWork.drainCtx, databaseWork.drainCancel = context.WithCancel(context.Background())
	}
	drainCtx := databaseWork.drainCtx
	serverCtx := databaseWork.serverCtx
	draining := databaseWork.drained != nil
	databaseWork.Unlock()
	if draining || !database.RuntimeMaintenanceAvailable() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	}
	ctx, cancel := context.WithTimeout(drainCtx, timeout)
	if serverCtx == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(serverCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// BeginDatabaseWork admits work that must finish before a restore replaces the pool.
func BeginDatabaseWork() (func(), bool) {
	return beginDatabaseWork(false)
}

func databaseRestoring() bool {
	databaseWork.Lock()
	restoring := databaseWork.drained != nil || !database.RuntimeMaintenanceAvailable()
	databaseWork.Unlock()
	return restoring
}

func serverContextErr() error {
	databaseWork.Lock()
	ctx := databaseWork.serverCtx
	databaseWork.Unlock()
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func beginDatabaseWork(writer bool) (func(), bool) {
	databaseWork.Lock()
	defer databaseWork.Unlock()
	if databaseWork.drained != nil || !database.RuntimeMaintenanceAvailable() {
		return nil, false
	}
	databaseWork.active++
	if writer {
		databaseWork.writers++
	}
	return func() {
		databaseWork.Lock()
		defer databaseWork.Unlock()
		databaseWork.active--
		if writer {
			databaseWork.writers--
		}
		if databaseWork.active == 0 && databaseWork.drained != nil {
			close(databaseWork.drained)
		}
	}, true
}

func resumeDatabaseWork() {
	databaseWork.Lock()
	databaseWork.drained = nil
	databaseWork.drainCtx = nil
	databaseWork.drainCancel = nil
	databaseWork.Unlock()
}

func pauseDatabaseWork(ctx context.Context) error {
	databaseWork.Lock()
	if databaseWork.drained != nil || !database.RuntimeMaintenanceAvailable() {
		databaseWork.Unlock()
		return ErrDatabaseRestoring
	}
	drained := make(chan struct{})
	databaseWork.drained = drained
	cancelDrain := databaseWork.drainCancel
	active, writers := databaseWork.active, databaseWork.writers
	if active == 0 {
		close(drained)
	}
	databaseWork.Unlock()
	if cancelDrain != nil {
		cancelDrain()
	}
	xrayState.cancelStartup()

	started := time.Now()
	select {
	case <-drained:
		if err := PauseTsubasaRuntime(ctx); err != nil {
			resumeDatabaseWork()
			return fmt.Errorf("stop Tsubasa for database restore: %w", err)
		}
		if err := PauseTsubasaMeshRuntime(ctx); err != nil {
			resumeDatabaseWork()
			return fmt.Errorf("stop isolated mesh for database restore: %w", err)
		}
		logger.Infof("database restore drained: pid=%d active_operations=%d admitted_writers=%d wait_ms=%d", os.Getpid(), active, writers, time.Since(started).Milliseconds())
		return nil
	case <-ctx.Done():
		resumeDatabaseWork()
		return fmt.Errorf("drain database activity: %w", ctx.Err())
	}
}

func beginDatabaseRestore() (*database.MaintenanceLease, func() error, error) {
	// An in-progress node poll already has its own network deadlines.
	drain, cancelDrain := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancelDrain()
	if err := pauseDatabaseWork(drain); err != nil {
		return nil, nil, err
	}
	lock, cancelLock := context.WithTimeout(context.Background(), database.MaintenanceWait)
	defer cancelLock()
	var hostLock *os.File
	if database.IsPostgres() {
		var err error
		hostLock, err = pgmaintenance.AcquirePanelHostGuard(lock, config.GetDBDSN())
		if err != nil {
			resumeDatabaseWork()
			return nil, nil, errors.Join(ErrDatabaseRestoring, err)
		}
	}
	lease, releaseLease, err := database.AcquireRestoreMaintenance(lock)
	if err != nil {
		if hostLock != nil {
			_ = hostLock.Close()
		}
		resumeDatabaseWork()
		return nil, nil, err
	}
	started := time.Now()
	var once sync.Once
	var releaseErr error
	release := func() error {
		once.Do(func() {
			releaseErr = releaseLease()
			if hostLock != nil {
				_ = hostLock.Close()
			}
			logger.Infof("database restore maintenance: duration_ms=%d released=%t", time.Since(started).Milliseconds(), releaseErr == nil)
			if releaseErr == nil {
				resumeDatabaseWork()
			}
		})
		return releaseErr
	}
	return lease, release, nil
}
