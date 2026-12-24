package job

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type postgresClientsBloatJobTestContextKey struct{}

func TestPostgresClientsBloatJobHonorsStartupJitterWeeklyPeriodAndCancellation(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	baseCtx, cancel := context.WithCancel(context.WithValue(context.Background(), postgresClientsBloatJobTestContextKey{}, "job-context"))
	defer cancel()

	calls := 0
	var gotCtx context.Context
	job := newPostgresClientsBloatJob(baseCtx, func() time.Time { return now }, func() time.Duration { return 30 * time.Minute })
	job.run = func(callCtx context.Context) service.PostgresClientsBloatResult {
		calls++
		gotCtx = callCtx
		return service.PostgresClientsBloatResult{Outcome: service.PostgresClientsBloatSkipped, Reason: "postgres_required"}
	}
	if !job.nextDue.Equal(now.Add(30 * time.Minute)) {
		t.Fatalf("initial nextDue = %v, want %v", job.nextDue, now.Add(30*time.Minute))
	}
	job.Run()
	if calls != 0 {
		t.Fatalf("job ran before startup jitter elapsed: calls=%d", calls)
	}
	now = now.Add(29 * time.Minute)
	job.Run()
	if calls != 0 {
		t.Fatalf("job ran one minute early: calls=%d", calls)
	}
	now = now.Add(time.Minute)
	job.Run()
	if calls != 1 || gotCtx != baseCtx {
		t.Fatalf("first due run: calls=%d context=%v, want 1 and job context", calls, gotCtx)
	}
	if !job.nextDue.Equal(now.Add(PostgresClientsBloatPeriod)) {
		t.Fatalf("nextDue after run = %v, want %v", job.nextDue, now.Add(PostgresClientsBloatPeriod))
	}
	now = now.Add(PostgresClientsBloatPeriod - time.Second)
	job.Run()
	if calls != 1 {
		t.Fatalf("job ran before weekly period elapsed: calls=%d", calls)
	}
	now = now.Add(time.Second)
	job.Run()
	if calls != 2 {
		t.Fatalf("second weekly run: calls=%d, want 2", calls)
	}
	cancel()
	now = now.Add(PostgresClientsBloatPeriod)
	job.Run()
	if calls != 2 {
		t.Fatalf("canceled job executed: calls=%d, want 2", calls)
	}
}

// A check that could not look, for a lock or a restore in progress, must not wait a week.
func TestPostgresClientsBloatJobRetriesACheckThatCouldNotLook(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	job := newPostgresClientsBloatJob(context.Background(), func() time.Time { return now }, func() time.Duration { return 0 })
	var warnings []string
	job.logWarning = func(line string) { warnings = append(warnings, line) }
	results := []service.PostgresClientsBloatResult{
		{Outcome: service.PostgresClientsBloatSkipped, Reason: "lock_timeout"},
		{Outcome: service.PostgresClientsBloatSkipped, Reason: "lock_timeout"},
		{Outcome: service.PostgresClientsBloatUnverified, Reason: "pgstattuple_not_installed"},
	}
	calls := 0
	job.run = func(context.Context) service.PostgresClientsBloatResult {
		calls++
		return results[calls-1]
	}

	for _, step := range []struct {
		wait      time.Duration
		wantCalls int
	}{
		{0, 1},
		{postgresClientsBloatRetry - time.Second, 1},
		{time.Second, 2},
		{postgresClientsBloatRetry, 3},
		{PostgresClientsBloatPeriod - time.Second, 3},
		{time.Second, 4},
	} {
		now = now.Add(step.wait)
		if step.wantCalls == 4 {
			results = append(results, service.PostgresClientsBloatResult{Outcome: service.PostgresClientsBloatHealthy})
		}
		job.Run()
		if calls != step.wantCalls {
			t.Fatalf("after %v more: %d checks, want %d", step.wait, calls, step.wantCalls)
		}
	}
	if len(warnings) != 2 || !strings.Contains(warnings[0], "reason=lock_timeout") || !strings.Contains(warnings[1], "reason=pgstattuple_not_installed") {
		t.Fatalf("warnings = %q, want the repeated lock timeout once and the verdict once", warnings)
	}
}

func TestPostgresClientsBloatJobRateLimitsAndSuppressesNoise(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	job := newPostgresClientsBloatJob(context.Background(), func() time.Time { return now }, func() time.Duration { return 0 })
	var warnings []string
	job.logWarning = func(line string) { warnings = append(warnings, line) }

	// SQLite no-op, a panel going down and healthy checks stay silent.
	job.logResult(service.PostgresClientsBloatResult{Outcome: service.PostgresClientsBloatSkipped, Reason: "postgres_required"})
	job.logResult(service.PostgresClientsBloatResult{Outcome: service.PostgresClientsBloatSkipped, Reason: "panel_shutdown"})
	job.logResult(service.PostgresClientsBloatResult{Outcome: service.PostgresClientsBloatSkipped, Reason: "canceled"})
	job.logResult(service.PostgresClientsBloatResult{Outcome: service.PostgresClientsBloatHealthy, Reason: "below_relation_size_threshold", RelationBytes: 16 << 20})
	if len(warnings) != 0 {
		t.Fatalf("silent results logged warnings: %v", warnings)
	}

	unverified := service.PostgresClientsBloatResult{
		Outcome:       service.PostgresClientsBloatUnverified,
		Reason:        "pgstattuple_not_installed",
		RelationBytes: 141 << 20,
		HeapBytes:     140 << 20,
	}
	job.logResult(unverified)
	job.logResult(unverified)
	if len(warnings) != 1 {
		t.Fatalf("repeated unverified warnings = %d, want 1: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "outcome=unverified") ||
		!strings.Contains(warnings[0], "reason=pgstattuple_not_installed") ||
		strings.Contains(warnings[0], "approx_free_percent") {
		t.Fatalf("unexpected unverified warning = %q", warnings[0])
	}

	detected := service.PostgresClientsBloatResult{
		Outcome:           service.PostgresClientsBloatDetected,
		Reason:            "bloat_threshold_exceeded",
		RelationBytes:     141 << 20,
		HeapBytes:         141 << 20,
		ApproxVerified:    true,
		ApproxTableBytes:  141 << 20,
		ApproxFreeBytes:   136 << 20,
		ApproxFreePercent: 96.39,
	}
	job.logResult(detected)
	job.logResult(detected)
	if len(warnings) != 2 {
		t.Fatalf("detected warnings = %d, want 2: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[1], "outcome=bloat_detected") ||
		!strings.Contains(warnings[1], "approx_free_percent=96.39") ||
		!strings.Contains(warnings[1], "action=operator_maintenance_recommended") {
		t.Fatalf("unexpected detected warning = %q", warnings[1])
	}

	now = now.Add(24 * time.Hour)
	job.logResult(unverified)
	job.logResult(detected)
	if len(warnings) != 4 {
		t.Fatalf("warnings after 24h window = %d, want 4", len(warnings))
	}
}
