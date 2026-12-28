package web

import (
	"context"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

const (
	cronClockCheckInterval     = 5 * time.Second
	cronClockBackwardThreshold = 2 * time.Second
)

type clockSample struct {
	mono time.Time
	wall time.Time
}

func sampleSystemClock() clockSample {
	now := time.Now()
	return clockSample{mono: now, wall: now.Round(0)}
}

// backwardClockShift returns how far wall time fell behind monotonic time.
// Positive values above threshold indicate a backward NTP or RTC clock step.
func backwardClockShift(prev, curr clockSample) time.Duration {
	return curr.mono.Sub(prev.mono) - curr.wall.Sub(prev.wall)
}

// cronClockGuard restarts robfig/cron after a backward wall-clock jump because
// cron.Cron strips monotonic readings via Time.In and sleeps for the step size.
type cronClockGuard struct {
	cron      *cron.Cron
	interval  time.Duration
	threshold time.Duration
	sample    func() clockSample
	onResync  func(shift time.Duration)

	mu      sync.Mutex
	stopped bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func startCronClockGuard(parent context.Context, c *cron.Cron) *cronClockGuard {
	return newCronClockGuard(
		parent,
		c,
		cronClockCheckInterval,
		cronClockBackwardThreshold,
		sampleSystemClock,
		func(shift time.Duration) {
			logger.Warningf("wall clock stepped backward by %s; rescheduled cron jobs", shift.Round(time.Millisecond))
		},
	)
}

func newCronClockGuard(
	parent context.Context,
	c *cron.Cron,
	interval time.Duration,
	threshold time.Duration,
	sample func() clockSample,
	onResync func(time.Duration),
) *cronClockGuard {
	ctx, cancel := context.WithCancel(parent)
	g := &cronClockGuard{
		cron:      c,
		interval:  interval,
		threshold: threshold,
		sample:    sample,
		onResync:  onResync,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	prev := sample()
	go g.run(ctx, prev)
	return g
}

func (g *cronClockGuard) run(ctx context.Context, prev clockSample) {
	defer close(g.done)
	ticker := time.NewTicker(g.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			curr := g.sample()
			shift := max(backwardClockShift(prev, curr), g.overdue(curr.wall))
			prev = curr
			if shift <= g.threshold {
				continue
			}
			nextPrev, ok := g.resync(ctx, shift)
			if !ok {
				return
			}
			prev = nextPrev
		}
	}
}

// overdue is how far the earliest entry is past due. cron sleeps on a duration timer, so a
// backward excursion corrected before the next tick still leaves it asleep with jobs overdue.
func (g *cronClockGuard) overdue(now time.Time) time.Duration {
	var worst time.Duration
	for _, e := range g.cron.Entries() {
		if !e.Next.IsZero() {
			worst = max(worst, now.Sub(e.Next))
		}
	}
	return worst
}

func (g *cronClockGuard) resync(ctx context.Context, shift time.Duration) (clockSample, bool) {
	g.mu.Lock()
	if g.stopped || ctx.Err() != nil {
		g.mu.Unlock()
		return clockSample{}, false
	}
	stopCtx := g.cron.Stop()
	g.mu.Unlock()

	select {
	case <-stopCtx.Done():
	case <-ctx.Done():
		return clockSample{}, false
	}

	g.mu.Lock()
	if g.stopped || ctx.Err() != nil {
		g.mu.Unlock()
		return clockSample{}, false
	}
	beforeStart := g.sample()
	g.cron.Start()
	g.mu.Unlock()

	if g.onResync != nil {
		g.onResync(shift)
	}
	return beforeStart, true
}

func (g *cronClockGuard) stop() {
	g.mu.Lock()
	g.stopped = true
	cancel := g.cancel
	g.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if g.done != nil {
		<-g.done
	}
	<-g.cron.Stop().Done()
}
