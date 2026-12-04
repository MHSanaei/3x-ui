package snapshotdiag

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSnapshotTraceCorrelationAndRateLimit(t *testing.T) {
	ctx, trace := New(t.Context())
	if From(ctx) != trace || From(t.Context()) != nil {
		t.Fatal("trace did not follow the request context")
	}
	for _, invalid := range []string{trace.Traceparent() + "\n", strings.Repeat("x", 55), "00-" + strings.Repeat("0", 32) + "-" + strings.Repeat("1", 16) + "-01"} {
		if _, got := BeginServer(t.Context(), invalid); got != nil {
			t.Fatalf("accepted an invalid trace header")
		}
	}
	serverCtx, server := BeginServer(t.Context(), trace.Traceparent())
	if server == nil || server.ID != trace.ID || ServerFrom(serverCtx) != server {
		t.Fatal("server did not correlate the validated trace")
	}
	cancelled, cancel := context.WithCancel(serverCtx)
	cancel()
	if cancelled.Err() == nil || ServerFrom(cancelled) != server {
		t.Fatal("trace context changed cancellation behavior")
	}
	var timer serverLimiter
	for _, tc := range []struct {
		when time.Duration
		want bool
	}{{0, true}, {time.Second - time.Nanosecond, false}, {time.Second, true}} {
		if got := timer.allow(tc.when.Nanoseconds()); got != tc.want {
			t.Errorf("rate limit at %v = %v, want %v", tc.when, got, tc.want)
		}
	}
}

func TestSnapshotSamplingSeparatesSuccessAndFailure(t *testing.T) {
	now := time.Now()
	var sample Sampling
	if !sample.Select(now) || sample.Finish(true, false) || sample.Select(now) {
		t.Fatal("success should use one success slot")
	}
	for n := 1; n <= 9; n++ {
		wantWarning := n == 1 || n == 2 || n == 4 || n == 8
		if selected := sample.Select(now); selected != (n > 1 && wantWarning) {
			t.Fatalf("failure %d selected for remote trace = %t", n, selected)
		}
		if warning := sample.Finish(false, true); warning != wantWarning {
			t.Fatalf("failure %d warned = %t", n, warning)
		}
	}
	if sample.Finish(false, false) || sample.Finish(true, false) || sample.Select(now) || !sample.Finish(false, true) {
		t.Fatal("cancellation or recovery mishandled the next failure or consumed success sampling")
	}
	if !sample.Select(now.Add(time.Minute)) {
		t.Fatal("success sampling did not reopen")
	}
	if Duration(0).String() != "missing" || Measure(0).String() != "0" || Count(0, false) != "missing" || Count(0, true) != "0" {
		t.Fatal("a missing measurement was conflated with measured zero")
	}
}

func TestSnapshotServerLimiterBoundsConcurrentAdmission(t *testing.T) {
	var limiter serverLimiter
	var admitted atomic.Int32
	var workers sync.WaitGroup
	for range 32 {
		workers.Go(func() {
			if limiter.allow(0) {
				admitted.Add(1)
			}
		})
	}
	workers.Wait()
	if admitted.Load() != 1 || limiter.allow(time.Millisecond.Nanoseconds()) {
		t.Fatal("concurrent callers exceeded the per-server sampling budget")
	}
}
