package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type nodeStatusBenchmarkTrace struct {
	logger.Interface
	sql     string
	rows    int64
	elapsed time.Duration
}

func (l *nodeStatusBenchmarkTrace) Trace(_ context.Context, start time.Time, fc func() (string, int64), _ error) {
	elapsed := time.Since(start)
	sql, rows := fc()
	if strings.Contains(sql, "client_inbounds") && strings.Contains(sql, "client_traffics") {
		l.sql, l.rows, l.elapsed = sql, rows, elapsed
	}
}

// Benchmark the actual list handler. The issue's 115,237 memberships include
// local inbounds. Put 25,500 memberships on remote inbounds to match the
// approximate remote rows per query inferred from the issue's production log.
func BenchmarkNodeDashboardClientCounts(b *testing.B) {
	cleanup, err := testpg.IsolatePackage("node_dashboard_bench")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(cleanup)
	engine := newNodeCredentialTestEngine(b)
	seedNodeDashboardBenchmark(b)
	db := database.GetDB()
	if database.IsPostgres() {
		for _, table := range []string{"inbounds", "client_inbounds", "clients", "client_traffics"} {
			if err := db.Exec("ANALYZE " + table).Error; err != nil {
				b.Fatal(err)
			}
		}
	}

	serve := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/nodes/list", nil))
		return w
	}
	response := struct {
		Success bool
		Obj     []struct{ ActiveCount, DepletedCount int }
	}{}
	first := serve()
	if err := json.Unmarshal(first.Body.Bytes(), &response); err != nil || first.Code != http.StatusOK ||
		!response.Success || len(response.Obj) != 4 || response.Obj[0].ActiveCount == 0 || response.Obj[0].DepletedCount == 0 {
		b.Fatalf("node list setup failed: HTTP %d %s, decode error %v", first.Code, first.Body, err)
	}
	var latencies []time.Duration
	b.ReportAllocs()
	for b.Loop() {
		start := time.Now()
		serve()
		latencies = append(latencies, time.Since(start))
	}
	slices.Sort(latencies)
	for _, percentage := range []int{50, 95, 99} {
		rank := (percentage*len(latencies) + 99) / 100
		b.ReportMetric(float64(latencies[rank-1])/float64(time.Millisecond), fmt.Sprintf("http-p%d-ms", percentage))
	}

	// Sample request heap growth separately to keep GC controls and SQL
	// rendering out of the latency and allocation measurements.
	func() {
		previousGC := debug.SetGCPercent(-1)
		defer debug.SetGCPercent(previousGC)
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		w := serve()
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(w)
		b.ReportMetric(float64(after.HeapAlloc)-float64(before.HeapAlloc), "heap-growth-B")
	}()

	previousLogger := db.Logger
	trace := &nodeStatusBenchmarkTrace{Interface: previousLogger}
	db.Logger = trace
	serve()
	db.Logger = previousLogger
	if trace.rows <= 0 {
		b.Fatal("benchmark did not observe the client status query")
	}
	b.ReportMetric(float64(trace.rows), "status-rows/op")
	b.ReportMetric(float64(trace.elapsed)/float64(time.Millisecond), "status-query-scan-ms")
	if database.IsPostgres() {
		reportNodeStatusPostgresTime(b, trace.sql)
	}
}

func seedNodeDashboardBenchmark(b *testing.B) {
	b.Helper()
	const clientCount = 7110
	const remoteInbounds = 8
	db := database.GetDB()
	nodes := make([]model.Node, 4)
	for i := range nodes {
		nodes[i] = model.Node{Name: fmt.Sprintf("Node %d", i), Guid: fmt.Sprintf("node-guid-%d", i)}
	}
	inbounds := make([]model.Inbound, 30)
	clients := make([]model.ClientRecord, clientCount)
	traffic := make([]xray.ClientTraffic, clientCount)
	if err := db.Create(&nodes).Error; err != nil {
		b.Fatal(err)
	}
	for i := range inbounds {
		inbounds[i].Tag = fmt.Sprintf("inbound-%d", i)
		if i < remoteInbounds {
			node := &nodes[i/2]
			inbounds[i].NodeID, inbounds[i].OriginNodeGuid = &node.Id, node.Guid
		}
	}
	for i := range clients {
		email := fmt.Sprintf("customer-%d@example.test", i)
		clients[i] = model.ClientRecord{Email: email, Enable: true}
		traffic[i] = xray.ClientTraffic{Email: email, InboundId: 99999, Up: int64(i % 150), Total: 100}
	}
	for _, batch := range []any{&inbounds, &clients, &traffic} {
		if err := db.CreateInBatches(batch, 500).Error; err != nil {
			b.Fatal(err)
		}
	}
	makeLinks := func(inbounds []model.Inbound, size int) []model.ClientInbound {
		links := make([]model.ClientInbound, 0, size)
		for i := range size {
			inbound := i % len(inbounds)
			client := (i/len(inbounds) + inbound*997) % clientCount
			links = append(links, model.ClientInbound{ClientId: clients[client].Id, InboundId: inbounds[inbound].Id})
		}
		return links
	}
	links := append(makeLinks(inbounds[:remoteInbounds], 25_500), makeLinks(inbounds[remoteInbounds:], 89_737)...)
	if err := db.CreateInBatches(&links, 1000).Error; err != nil {
		b.Fatal(err)
	}
}

func reportNodeStatusPostgresTime(b *testing.B, sql string) {
	b.Helper()
	serverTimes := make([]float64, 11)
	for i := range serverTimes {
		var raw []byte
		if err := database.GetDB().Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) " + sql).Row().Scan(&raw); err != nil {
			b.Fatal(err)
		}
		var plan []struct {
			ExecutionTime float64 `json:"Execution Time"`
		}
		if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 || plan[0].ExecutionTime <= 0 {
			b.Fatalf("unexpected PostgreSQL EXPLAIN result: %s, error %v", raw, err)
		}
		serverTimes[i] = plan[0].ExecutionTime
	}
	slices.Sort(serverTimes)
	b.ReportMetric(serverTimes[len(serverTimes)/2], "pg-exec-p50-ms")
}
