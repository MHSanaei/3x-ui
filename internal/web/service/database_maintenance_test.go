package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestRestoreDrainsAdmittedTrafficWrites(t *testing.T) {
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	started, unblock := make(chan struct{}), make(chan struct{})
	releaseWriter := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(releaseWriter)
	firstDone, queuedDone := make(chan error, 1), make(chan error, 1)
	go func() {
		firstDone <- submitTrafficWrite(func() error {
			close(started)
			<-unblock
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not start")
	}
	go func() { queuedDone <- submitTrafficWriteBackground(func() error { return nil }) }()
	waitForMaintenanceTest(t, func() bool { return trafficWriterQueueLen() == 1 })

	drain, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	drained := make(chan error, 1)
	go func() { drained <- pauseDatabaseWork(drain) }()
	t.Cleanup(resumeDatabaseWork)
	waitForMaintenanceTest(t, func() bool {
		end, ok := BeginDatabaseWork()
		if ok {
			end()
		}
		return !ok
	})
	if err := submitTrafficWrite(func() error { return nil }); !errors.Is(err, ErrDatabaseRestoring) {
		t.Fatalf("new write during restore: %v, want restore error", err)
	}
	select {
	case err := <-drained:
		t.Fatalf("restore drained before the writer completed: %v", err)
	default:
	}

	releaseWriter()
	for _, result := range []<-chan error{firstDone, queuedDone, drained} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-drain.Done():
			t.Fatal("writer or restore drain did not finish")
		}
	}
	resumeDatabaseWork()
	if err := submitTrafficWrite(func() error { return nil }); err != nil {
		t.Fatalf("write after restore: %v", err)
	}
}

func waitForMaintenanceTest(t *testing.T, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatal("timed out waiting for database work")
		}
	}
}
