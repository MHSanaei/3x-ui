package job

import (
	"errors"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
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

func TestXrayWatchdogDefersToSharedRetryAdmission(t *testing.T) {
	j := NewCheckXrayRunningJob()
	ts := time.Unix(500, 0)
	now := func() time.Time { return ts }

	// A shared-admission failure logs and resets checkTime without stacking nextAttempt.
	calls := 0
	sharedActive := true
	restartErr := errors.New("config build failed")
	j.checkWithAdmission(now, true, func() error { calls++; return restartErr }, func() bool { return sharedActive })
	j.checkWithAdmission(now, true, func() error { calls++; return restartErr }, func() bool { return sharedActive })
	if calls != 1 || j.failedAttempts != 0 || !j.nextAttempt.IsZero() || j.checkTime != 0 {
		t.Fatalf("shared-admission failure stacked watchdog backoff: calls=%d attempts=%d next=%v checkTime=%d",
			calls, j.failedAttempts, j.nextAttempt, j.checkTime)
	}

	// Deferred calls neither advance failedAttempts nor push nextAttempt.
	j.checkWithAdmission(now, true, func() error { calls++; return service.ErrXrayCandidateDeferred }, func() bool { return sharedActive })
	j.checkWithAdmission(now, true, func() error { calls++; return service.ErrXrayCandidateDeferred }, func() bool { return sharedActive })
	if calls != 2 || j.failedAttempts != 0 || !j.nextAttempt.IsZero() || j.checkTime != 0 {
		t.Fatalf("deferred restart altered watchdog backoff: calls=%d attempts=%d next=%v checkTime=%d",
			calls, j.failedAttempts, j.nextAttempt, j.checkTime)
	}

	// Remediation admits immediately on the next cycle without waiting for a stacked watchdog timer.
	sharedActive = false
	j.checkWithAdmission(now, true, func() error { calls++; return nil }, func() bool { return sharedActive })
	j.checkWithAdmission(now, true, func() error { calls++; return nil }, func() bool { return sharedActive })
	if calls != 3 || j.failedAttempts != 1 || j.nextAttempt.IsZero() {
		t.Fatalf("remediated start did not run immediately or arm short-lived child guard: calls=%d attempts=%d next=%v",
			calls, j.failedAttempts, j.nextAttempt)
	}

	// Healthy period still resets watchdog backoff.
	j.checkWithAdmission(now, false, func() error { return nil }, func() bool { return false })
	ts = ts.Add(xrayWatchdogHealthyFor)
	j.checkWithAdmission(now, false, func() error { return nil }, func() bool { return false })
	if j.failedAttempts != 0 || !j.nextAttempt.IsZero() {
		t.Fatal("sustained health did not reset watchdog backoff")
	}

	// Untracked failures (shared backoff inactive) keep watchdog exponential backoff.
	j.checkWithAdmission(now, true, func() error { calls++; return errors.New("untracked") }, func() bool { return false })
	j.checkWithAdmission(now, true, func() error { calls++; return errors.New("untracked") }, func() bool { return false })
	if calls != 4 || j.failedAttempts != 1 || j.nextAttempt.IsZero() {
		t.Fatalf("untracked failure did not apply watchdog backoff: calls=%d attempts=%d next=%v",
			calls, j.failedAttempts, j.nextAttempt)
	}
}
