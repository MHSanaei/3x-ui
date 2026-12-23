package job

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const (
	PostgresClientsBloatCheckInterval = 5 * time.Minute
	PostgresClientsBloatPeriod        = 7 * 24 * time.Hour
	postgresClientsBloatJitter        = time.Hour
	postgresClientsBloatLogInterval   = 24 * time.Hour
)

type PostgresClientsBloatJob struct {
	ctx        context.Context
	now        func() time.Time
	jitter     func() time.Duration
	run        func(context.Context) service.PostgresClientsBloatResult
	logWarning func(string)

	mu      sync.Mutex
	nextDue time.Time
	lastLog map[string]time.Time
}

func NewPostgresClientsBloatJob(ctx context.Context) *PostgresClientsBloatJob {
	return newPostgresClientsBloatJob(ctx, time.Now, func() time.Duration {
		return rand.N(postgresClientsBloatJitter)
	})
}

func newPostgresClientsBloatJob(ctx context.Context, now func() time.Time, jitter func() time.Duration) *PostgresClientsBloatJob {
	if ctx == nil {
		ctx = context.Background()
	}
	job := &PostgresClientsBloatJob{
		ctx:        ctx,
		now:        now,
		jitter:     jitter,
		run:        service.CheckPostgresClientsBloat,
		logWarning: func(line string) { logger.Warning(line) },
		lastLog:    make(map[string]time.Time),
	}
	job.nextDue = job.now().Add(job.jitter())
	return job
}

func (j *PostgresClientsBloatJob) Run() {
	now := j.now()
	j.mu.Lock()
	if now.Before(j.nextDue) {
		j.mu.Unlock()
		return
	}
	j.nextDue = now.Add(PostgresClientsBloatPeriod)
	j.mu.Unlock()
	if j.ctx != nil && j.ctx.Err() != nil {
		return
	}
	j.logResult(j.run(j.ctx))
}

func (j *PostgresClientsBloatJob) logResult(result service.PostgresClientsBloatResult) {
	if result.Outcome == service.PostgresClientsBloatHealthy ||
		(result.Outcome == service.PostgresClientsBloatSkipped && result.Reason == "postgres_required") {
		return
	}
	key := result.Outcome + "\x00" + result.Reason
	now := j.now()
	j.mu.Lock()
	if last, ok := j.lastLog[key]; ok && now.Sub(last) < postgresClientsBloatLogInterval {
		j.mu.Unlock()
		return
	}
	j.lastLog[key] = now
	j.mu.Unlock()
	if j.logWarning != nil {
		j.logWarning(result.Diagnostic())
	}
}
