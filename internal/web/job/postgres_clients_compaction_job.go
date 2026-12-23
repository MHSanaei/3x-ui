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
	PostgresClientsCompactionCheckInterval = 5 * time.Minute
	PostgresClientsCompactionPeriod        = 7 * 24 * time.Hour
	postgresClientsCompactionJitter        = time.Hour
	postgresClientsCompactionLogInterval   = 24 * time.Hour
)

type PostgresClientsCompactionJob struct {
	ctx        context.Context
	now        func() time.Time
	jitter     func() time.Duration
	run        func(context.Context) service.PostgresClientsCompactionResult
	logInfo    func(string)
	logWarning func(string)

	mu      sync.Mutex
	nextDue time.Time
	lastLog map[string]time.Time
}

func NewPostgresClientsCompactionJob(ctx context.Context) *PostgresClientsCompactionJob {
	return newPostgresClientsCompactionJob(ctx, time.Now, func() time.Duration {
		return rand.N(postgresClientsCompactionJitter)
	})
}

func newPostgresClientsCompactionJob(ctx context.Context, now func() time.Time, jitter func() time.Duration) *PostgresClientsCompactionJob {
	if ctx == nil {
		ctx = context.Background()
	}
	job := &PostgresClientsCompactionJob{
		ctx:        ctx,
		now:        now,
		jitter:     jitter,
		run:        service.RunPostgresClientsCompaction,
		logInfo:    func(line string) { logger.Info(line) },
		logWarning: func(line string) { logger.Warning(line) },
		lastLog:    make(map[string]time.Time),
	}
	job.nextDue = job.now().Add(job.jitter())
	return job
}

func (j *PostgresClientsCompactionJob) Run() {
	now := j.now()
	j.mu.Lock()
	if now.Before(j.nextDue) {
		j.mu.Unlock()
		return
	}
	j.nextDue = now.Add(PostgresClientsCompactionPeriod)
	j.mu.Unlock()
	if j.ctx != nil && j.ctx.Err() != nil {
		return
	}
	result := j.run(j.ctx)
	j.logResult(result)
}

func (j *PostgresClientsCompactionJob) logResult(result service.PostgresClientsCompactionResult) {
	if result.Outcome == service.PostgresClientsCompactionSkipped && result.Reason == "postgres_required" {
		return
	}
	if result.Outcome != service.PostgresClientsCompactionCompacted {
		key := result.Outcome + "\x00" + result.Reason
		now := j.now()
		j.mu.Lock()
		if last, ok := j.lastLog[key]; ok && now.Sub(last) < postgresClientsCompactionLogInterval {
			j.mu.Unlock()
			return
		}
		j.lastLog[key] = now
		j.mu.Unlock()
	}
	line := result.Diagnostic()
	if result.Outcome == service.PostgresClientsCompactionCompacted {
		if j.logInfo != nil {
			j.logInfo(line)
		}
		return
	}
	if j.logWarning != nil {
		j.logWarning(line)
	}
}
