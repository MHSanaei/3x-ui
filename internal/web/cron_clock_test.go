package web

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

type steppedSchedule struct {
	calls atomic.Int32
	first time.Duration
	after time.Duration
}

func (s *steppedSchedule) Next(t time.Time) time.Time {
	if s.calls.Add(1) == 1 {
		return t.Add(s.first)
	}
	return t.Add(s.after)
}

func TestBackwardClockShift(t *testing.T) {
	base := time.Date(2026, 12, 4, 11, 36, 49, 0, time.UTC)
	cases := []struct {
		name      string
		monoDelta time.Duration
		wallDelta time.Duration
		wantShift time.Duration
		wantTrip  bool
	}{
		{
			name:      "steady clock",
			monoDelta: 5 * time.Second,
			wallDelta: 5 * time.Second,
			wantShift: 0,
			wantTrip:  false,
		},
		{
			name:      "cpu stall keeps mono and wall aligned",
			monoDelta: 15 * time.Second,
			wallDelta: 15 * time.Second,
			wantShift: 0,
			wantTrip:  false,
		},
		{
			name:      "ntp slew stays below threshold",
			monoDelta: 5 * time.Second,
			wallDelta: 5*time.Second - 3*time.Millisecond,
			wantShift: 3 * time.Millisecond,
			wantTrip:  false,
		},
		{
			name:      "forward wall jump does not trigger",
			monoDelta: 5 * time.Second,
			wallDelta: 2*time.Hour + 5*time.Second,
			wantShift: -2 * time.Hour,
			wantTrip:  false,
		},
		{
			name:      "small backward step above threshold trips",
			monoDelta: 5 * time.Second,
			wallDelta: 2 * time.Second,
			wantShift: 3 * time.Second,
			wantTrip:  true,
		},
		{
			name:      "rtc to utc backward step trips",
			monoDelta: 5 * time.Second,
			wallDelta: -3*time.Hour - 29*time.Minute - 55*time.Second,
			wantShift: 3*time.Hour + 30*time.Minute,
			wantTrip:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := clockSample{mono: base, wall: base}
			curr := clockSample{mono: base.Add(tc.monoDelta), wall: base.Add(tc.wallDelta)}
			got := backwardClockShift(prev, curr)
			if got != tc.wantShift {
				t.Fatalf("backwardClockShift() = %v, want %v", got, tc.wantShift)
			}
			if tripped := got > cronClockBackwardThreshold; tripped != tc.wantTrip {
				t.Fatalf("tripped = %v, want %v (shift=%v)", tripped, tc.wantTrip, got)
			}
		})
	}
}

