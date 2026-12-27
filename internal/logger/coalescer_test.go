package logger

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestNewWarningCoalescer(t *testing.T) {
	c := NewWarningCoalescer()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	emit, suppressed := c.Allow("deprecated feature", now)
	if !emit || suppressed != 0 {
		t.Fatalf("first Allow = (%v, %d), want (true, 0)", emit, suppressed)
	}
	emit, suppressed = c.Allow("deprecated feature", now.Add(time.Minute))
	if emit || suppressed != 0 {
		t.Fatalf("second Allow = (%v, %d), want (false, 0)", emit, suppressed)
	}
	emit, suppressed = c.Allow("deprecated feature", now.Add(10*time.Minute))
	if !emit || suppressed != 1 {
		t.Fatalf("after 10m Allow = (%v, %d), want (true, 1)", emit, suppressed)
	}
}

func TestWarningCoalescer_FirstAndRepeated(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	c := newWarningCoalescer(10*time.Minute, 16, time.Hour)

	emit, suppressed := c.Allow("deprecated feature", now)
	if !emit || suppressed != 0 {
		t.Fatalf("first Allow = (%v, %d), want (true, 0)", emit, suppressed)
	}

	for i := range 5 {
		now = now.Add(time.Minute)
		emit, suppressed = c.Allow("deprecated feature", now)
		if emit || suppressed != 0 {
			t.Fatalf("repeat %d Allow = (%v, %d), want (false, 0)", i+1, emit, suppressed)
		}
	}
}

func TestWarningCoalescer_IndependentMessages(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	c := newWarningCoalescer(10*time.Minute, 16, time.Hour)

	for _, msg := range []string{"msg-a", "msg-b"} {
		t.Run(msg, func(t *testing.T) {
			emit, suppressed := c.Allow(msg, now)
			if !emit || suppressed != 0 {
				t.Fatalf("first Allow(%q) = (%v, %d), want (true, 0)", msg, emit, suppressed)
			}
			emit, suppressed = c.Allow(msg, now)
			if emit || suppressed != 0 {
				t.Fatalf("second Allow(%q) = (%v, %d), want (false, 0)", msg, emit, suppressed)
			}
		})
	}
}

func TestWarningCoalescer_IntervalExpiryAndCount(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	c := newWarningCoalescer(10*time.Minute, 16, time.Hour)

	emit, suppressed := c.Allow("repeat-me", now)
	if !emit || suppressed != 0 {
		t.Fatalf("initial = (%v, %d), want (true, 0)", emit, suppressed)
	}

	for range 4 {
		now = now.Add(time.Minute)
		emit, suppressed = c.Allow("repeat-me", now)
		if emit || suppressed != 0 {
			t.Fatalf("within interval = (%v, %d), want (false, 0)", emit, suppressed)
		}
	}

	now = now.Add(6*time.Minute - time.Nanosecond)
	emit, suppressed = c.Allow("repeat-me", now)
	if emit || suppressed != 0 {
		t.Fatalf("at interval-1ns = (%v, %d), want (false, 0)", emit, suppressed)
	}

	now = now.Add(time.Nanosecond)
	emit, suppressed = c.Allow("repeat-me", now)
	if !emit || suppressed != 5 {
		t.Fatalf("at interval = (%v, %d), want (true, 5)", emit, suppressed)
	}

	now = now.Add(10 * time.Minute)
	emit, suppressed = c.Allow("repeat-me", now)
	if !emit || suppressed != 0 {
		t.Fatalf("next interval without repeats = (%v, %d), want (true, 0)", emit, suppressed)
	}
}

func TestWarningCoalescer_IdleTTLPruning(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	c := newWarningCoalescer(10*time.Minute, 16, time.Hour)

	if emit, _ := c.Allow("stale", now); !emit {
		t.Fatal("initial stale message was not emitted")
	}
	if emit, _ := c.Allow("stale", now); emit {
		t.Fatal("second stale message should be suppressed")
	}

	now = now.Add(time.Hour)
	emit, suppressed := c.Allow("fresh", now)
	if !emit || suppressed != 0 {
		t.Fatalf("fresh = (%v, %d), want (true, 0)", emit, suppressed)
	}
	if got := len(c.entries); got != 1 {
		t.Fatalf("entries len after pruning = %d, want 1", got)
	}

	emit, suppressed = c.Allow("stale", now)
	if !emit || suppressed != 0 {
		t.Fatalf("stale after TTL = (%v, %d), want (true, 0)", emit, suppressed)
	}
}

func TestWarningCoalescer_OverflowLRUEvictionReEmits(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	c := newWarningCoalescer(10*time.Minute, 2, time.Hour)

	c.Allow("a", now)
	c.Allow("b", now)
	// Touch "a" so "b" becomes the least recently seen entry.
	if emit, _ := c.Allow("a", now); emit {
		t.Fatal("touching a should remain suppressed")
	}

	if emit, suppressed := c.Allow("c", now); !emit || suppressed != 0 {
		t.Fatalf("c = (%v, %d), want (true, 0)", emit, suppressed)
	}
	if got := len(c.entries); got != 2 {
		t.Fatalf("entries len = %d, want 2", got)
	}

	// "a" stayed in the table so it is still suppressed.
	if emit, _ := c.Allow("a", now); emit {
		t.Fatal("a should still be retained and suppressed")
	}
	// "b" was evicted, so it must re-emit immediately instead of being lost.
	if emit, suppressed := c.Allow("b", now); !emit || suppressed != 0 {
		t.Fatalf("evicted b = (%v, %d), want (true, 0)", emit, suppressed)
	}
	if got := len(c.entries); got != 2 {
		t.Fatalf("entries len after re-inserting b = %d, want 2", got)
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
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	c := newWarningCoalescer(10*time.Minute, maxKeys, time.Hour)

	const workers, iterations = 8, 200
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func() {
			defer wg.Done()
			for i := range iterations {
				key := fmt.Sprintf("msg-%d", (w+i)%64)
				c.Allow(key, base.Add(time.Duration(i)*time.Minute))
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
