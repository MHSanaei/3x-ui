package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/util/sys"
)

func stubCPUSpeedProbe(t *testing.T, timeout time.Duration, fn func() (float64, error)) {
	t.Helper()
	origProbe := cpuSpeedProbe
	origTimeout := cpuSpeedTimeout
	cpuSpeedTimeout = timeout
	cpuSpeedProbe = fn
	t.Cleanup(func() {
		cpuSpeedProbe = origProbe
		cpuSpeedTimeout = origTimeout
	})
}

func waitClosed(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitForCachedCPUSpeed(t *testing.T, svc *ServerService, want float64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got float64
	for time.Now().Before(deadline) {
		got = svc.cpuSpeedMHz()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("cached cpuSpeedMHz = %v, want %v", got, want)
}

func TestGetStatusCPUSpeedTimeoutNoDataRace(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "test.db"))
	proc := filepath.Join(root, "proc")
	if err := os.MkdirAll(filepath.Join(proc, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "self/mountinfo"), []byte("1 0 0:1 / / rw - ext4 /dev/root rw\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	var calls atomic.Int32

	// Register hook restoration first so LIFO cleanup releases and joins the probe before restoring globals.
	stubCPUSpeedProbe(t, 20*time.Millisecond, func() (float64, error) {
		calls.Add(1)
		close(started)
		<-release
		defer close(finished)
		return 3200.5, nil
	})
	t.Cleanup(func() {
		releaseProbe()
		if calls.Load() > 0 {
			waitClosed(t, finished, "cpu speed probe exit")
		}
	})

	svc := &ServerService{
		cachedIPv4:     "192.0.2.1",
		cachedIPv6:     "N/A",
		nextIPv4Lookup: time.Now().Add(time.Hour),
		nextIPv6Lookup: time.Now().Add(time.Hour),
		lxcMetrics:     sys.LXCReader{ProcRoot: proc, CgroupRoot: root},
	}

	status := svc.GetStatus(nil)
	waitClosed(t, started, "cpu speed probe start")
	if status.CpuSpeedMhz != 0 {
		t.Fatalf("timed-out status.CpuSpeedMhz before probe release = %v, want 0", status.CpuSpeedMhz)
	}

	readerErr := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 25 {
			raw, err := json.Marshal(status)
			if err != nil {
				readerErr <- fmt.Errorf("marshal status: %w", err)
				return
			}
			var decoded struct {
				CpuSpeedMhz float64 `json:"cpuSpeedMhz"`
			}
			if err := json.Unmarshal(raw, &decoded); err != nil {
				readerErr <- fmt.Errorf("unmarshal status: %w", err)
				return
			}
			if decoded.CpuSpeedMhz != 0 {
				readerErr <- fmt.Errorf("serialized status.cpuSpeedMhz = %v, want 0", decoded.CpuSpeedMhz)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 3 {
			_ = svc.GetStatus(status)
		}
	}()

	releaseProbe()
	waitClosed(t, finished, "cpu speed probe finish")
	wg.Wait()
	select {
	case err := <-readerErr:
		t.Fatal(err)
	default:
	}

	waitForCachedCPUSpeed(t, svc, 3200.5)
	if got := svc.GetStatus(status).CpuSpeedMhz; got != 3200.5 {
		t.Fatalf("subsequent GetStatus().CpuSpeedMhz = %v, want 3200.5", got)
	}
	// Re-check after the cache update is observed to confirm the late write never mutated status.
	if status.CpuSpeedMhz != 0 {
		t.Fatalf("original status.CpuSpeedMhz after late cache write = %v, want 0", status.CpuSpeedMhz)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}
}

func TestCPUSpeedMHzConcurrentColdCacheSingleProbe(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	var calls atomic.Int32

	stubCPUSpeedProbe(t, 20*time.Millisecond, func() (float64, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		defer close(finished)
		return 3200.5, nil
	})
	t.Cleanup(func() {
		releaseProbe()
		if calls.Load() > 0 {
			waitClosed(t, finished, "concurrent probe exit")
		}
	})

	svc := &ServerService{}
	const workers = 32
	gate := make(chan struct{})
	results := make([]float64, workers)
	done := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			<-gate
			results[idx] = svc.cpuSpeedMHz()
		}(i)
	}
	close(gate)
	go func() {
		wg.Wait()
		close(done)
	}()

	waitClosed(t, started, "cold-cache probe start")
	waitClosed(t, done, "all concurrent cold-cache callers")

	for i, got := range results {
		if got != 0 {
			t.Fatalf("worker %d cpuSpeedMHz = %v, want 0 while probe blocked", i, got)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls across %d concurrent callers = %d, want 1", workers, got)
	}

	releaseProbe()
	waitClosed(t, finished, "cold-cache probe finish")
	waitForCachedCPUSpeed(t, svc, 3200.5)
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls after cache fill = %d, want 1", got)
	}
}

func TestCPUSpeedMHzFastProbeCooldownAndRetry(t *testing.T) {
	t.Run("caches successful fast probe", func(t *testing.T) {
		var calls atomic.Int32
		stubCPUSpeedProbe(t, time.Second, func() (float64, error) {
			calls.Add(1)
			return 2800.0, nil
		})

		svc := &ServerService{}
		if got := svc.cpuSpeedMHz(); got != 2800.0 {
			t.Fatalf("first cpuSpeedMHz = %v, want 2800.0", got)
		}
		if got := svc.cpuSpeedMHz(); got != 2800.0 {
			t.Fatalf("second cpuSpeedMHz = %v, want 2800.0", got)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("probe calls = %d, want 1", got)
		}
	})

	t.Run("error result respects cooldown and retries after expiry", func(t *testing.T) {
		var calls atomic.Int32
		var succeed atomic.Bool
		stubCPUSpeedProbe(t, 30*time.Second, func() (float64, error) {
			calls.Add(1)
			if succeed.Load() {
				return 2900.0, nil
			}
			return 0, errors.New("probe failed")
		})

		svc := &ServerService{}
		gotCh := make(chan float64, 1)
		go func() { gotCh <- svc.cpuSpeedMHz() }()

		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case got := <-gotCh:
			if got != 0 {
				t.Fatalf("cpuSpeedMHz on error = %v, want 0", got)
			}
		case <-timer.C:
			t.Fatal("cpuSpeedMHz did not return promptly on immediate probe error")
		}

		if got := svc.cpuSpeedMHz(); got != 0 {
			t.Fatalf("cooldown cpuSpeedMHz = %v, want 0", got)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("probe calls during cooldown = %d, want 1", got)
		}

		succeed.Store(true)
		svc.mu.Lock()
		svc.lastCpuInfoAttempt = time.Now().Add(-6 * time.Minute)
		svc.mu.Unlock()

		if got := svc.cpuSpeedMHz(); got != 2900.0 {
			t.Fatalf("retry cpuSpeedMHz after cooldown = %v, want 2900.0", got)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("probe calls after retry = %d, want 2", got)
		}
	})

	t.Run("zero result respects cooldown and retries after expiry", func(t *testing.T) {
		var calls atomic.Int32
		var speed atomic.Int64
		stubCPUSpeedProbe(t, time.Second, func() (float64, error) {
			calls.Add(1)
			return float64(speed.Load()), nil
		})

		svc := &ServerService{}
		if got := svc.cpuSpeedMHz(); got != 0 {
			t.Fatalf("initial zero-speed cpuSpeedMHz = %v, want 0", got)
		}
		if got := svc.cpuSpeedMHz(); got != 0 {
			t.Fatalf("cooldown zero-speed cpuSpeedMHz = %v, want 0", got)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("probe calls during zero-result cooldown = %d, want 1", got)
		}

		speed.Store(3100)
		svc.mu.Lock()
		svc.lastCpuInfoAttempt = time.Now().Add(-6 * time.Minute)
		svc.mu.Unlock()

		if got := svc.cpuSpeedMHz(); got != 3100.0 {
			t.Fatalf("retry cpuSpeedMHz after zero-result cooldown = %v, want 3100.0", got)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("probe calls after zero-result retry = %d, want 2", got)
		}
	})
}
