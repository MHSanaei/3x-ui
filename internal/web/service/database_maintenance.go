package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

var ErrDatabaseRestoring = errors.New("database restore in progress")

var databaseWork struct {
	sync.Mutex
	active  int
	writers int
	drained chan struct{}
}

// BeginDatabaseWork admits work that must finish before a restore replaces the pool.
func BeginDatabaseWork() (func(), bool) {
	return beginDatabaseWork(false)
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
	active, writers := databaseWork.active, databaseWork.writers
	if active == 0 {
		close(drained)
	}
	databaseWork.Unlock()

	started := time.Now()
	select {
	case <-drained:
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
	lease, release, err := database.AcquireRestoreMaintenance(lock)
	if err != nil {
		resumeDatabaseWork()
		return nil, nil, err
	}
	if err := discardCheckpointBeforeRestore(); err != nil {
		if releaseErr := release(); releaseErr != nil {
			return nil, nil, errors.Join(err, releaseErr)
		}
		resumeDatabaseWork()
		return nil, nil, fmt.Errorf("invalidate Xray checkpoint before restore: %w", err)
	}
	started := time.Now()
	return lease, sync.OnceValue(func() error {
		err := release()
		logger.Infof("database restore maintenance: duration_ms=%d released=%t", time.Since(started).Milliseconds(), err == nil)
		if err == nil {
			resumeDatabaseWork()
		}
		return err
	}), nil
}
