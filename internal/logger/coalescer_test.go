package logger

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestWarningCoalescer_FirstAndRepeated(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	c := NewWarningCoalescer(WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  16,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	})

	emit, suppressed := c.Allow("xray-core", "WARNING", "deprecated feature")
	if !emit || suppressed != 0 {
		t.Fatalf("first Allow = (%v, %d), want (true, 0)", emit, suppressed)
	}

	for i := range 5 {
		clock.Advance(time.Minute)
		emit, suppressed = c.Allow("xray-core", "WARNING", "deprecated feature")
		if emit || suppressed != 0 {
			t.Fatalf("repeat %d Allow = (%v, %d), want (false, 0)", i+1, emit, suppressed)
		}
	}
}

func TestWarningCoalescer_IndependentKeys(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	c := NewWarningCoalescer(WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  16,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	})

	cases := []struct {
		name   string
		source string
		level  string
		msg    string
	}{
		{"baseline", "xray-core", "WARNING", "msg-a"},
		{"different message", "xray-core", "WARNING", "msg-b"},
		{"different source", "panel", "WARNING", "msg-a"},
		{"different level", "xray-core", "INFO", "msg-a"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			emit, suppressed := c.Allow(tc.source, tc.level, tc.msg)
			if !emit || suppressed != 0 {
				t.Fatalf("Allow(%q, %q, %q) = (%v, %d), want (true, 0)", tc.source, tc.level, tc.msg, emit, suppressed)
			}
			emit, suppressed = c.Allow(tc.source, tc.level, tc.msg)
			if emit || suppressed != 0 {
				t.Fatalf("second Allow(%q, %q, %q) = (%v, %d), want (false, 0)", tc.source, tc.level, tc.msg, emit, suppressed)
			}
		})
	}
}

func TestWarningCoalescer_IntervalExpiryAndCount(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	c := NewWarningCoalescer(WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  16,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	})

	emit, suppressed := c.Allow("xray-core", "WARNING", "repeat-me")
	if !emit || suppressed != 0 {
		t.Fatalf("initial = (%v, %d), want (true, 0)", emit, suppressed)
	}

	for range 4 {
		clock.Advance(time.Minute)
		emit, suppressed = c.Allow("xray-core", "WARNING", "repeat-me")
		if emit || suppressed != 0 {
			t.Fatalf("within interval = (%v, %d), want (false, 0)", emit, suppressed)
		}
	}

	clock.Advance(6*time.Minute - time.Nanosecond)
	emit, suppressed = c.Allow("xray-core", "WARNING", "repeat-me")
	if emit || suppressed != 0 {
		t.Fatalf("at interval-1ns = (%v, %d), want (false, 0)", emit, suppressed)
	}

	clock.Advance(time.Nanosecond)
	emit, suppressed = c.Allow("xray-core", "WARNING", "repeat-me")
	if !emit || suppressed != 5 {
		t.Fatalf("at interval = (%v, %d), want (true, 5)", emit, suppressed)
	}

	clock.Advance(10 * time.Minute)
	emit, suppressed = c.Allow("xray-core", "WARNING", "repeat-me")
	if !emit || suppressed != 0 {
		t.Fatalf("next interval without repeats = (%v, %d), want (true, 0)", emit, suppressed)
	}
}

func TestWarningCoalescer_IdleTTLPruning(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	c := NewWarningCoalescer(WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  16,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	})

	if emit, _ := c.Allow("xray-core", "WARNING", "stale"); !emit {
		t.Fatal("initial stale message was not emitted")
	}
	if emit, _ := c.Allow("xray-core", "WARNING", "stale"); emit {
		t.Fatal("second stale message should be suppressed")
	}

	clock.Advance(time.Hour)
	emit, suppressed := c.Allow("xray-core", "WARNING", "fresh")
	if !emit || suppressed != 0 {
		t.Fatalf("fresh = (%v, %d), want (true, 0)", emit, suppressed)
	}
	if got := len(c.entries); got != 1 {
		t.Fatalf("entries len after pruning = %d, want 1", got)
	}

	emit, suppressed = c.Allow("xray-core", "WARNING", "stale")
	if !emit || suppressed != 0 {
		t.Fatalf("stale after TTL = (%v, %d), want (true, 0)", emit, suppressed)
	}
}

