package service

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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
	return fmt.Sprintf("samples=%d wait_p50/p95/p99_ms=%s total_p50/p95/p99_ms=%s",
		len(s.wait), metricPercentiles(s.wait), metricPercentiles(s.total))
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

func measureForegroundClientOperations(t *testing.T, db *gorm.DB, cycle func()) {
	t.Helper()
	inbound := model.Inbound{UserId: 1, Protocol: model.VLESS, Tag: "foreground-bench", Port: 39999, Settings: `{"clients":[]}`}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	type sample struct {
		create, renew, reset time.Duration
		err                  error
	}
	done := make(chan []sample, 1)
	go func() {
		var samples []sample
		clients, inbounds := &ClientService{}, &InboundService{}
		for range 12 {
			client := model.Client{Email: "bench-" + uuid.NewString(), ID: uuid.NewString(), ExpiryTime: time.Now().Add(24 * time.Hour).UnixMilli(), Enable: true}
			emails := []string{client.Email}
			var times sample
			start := time.Now()
			_, times.err = clients.Create(inbounds, &ClientCreatePayload{Client: client, InboundIds: []int{inbound.Id}})
			times.create = time.Since(start)
			if times.err == nil {
				start = time.Now()
				_, _, times.err = clients.BulkAdjust(inbounds, emails, 1, 0, "", nil, "")
				times.renew = time.Since(start)
			}
			if times.err == nil {
				start = time.Now()
				_, times.err = clients.BulkResetTraffic(inbounds, emails)
				times.reset = time.Since(start)
			}
			samples = append(samples, times)
			if times.err != nil {
				break
			}
		}
		done <- samples
	}()
	cycle()
	var creates, renewals, resets []time.Duration
	for _, sample := range <-done {
		if sample.err != nil {
			t.Fatal(sample.err)
		}
		creates = append(creates, sample.create)
		renewals = append(renewals, sample.renew)
		resets = append(resets, sample.reset)
	}
	t.Logf("CLIENT_OPERATIONS samples=%d create_p50/p95/p99_ms=%s renew_p50/p95/p99_ms=%s reset_p50/p95/p99_ms=%s",
		len(creates), metricPercentiles(creates), metricPercentiles(renewals), metricPercentiles(resets))
}