// Reproduces robfig/cron sleeping for hours after a backward wall-clock jump
// and verifies cronClockGuard reschedules entries so stalled jobs run again.
func TestCronClockGuardReschedulesStalledJob(t *testing.T) {
	c := cron.New(cron.WithLocation(time.UTC), cron.WithSeconds())
	fired := make(chan struct{}, 1)
	c.Schedule(&steppedSchedule{first: 2 * time.Hour, after: 15 * time.Millisecond}, cron.FuncJob(func() {
		select {
		case fired <- struct{}{}:
		default:
		}
	}))
	c.Start()

	var wallOffset atomic.Int64
	sample := func() clockSample {
		now := time.Now()
		return clockSample{
			mono: now,
			wall: now.Round(0).Add(time.Duration(wallOffset.Load())),
		}
	}

	resynced := make(chan time.Duration, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	guard := newCronClockGuard(ctx, c, 10*time.Millisecond, 2*time.Second, sample, func(shift time.Duration) {
		resynced <- shift
	})
	defer guard.stop()

	select {
	case shift := <-resynced:
		t.Fatalf("unexpected resync without clock jump: %v", shift)
	case <-fired:
		t.Fatal("stalled job fired before backward clock step")
	case <-time.After(40 * time.Millisecond):
	}

	wallOffset.Store(int64(-3*time.Hour - 30*time.Minute))

	select {
	case shift := <-resynced:
		if shift < 3*time.Hour+29*time.Minute {
			t.Fatalf("resync shift = %v, want >= 3h29m", shift)
		}
	case <-time.After(time.Second):
		t.Fatal("cronClockGuard did not detect backward wall-clock jump")
	}

	select {
	case <-fired:
	case <-time.After(time.Second):
		t.Fatal("stalled cron job did not run after clock-step resync")
	}
}

// A backward excursion undone within one guard tick shows no net shift, yet robfig/cron
// is left asleep on a duration timer with its entries overdue (seen on lima VMs).
func TestCronClockGuardReschedulesOverdueJobWithoutNetShift(t *testing.T) {
	c := cron.New(cron.WithLocation(time.UTC), cron.WithSeconds())
	fired := make(chan struct{}, 1)
	c.Schedule(&steppedSchedule{first: 2 * time.Hour, after: 15 * time.Millisecond}, cron.FuncJob(func() {
		select {
		case fired <- struct{}{}:
		default:
		}
	}))
	c.Start()

	// The guard's wall reads past the entry's Next until a restart realigns cron with it.
	var wallOffset atomic.Int64
	wallOffset.Store(int64(3 * time.Hour))
	sample := func() clockSample {
		now := time.Now()
		return clockSample{mono: now, wall: now.Round(0).Add(time.Duration(wallOffset.Load()))}
	}
	resynced := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := newCronClockGuard(ctx, c, 10*time.Millisecond, 2*time.Second, sample, func(time.Duration) {
		wallOffset.Store(0)
		select {
		case resynced <- struct{}{}:
		default:
		}
	})
	defer guard.stop()

	select {
	case <-resynced:
	case <-time.After(time.Second):
		t.Fatal("cronClockGuard did not reschedule an overdue entry")
	}
	select {
	case <-fired:
	case <-time.After(time.Second):
		t.Fatal("overdue cron job did not run after resync")
	}
}

// Verifies shutdown while a clock-step resync waits on an in-flight job
// cannot resurrect the stopped scheduler or panic on WaitGroup reuse.
func TestCronClockGuardStopDuringResyncDoesNotResurrectCron(t *testing.T) {
	c := cron.New(
		cron.WithLocation(time.UTC),
		cron.WithSeconds(),
		cron.WithChain(cron.SkipIfStillRunning(cron.DiscardLogger)),
	)
	jobStarted := make(chan struct{})
	releaseJob := make(chan struct{})
	var startedOnce sync.Once
	var afterStop atomic.Bool
	var postStopRuns atomic.Int32

	c.Schedule(&steppedSchedule{first: 5 * time.Millisecond, after: 10 * time.Millisecond}, cron.FuncJob(func() {
		if afterStop.Load() {
			postStopRuns.Add(1)
			return
		}
		startedOnce.Do(func() { close(jobStarted) })
		<-releaseJob
	}))
	c.Start()

	select {
	case <-jobStarted:
	case <-time.After(time.Second):
		t.Fatal("in-flight job never started")
	}

	var wallOffset atomic.Int64
	stepSampled := make(chan struct{})
	var sampledOnce sync.Once
	sample := func() clockSample {
		now := time.Now()
		off := time.Duration(wallOffset.Load())
		if off < 0 {
			sampledOnce.Do(func() { close(stepSampled) })
		}
		return clockSample{
			mono: now,
			wall: now.Round(0).Add(off),
		}
	}

	var resyncCount atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	guard := newCronClockGuard(ctx, c, 5*time.Millisecond, 2*time.Second, sample, func(time.Duration) {
		resyncCount.Add(1)
	})

	wallOffset.Store(int64(-time.Hour))
	select {
	case <-stepSampled:
	case <-time.After(time.Second):
		t.Fatal("guard did not observe backward clock step")
	}
	time.Sleep(15 * time.Millisecond)

	stopDone := make(chan struct{})
	go func() {
		guard.stop()
		close(stopDone)
	}()

	time.Sleep(15 * time.Millisecond)
	close(releaseJob)

	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("guard.stop() hung while resync was waiting on in-flight job")
	}

	afterStop.Store(true)
	time.Sleep(50 * time.Millisecond)
	if got := resyncCount.Load(); got != 0 {
		t.Fatalf("resync completed after stop: count=%d", got)
	}
	if got := postStopRuns.Load(); got != 0 {
		t.Fatalf("cron ran %d times after guard.stop()", got)
	}
}