func TestWarningCoalescer_IdleTTLGetsClampedToInterval(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	c := NewWarningCoalescer(WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  16,
		IdleTTL:  time.Minute,
		Now:      clock.Now,
	})

	c.Allow("xray-core", "WARNING", "msg")
	c.Allow("xray-core", "WARNING", "msg")

	clock.Advance(5 * time.Minute)
	if emit, suppressed := c.Allow("xray-core", "WARNING", "msg"); emit || suppressed != 0 {
		t.Fatalf("at 5m with clamped IdleTTL = (%v, %d), want (false, 0)", emit, suppressed)
	}

	clock.Advance(5 * time.Minute)
	if emit, suppressed := c.Allow("xray-core", "WARNING", "msg"); !emit || suppressed != 2 {
		t.Fatalf("at 10m with clamped IdleTTL = (%v, %d), want (true, 2)", emit, suppressed)
	}
}

func TestWarningCoalescer_OverflowLRUEvictionReEmits(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	c := NewWarningCoalescer(WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  2,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	})

	c.Allow("s", "WARNING", "a")
	c.Allow("s", "WARNING", "b")
	// Touch "a" so "b" becomes the least recently seen entry.
	if emit, _ := c.Allow("s", "WARNING", "a"); emit {
		t.Fatal("touching a should remain suppressed")
	}

	if emit, suppressed := c.Allow("s", "WARNING", "c"); !emit || suppressed != 0 {
		t.Fatalf("c = (%v, %d), want (true, 0)", emit, suppressed)
	}
	if got := len(c.entries); got != 2 {
		t.Fatalf("entries len = %d, want 2", got)
	}

	// "a" stayed in the table so it is still suppressed.
	if emit, _ := c.Allow("s", "WARNING", "a"); emit {
		t.Fatal("a should still be retained and suppressed")
	}
	// "b" was evicted, so it must re-emit immediately instead of being lost.
	if emit, suppressed := c.Allow("s", "WARNING", "b"); !emit || suppressed != 0 {
		t.Fatalf("evicted b = (%v, %d), want (true, 0)", emit, suppressed)
	}
	if got := len(c.entries); got != 2 {
		t.Fatalf("entries len after re-inserting b = %d, want 2", got)
	}
}

func TestWarningCoalescer_ClockJumpBackwardEmitsSafely(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	c := NewWarningCoalescer(WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  4,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	})

	c.Allow("s", "WARNING", "msg")
	c.Allow("s", "WARNING", "msg")

	clock.Advance(-time.Minute)
	emit, suppressed := c.Allow("s", "WARNING", "msg")
	if !emit || suppressed != 1 {
		t.Fatalf("after backward clock jump = (%v, %d), want (true, 1)", emit, suppressed)
	}
}

func TestFormatCoalescedWarning(t *testing.T) {
	cases := []struct {
		name       string
		msg        string
		suppressed uint64
		want       string
	}{
		{"zero", "infra/conf: deprecated", 0, "infra/conf: deprecated"},
		{"one", "infra/conf: deprecated", 1, "infra/conf: deprecated (suppressed 1 repeat)"},
		{"two", "infra/conf: deprecated", 2, "infra/conf: deprecated (suppressed 2 repeats)"},
		{"many", "infra/conf: deprecated", 119, "infra/conf: deprecated (suppressed 119 repeats)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatCoalescedWarning(tc.msg, tc.suppressed); got != tc.want {
				t.Fatalf("FormatCoalescedWarning(%q, %d) = %q, want %q", tc.msg, tc.suppressed, got, tc.want)
			}
		})
	}
}

func TestWarningCoalescer_ConcurrentAccess(t *testing.T) {
	const maxKeys = 32
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	c := NewWarningCoalescer(WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  maxKeys,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	})

	const workers, iterations = 8, 200
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func() {
			defer wg.Done()
			for i := range iterations {
				key := fmt.Sprintf("msg-%d", (w+i)%64)
				c.Allow("xray-core", "WARNING", key)
				if i%50 == 0 {
					clock.Advance(3 * time.Minute)
				}
			}
		}()
	}
	wg.Wait()

	if got := len(c.entries); got > maxKeys {
		t.Fatalf("entries len = %d exceeds maxKeys %d", got, maxKeys)
	}
	if got := c.order.Len(); got != len(c.entries) {
		t.Fatalf("list len %d != map len %d", got, len(c.entries))
	}
}
