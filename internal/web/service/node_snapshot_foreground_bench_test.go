package service

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const benchForegroundUpdate = "UPDATE snapshot_bench_foreground SET version = version + 1 WHERE id = 1"

func initBenchForeground(t testing.TB, db *gorm.DB) {
	t.Helper()
	for _, query := range []string{
		"CREATE TABLE snapshot_bench_foreground (id INTEGER PRIMARY KEY, version INTEGER NOT NULL)",
		"INSERT INTO snapshot_bench_foreground (id, version) VALUES (1, 0)",
	} {
		if err := db.Exec(query).Error; err != nil {
			t.Fatal(err)
		}
	}
}

type foregroundLatencies struct {
	wait, total []time.Duration
}

func (s foregroundLatencies) String() string {
	hold := make([]time.Duration, len(s.wait))
	for i := range hold {
		hold[i] = s.total[i] - s.wait[i]
	}
	return fmt.Sprintf("samples=%d wait_p50/p95/p99_ms=%s hold_p50/p95/p99_ms=%s total_p50/p95/p99_ms=%s",
		len(s.wait), metricPercentiles(s.wait), metricPercentiles(hold), metricPercentiles(s.total))
}

func metricPercentiles(values []time.Duration) string {
	if len(values) == 0 {
		return "n/a"
	}
	values = slices.Clone(values)
	slices.Sort(values)
	percentile := func(f float64) float64 {
		return float64(values[int(math.Ceil(float64(len(values))*f))-1]) / float64(time.Millisecond)
	}
	return fmt.Sprintf("%.2f/%.2f/%.2f", percentile(.50), percentile(.95), percentile(.99))
}

func sampleForegroundWrites(ctx context.Context) func() (foregroundLatencies, error) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var samples foregroundLatencies
	var err error
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			queued := time.Now()
			var waited time.Duration
			err = runSerializedTx(func(tx *gorm.DB) error {
				waited = time.Since(queued)
				return tx.Session(&gorm.Session{Logger: logger.Discard}).Exec(benchForegroundUpdate).Error
			})
			if err != nil {
				return
			}
			samples.wait = append(samples.wait, waited)
			samples.total = append(samples.total, time.Since(queued))
		}
	}()
	return func() (foregroundLatencies, error) {
		cancel()
		<-done
		return samples, err
	}
}
