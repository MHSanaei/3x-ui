package service

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

func TestPendingXrayRestartDoesNotHoldLifecycleLockWhileWaitingForWriter(t *testing.T) {
	db := initTrafficTestDB(t)
	stopped := isManuallyStopped.Swap(false)
	pending := pendingXrayRestart.Swap(nil)
	reconcile := isNeedXrayReconcile.Swap(false)
	depletion := pendingXraySessionDrop.Swap(false)
	t.Cleanup(func() {
		isManuallyStopped.Store(stopped)
		pendingXrayRestart.Store(pending)
		isNeedXrayReconcile.Store(reconcile)
		pendingXraySessionDrop.Store(depletion)
	})
	var configRead atomic.Bool
	const hook = "test:reject-restart-config-before-starting-core"
	if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]*model.Inbound); ok && tx.Statement.ConnPool == db.Statement.ConnPool {
			configRead.Store(true)
			_ = tx.AddError(errors.New("injected config read failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })

	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	parked, release, writerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var lifecycleAvailable bool
	go func() {
		defer close(writerDone)
		_ = submitTrafficWriteBackground(func() error {
			close(parked)
			<-release
			lifecycleAvailable = lock.TryLock()
			if lifecycleAvailable {
				lock.Unlock()
			}
			return nil
		})
	}()
	t.Cleanup(func() { unblock(); <-writerDone })
	select {
	case <-parked:
	case <-time.After(3 * time.Second):
		t.Fatal("traffic writer did not start")
	}

	svc := &XrayService{}
	svc.SetToNeedRestartFrom(XrayOriginConfigChange)
	restartDone := make(chan struct{})
	go func() { defer close(restartDone); svc.ApplyPendingRestart() }()
	t.Cleanup(func() { unblock(); <-restartDone })
	for deadline := time.Now().Add(3 * time.Second); trafficWriterQueueLen() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("pending restart never queued lifecycle maintenance")
		}
	}
	unblock()
	<-writerDone
	<-restartDone
	if !lifecycleAvailable {
		t.Fatal("restart held the Xray lifecycle lock while waiting for the traffic writer")
	}
	if !configRead.Load() || pendingXrayRestart.Load() == nil {
		t.Fatal("restart skipped config construction or failed to re-arm the request")
	}
}
