package job

import (
	"testing"
	"time"
)

func TestXrayWatchdogBackoffSurvivesShortLivedChildren(t *testing.T) {
	j := NewCheckXrayRunningJob()
	ts := time.Unix(123, 0)
	now := func() time.Time { return ts }
	restarts := 0
	restart := func() error { restarts++; return nil }
	j.check(now, true, restart)
	if restarts != 0 {
		t.Fatal("restarted before a second failed health check")
	}
	j.check(now, true, restart)
	j.check(now, false, restart)
	j.check(now, true, restart)
	j.check(now, true, restart)
	if restarts != 1 || j.failedAttempts != 1 {
		t.Fatalf("short-lived child cleared backoff: calls=%d attempts=%d", restarts, j.failedAttempts)
	}
	ts = j.nextAttempt
	j.check(now, true, restart)
	if restarts != 2 || j.nextAttempt.Sub(ts) < 4*time.Second {
		t.Fatalf("second restart did not grow delay: calls=%d delay=%v", restarts, j.nextAttempt.Sub(ts))
	}
	for range 10 {
		ts = j.nextAttempt
		j.check(now, true, restart)
		j.check(now, true, restart)
	}
	if delay := j.nextAttempt.Sub(ts); delay != xrayWatchdogMaxDelay {
		t.Fatalf("sustained failures did not cap the delay: %v", delay)
	}
	j.check(now, false, restart)
	ts = ts.Add(xrayWatchdogHealthyFor)
	j.check(now, false, restart)
	if j.failedAttempts != 0 || !j.nextAttempt.IsZero() {
		t.Fatal("sustained health did not reset backoff")
	}
}
