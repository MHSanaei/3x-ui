package service

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type presenceBenchQueries struct {
	gormlogger.Interface
	mu                sync.Mutex
	validation, fence []time.Duration
}

func (l *presenceBenchQueries) Trace(_ context.Context, start time.Time, sql func() (string, int64), _ error) {
	duration := time.Since(start)
	query, _ := sql()
	l.mu.Lock()
	defer l.mu.Unlock()
	if strings.Contains(query, "SELECT c.id, c.email, c.snapshot_revision FROM clients c") {
		l.validation = append(l.validation, duration)
	}
	if strings.Contains(query, "SELECT id, snapshot_revision FROM") {
		l.fence = append(l.fence, duration)
	}
}

func measureSharedHTTPPresence(t *testing.T, db *gorm.DB, svc *InboundService, foreground *httptest.Server, clients, peers, samples int) {
	t.Helper()
	p := useOnlineTestProcess(t)
	dbLogger := db.Logger
	queries := &presenceBenchQueries{Interface: gormlogger.Discard}
	db.Logger = queries
	defer func() { db.Logger = dbLogger }()
	var nodes []model.Node
	if err := db.Order("id").Find(&nodes).Error; err != nil || len(nodes) != peers {
		t.Fatalf("presence peers: %d %v", len(nodes), err)
	}
	if err := db.Model(&model.Node{}).Where("1 = 1").Update("status", "online").Error; err != nil {
		t.Fatal(err)
	}
	var emails []string
	if err := db.Model(&model.ClientRecord{}).Where("email <> ?", "foreground-probe").
		Order("id").Limit(clients/5).Pluck("email", &emails).Error; err != nil || len(emails) != clients/5 {
		t.Fatalf("presence roster: %d %v", len(emails), err)
	}
	stopForeground := sync.OnceValues(sampleSharedHTTPForeground(t.Context(), foreground))
	defer func() { _, _ = stopForeground() }()
	var mu sync.Mutex
	var times []time.Duration
	for i := range samples {
		held, blockDone := make(chan struct{}), make(chan error, 1)
		go func() {
			blockDone <- submitTrafficWriteBackground(func() error {
				close(held)
				time.Sleep(15 * time.Millisecond)
				return nil
			})
		}()
		waitTrafficWriterSignal(t, held, "presence benchmark did not acquire the writer")
		var group sync.WaitGroup
		for j := range nodes {
			group.Go(func() {
				node := &nodes[j]
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
				defer cancel()
				poll, err := svc.BeginNodePresencePoll(ctx, node.Id)
				if err != nil {
					t.Errorf("presence preflight: %v", err)
					return
				}
				report := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
					node.Guid: {Emails: emails, Active: []string{}},
				}}
				if _, err := svc.PublishNodePresence(ctx, node, poll, node.Guid, report, time.Now()); err != nil {
					t.Errorf("presence publication: %v", err)
					return
				}
				sample := p.GetNodeOnlineObservations(time.Now())[node.Id]
				if sample.Status != "fresh" || sample.Synced != len(emails) {
					t.Errorf("inexact presence sample: %+v", sample)
				}
				mu.Lock()
				times = append(times, time.Since(start))
				mu.Unlock()
			})
		}
		group.Wait()
		if err := waitTrafficWriterErr(t, blockDone); err != nil {
			t.Fatal(err)
		}
		if t.Failed() {
			t.Fatalf("presence contention cycle %d failed", i+1)
		}
	}
	foregroundTimes, err := stopForeground()
	if err != nil {
		t.Fatal(err)
	}
	if len(times) != samples*peers || len(queries.validation) == 0 || len(queries.fence) == 0 || len(foregroundTimes) == 0 {
		t.Fatal("presence benchmark did not exercise the validation, writer fence and foreground paths")
	}
	t.Logf("SHARED_HTTP_PRESENCE peers=%d online_per_peer=%d publications=%d validation_queries=%d fence_queries=%d publication_p50/p95/p99_ms=%s validation_sql_ms=%s fence_sql_ms=%s foreground_samples=%d foreground_p50/p95/p99_ms=%s",
		peers, len(emails), len(times), len(queries.validation), len(queries.fence), metricPercentiles(times), metricPercentiles(queries.validation), metricPercentiles(queries.fence), len(foregroundTimes), metricPercentiles(foregroundTimes))
	if len(p.GetOnlineClients()) != len(emails) {
		t.Fatalf("shared clients were not deduplicated across %d peers", peers)
	}
}
