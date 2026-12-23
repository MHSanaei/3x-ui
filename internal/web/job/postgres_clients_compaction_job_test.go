package job

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type postgresClientsCompactionJobTestContextKey struct{}

func TestPostgresClientsCompactionJobHonorsStartupJitterAndWeeklyPeriod(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ctx := context.WithValue(context.Background(), postgresClientsCompactionJobTestContextKey{}, "job-context")
	calls := 0
	var gotCtx context.Context
	job := newPostgresClientsCompactionJob(ctx, func() time.Time { return now }, func() time.Duration { return 30 * time.Minute })
	job.run = func(callCtx context.Context) service.PostgresClientsCompactionResult {
		calls++
		gotCtx = callCtx
		return service.PostgresClientsCompactionResult{Outcome: service.PostgresClientsCompactionSkipped, Reason: "postgres_required"}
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
	if calls != 1 || gotCtx != ctx {
		t.Fatalf("first due run: calls=%d context=%v, want 1 and job context", calls, gotCtx)
	}
	if !job.nextDue.Equal(now.Add(PostgresClientsCompactionPeriod)) {
		t.Fatalf("nextDue after run = %v, want %v", job.nextDue, now.Add(PostgresClientsCompactionPeriod))
	}
	now = now.Add(PostgresClientsCompactionPeriod - time.Second)
	job.Run()
	if calls != 1 {
		t.Fatalf("job ran before weekly period elapsed: calls=%d", calls)
	}
	now = now.Add(time.Second)
	job.Run()
	if calls != 2 {
		t.Fatalf("second weekly run: calls=%d, want 2", calls)
	}
}

func TestPostgresClientsCompactionJobRateLimitsDiagnostics(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	job := newPostgresClientsCompactionJob(context.Background(), func() time.Time { return now }, func() time.Duration { return 0 })
	var infos, warnings []string
	job.logInfo = func(line string) { infos = append(infos, line) }
	job.logWarning = func(line string) { warnings = append(warnings, line) }

	skip := service.PostgresClientsCompactionResult{Outcome: service.PostgresClientsCompactionSkipped, Reason: "pgstattuple_unavailable"}
	job.logResult(skip)
	job.logResult(skip)
	if len(warnings) != 1 {
		t.Fatalf("repeated skip warnings = %d, want 1: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "reason=pgstattuple_unavailable") {
		t.Fatalf("warning = %q, want skip reason", warnings[0])
	}
	now = now.Add(24 * time.Hour)
	job.logResult(skip)
	if len(warnings) != 2 {
		t.Fatalf("warnings after rate limit window = %d, want 2", len(warnings))
	}
	job.logResult(service.PostgresClientsCompactionResult{Outcome: service.PostgresClientsCompactionSkipped, Reason: "postgres_required"})
	if len(warnings) != 2 || len(infos) != 0 {
		t.Fatalf("SQLite no-op logged: warnings=%d infos=%d", len(warnings), len(infos))
	}
	compacted := service.PostgresClientsCompactionResult{Outcome: service.PostgresClientsCompactionCompacted, Reason: "compacted", RelationBytesBefore: 200, RelationBytesAfter: 20}
	job.logResult(compacted)
	job.logResult(compacted)
	if len(infos) != 2 || len(warnings) != 2 {
		t.Fatalf("success log counts: infos=%d warnings=%d, want 2 and 2", len(infos), len(warnings))
	}
	if !strings.Contains(infos[0], "outcome=compacted") || !strings.Contains(infos[0], "relation_bytes_before=200") {
		t.Fatalf("success diagnostic = %q", infos[0])
	}
}
