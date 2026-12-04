package snapshotdiag

import (
	"context"
	"strings"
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
