package controller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gingzip "github.com/gin-contrib/gzip"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	gormlog "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const summaryScaleToken = "disposable-inbound-summary-scale-token"

type summaryScaleSQL struct {
	gormlog.Interface
	count atomic.Int64
	nanos atomic.Int64
}

func (m *summaryScaleSQL) Trace(_ context.Context, start time.Time, _ func() (string, int64), _ error) {
	m.count.Add(1)
	m.nanos.Add(time.Since(start).Nanoseconds())
}

type summaryHTTPSample struct {
	Decoded   int           `json:"decodedBytes"`
	Wire      int           `json:"gzipBytes"`
	Request   time.Duration `json:"requestNs"`
	TTFB      time.Duration `json:"ttfbNs"`
	Queries   int64         `json:"sqlCalls"`
	SQL       time.Duration `json:"sqlNs"`
	Allocated uint64        `json:"allocatedBytes"`
	Allocs    uint64        `json:"allocations"`
	HeapAfter uint64        `json:"heapAfterBytes"`
	GC        uint32        `json:"gcCycles"`
	PoolWait  time.Duration `json:"poolWaitNs"`
}

// TestAuthenticatedInboundSummaryScale compares the real routes under the same bearer-authenticated workload.
func TestAuthenticatedInboundSummaryScale(t *testing.T) {
	type fixture struct {
		members           int
		mixed             bool
		inbounds          int
		perInboundDisable bool
	}
	fixtures := []fixture{{1000, false, 20, false}, {1000, true, 20, false}}
	samples, warmups := 1, 1
	contention := os.Getenv("XUI_SUMMARY_CONTENTION_TEST") == "1"
	scaled := os.Getenv("XUI_SUMMARY_SCALE_TEST") == "1"
	prodShape := os.Getenv("XUI_SUMMARY_PROD_SHAPE_TEST") == "1"
	payloadDir := os.Getenv("XUI_SUMMARY_PAYLOAD_DIR")
	if scaled {
		fixtures = append(fixtures,
			fixture{10000, false, 20, false},
			fixture{54000, false, 20, false},
			fixture{108000, false, 20, false},
		)
		samples, warmups = 31, 3
	}
	if prodShape {
		// #7823 production-shaped workload: 35 inbounds, ~222,530 shared memberships with per-inbound enable overrides.
		fixtures = []fixture{{222530, false, 35, true}}
		samples, warmups = 5, 2
	}
	if contention {
		if !scaled {
			samples = 7
		}
		fixtures = []fixture{{54000, false, 20, false}}
		if scaled {
			fixtures = append(fixtures, fixture{108000, false, 20, false})
		}
	} else if payloadDir != "" && !prodShape {
		fixtures = []fixture{{54000, false, 20, false}}
	}
	samples = summaryScaleSetting(t, "XUI_SUMMARY_SAMPLES", samples)
	warmups = summaryScaleSetting(t, "XUI_SUMMARY_WARMUPS", warmups)
	revision := summaryGitMetadata("rev-parse", "HEAD")
	tracked := summaryGitMetadata("status", "--porcelain", "--untracked-files=no")
	for _, f := range fixtures {
		layout := "shared"
		if f.mixed {
			layout = "mixed"
		}
		t.Run(fmt.Sprintf("%d/%s", f.members, layout), func(t *testing.T) {
			cleanup, err := testpg.IsolatePackage("inbound_summary_scale")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "summary-scale.db"))
			inbounds, expected := seedSummaryScaleFixtureWithShape(t, f.members, f.mixed, f.inbounds, f.perInboundDisable)
			memberships := 0
			for _, inbound := range expected {
				memberships += inbound.members
			}
			db := database.GetDB()
			versionSQL := "select sqlite_version()"
			if db.Name() == "postgres" {
				versionSQL = "show server_version"
			}
			var dbVersion string
			if err := db.Raw(versionSQL).Scan(&dbVersion).Error; err != nil {
				t.Fatal(err)
			}
			t.Logf("summary-metadata revision=%s tracked_changes=%t go=%s os=%s/%s engine=%s db_version=%q gomaxprocs=%d gomemlimit=%q fixture=sequential-v1 layout=%s memberships=%d inbounds=%d samples=%d warmups=%d",
				revision, tracked != "", runtime.Version(), runtime.GOOS, runtime.GOARCH, db.Name(), dbVersion, runtime.GOMAXPROCS(0), os.Getenv("GOMEMLIMIT"), layout, memberships, len(inbounds), samples, warmups)
			meter := &summaryScaleSQL{Interface: db.Logger}
			db.Logger = meter
			server := newSummaryScaleHTTPServer(t)
			if contention {
				exerciseSummaryContention(t, server, inbounds[5].Id, samples, warmups)
				return
			}
			routes := []string{"list/slim", "summary"}
			for _, mode := range []string{"cold", "warm"} {
				results := make([][]summaryHTTPSample, len(routes))
				if mode == "warm" {
					for range warmups {
						for _, route := range routes {
							measureSummaryHTTP(t, server, meter, route, expected, "")
						}
					}
				}
				for i := range samples {
					pair := make([]summaryHTTPSample, len(routes))
					for pos := range routes {
						j := (i + pos) % len(routes)
						if mode == "cold" {
							space := ""
							if pos == 0 {
								space = " "
							}
							for _, row := range inbounds {
								if err := db.Model(&row).Update("settings", space+strings.TrimSpace(row.Settings)).Error; err != nil {
									t.Fatal(err)
								}
							}
						}
						out := ""
						if mode == "warm" && i == 0 {
							out = payloadDir
						}
						sample := measureSummaryHTTP(t, server, meter, routes[j], expected, out)
						raw, err := json.Marshal(sample)
						if err != nil {
							t.Fatal(err)
						}
						t.Logf("summary-sample engine=%s layout=%s members=%d mode=%s route=%s sample=%d position=%d %s",
							db.Name(), layout, memberships, mode, routes[j], i+1, pos+1, raw)
						pair[j] = sample
						results[j] = append(results[j], sample)
					}
					if got, baseline := pair[1].Decoded, pair[0].Decoded; got*10 >= baseline {
						t.Fatalf("sample %d: summary decoded bytes=%d, want at least 90%% reduction from %d", i+1, got, baseline)
					}
				}
				for i, result := range results {
					reportSummaryHTTP(t, db.Name(), mode, routes[i], memberships, result)
				}
			}
		})
	}
}

func summaryGitMetadata(args ...string) string {
	git := os.Getenv("XUI_SUMMARY_GIT")
	if git == "" {
		git = "git"
	}
	output, err := exec.Command(git, args...).Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(output))
}

func summaryScaleSetting(t *testing.T, name string, fallback int) int {
	t.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		t.Fatalf("%s must be a positive integer", name)
	}
	return n
}

func exerciseSummaryContention(t *testing.T, server *httptest.Server, inboundID, samples, warmups int) {
	t.Helper()
	const readers = 2
	const email = "fixture-000001@example.test"
	routes := []string{"list/slim", "summary"}
	for range warmups {
		for _, route := range routes {
			if err := summaryFixtureRequest(t.Context(), server, http.MethodGet, route, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	type durations struct{ foreground, accounting []time.Duration }
	results := map[string]*durations{"list/slim": {}, "summary": {}}
	for batch := range samples {
		for pos := range 2 {
			route := routes[(batch+pos)%2]
			started := make(chan struct{}, readers)
			done := make(chan error, readers)
			for range readers {
				go func() {
					trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { started <- struct{}{} }}
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					done <- summaryFixtureRequest(httptrace.WithClientTrace(ctx, trace), server, http.MethodGet, route, nil)
				}()
			}
			for range readers {
				select {
				case <-started:
				case err := <-done:
					t.Fatalf("admin request ended before writing: %v", err)
				}
			}
			type accountingSample struct {
				err     error
				elapsed time.Duration
			}
			accounted := make(chan accountingSample, 1)
			go func() {
				start := time.Now()
				_, _, err := (&service.InboundService{}).AddTraffic(nil, []*xray.ClientTraffic{{Email: email, Up: 7, Down: 11}})
				accounted <- accountingSample{err, time.Since(start)}
			}()
			body := fmt.Appendf(nil, `{"subSortIndex":%d}`, batch*2+pos+2)
			start := time.Now()
			err := summaryFixtureRequest(t.Context(), server, http.MethodPost, fmt.Sprintf("%d/subSortIndex", inboundID), body)
			results[route].foreground = append(results[route].foreground, time.Since(start))
			accounting := <-accounted
			results[route].accounting = append(results[route].accounting, accounting.elapsed)
			if err != nil || accounting.err != nil {
				t.Fatalf("foreground=%v, accounting=%v", err, accounting.err)
			}
			for range readers {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("summary-contention-sample engine=%s route=%s sample=%d position=%d readers=%d foreground_ns=%d accounting_ns=%d",
				database.GetDB().Name(), route, batch+1, pos+1, readers, results[route].foreground[batch], accounting.elapsed)
		}
	}
	var record xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", email).First(&record).Error; err != nil {
		t.Fatal(err)
	}
	if record.Up != 1234+2*int64(samples)*7 || record.Down != 6789+2*int64(samples)*11 {
		t.Fatalf("accounting mismatch: up=%d down=%d", record.Up, record.Down)
	}
	for _, route := range routes {
		result := results[route]
		slices.Sort(result.foreground)
		slices.Sort(result.accounting)
		t.Logf("summary-contention engine=%s route=%s samples=%d readers=%d foreground_ms=%.2f/%.2f/%.2f accounting_ms=%.2f/%.2f/%.2f up=%d down=%d",
			database.GetDB().Name(), route, samples, readers,
			summaryPercentileMS(result.foreground, 50), summaryPercentileMS(result.foreground, 95), summaryPercentileMS(result.foreground, 99),
			summaryPercentileMS(result.accounting, 50), summaryPercentileMS(result.accounting, 95), summaryPercentileMS(result.accounting, 99),
			record.Up, record.Down)
	}
}

func summaryFixtureRequest(ctx context.Context, server *httptest.Server, method, route string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, method, server.URL+"/panel/api/inbounds/"+route, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+summaryScaleToken)
	req.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	prefix := make([]byte, len(`{"success":true`))
	_, err = io.ReadFull(response.Body, prefix)
	if err != nil {
		return fmt.Errorf("read %s %s response: %w", method, route, err)
	}
	if response.StatusCode != http.StatusOK || string(prefix) != `{"success":true` {
		return fmt.Errorf("%s %s: status %d, prefix %q", method, route, response.StatusCode, prefix)
	}
	_, err = io.Copy(io.Discard, response.Body)
	return err
}

type summaryExpectedRow struct {
	row      model.Inbound
	members  int
	disabled int
}

func seedSummaryScaleFixture(t *testing.T, memberships int, mixed bool) ([]model.Inbound, map[int]summaryExpectedRow) {
	return seedSummaryScaleFixtureWithShape(t, memberships, mixed, 20, false)
}

func seedSummaryScaleFixtureWithShape(t *testing.T, memberships int, mixed bool, inboundCount int, perInboundDisable bool) ([]model.Inbound, map[int]summaryExpectedRow) {
	t.Helper()
	db := database.GetDB()
	membershipsPerClient := 5
	if inboundCount == 35 {
		membershipsPerClient = 7
	}
	groups := inboundCount / membershipsPerClient
	records := make([]model.ClientRecord, memberships/membershipsPerClient)
	byInbound := make([][]model.Client, inboundCount)
	disabledByInbound := make([]int, inboundCount)
	assignments := make([][]int, len(records))
	for i := range records {
		email := fmt.Sprintf("fixture-%06d@example.test", i)
		uuid := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		records[i] = model.ClientRecord{Email: email, UUID: uuid, Enable: true}
		start := i % groups * membershipsPerClient
		indices := make([]int, membershipsPerClient)
		for k := range membershipsPerClient {
			indices[k] = start + k
		}
		if mixed && inboundCount == 20 && start == 15 {
			// Each identity belongs to exactly one of three disjoint inbounds.
			indices = []int{start + (i/groups)%3}
		}
		assignments[i] = indices
		for pos, index := range indices {
			memberEnable := true
			if perInboundDisable && pos == 1 && i%10 == 0 {
				memberEnable = false
				disabledByInbound[index]++
			}
			byInbound[index] = append(byInbound[index], model.Client{Email: email, ID: uuid, Enable: memberEnable, Comment: "scale fixture"})
		}
	}
	if err := db.CreateInBatches(&records, 100).Error; err != nil {
		t.Fatal(err)
	}
	rows := make([]model.Inbound, inboundCount)
	for i := range rows {
		settings, err := json.Marshal(map[string]any{"clients": byInbound[i], "decryption": "none"})
		if err != nil {
			t.Fatal(err)
		}
		rows[i] = model.Inbound{
			UserId: 1, Tag: fmt.Sprintf("scale-%d", i), Remark: fmt.Sprintf("Scale %d", i), Port: 20000 + i,
			Enable: true, Protocol: model.VLESS, Settings: string(settings), StreamSettings: `{"network":"tcp","security":"none"}`,
		}
	}
	rows[0].Enable = false
	if mixed {
		rows[19].Protocol = model.Mixed
		rows[19].Settings = `{"network":"tcp","udp":false}`
		node := model.Node{Name: "summary scale node", Address: "127.0.0.1", Port: 2053, Guid: "scale-node"}
		if err := db.Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		for i := 10; i < 15; i++ {
			rows[i].NodeID, rows[i].OriginNodeGuid = &node.Id, node.Guid
		}
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	links := make([]model.ClientInbound, 0, memberships)
	stats := make([]xray.ClientTraffic, 0, len(records))
	for i, record := range records {
		for _, index := range assignments[i] {
			links = append(links, model.ClientInbound{ClientId: record.Id, InboundId: rows[index].Id})
		}
		stats = append(stats, xray.ClientTraffic{InboundId: rows[assignments[i][0]].Id, Email: record.Email, Enable: true, Up: 1234, Down: 6789})
	}
	if err := db.CreateInBatches(links, 200).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInBatches(stats, 200).Error; err != nil {
		t.Fatal(err)
	}
	expected := make(map[int]summaryExpectedRow, len(rows))
	for i, row := range rows {
		expected[row.Id] = summaryExpectedRow{row: row, members: len(byInbound[i]), disabled: disabledByInbound[i]}
	}
	return rows, expected
}

func newSummaryScaleHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	token := model.ApiToken{
		Name: "summary HTTP fixture", Token: crypto.HashTokenSHA256(summaryScaleToken), Scope: model.ApiScopeAdmin, Enabled: true,
	}
	if err := database.GetDB().Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("disposable-summary-scale-cookie"))))
	router.Use(gingzip.Gzip(gingzip.DefaultCompression))
	router.Use(middleware.DatabaseWork(service.BeginDatabaseWork))
	api := &APIController{}
	group := router.Group("/panel/api/inbounds", api.checkAPIAuth, api.enforceTokenScope)
	NewInboundController(group)
	server := httptest.NewServer(router)
	server.Client().Timeout = 30 * time.Second
	t.Cleanup(server.Close)
	return server
}

func measureSummaryHTTP(t *testing.T, server *httptest.Server, meter *summaryScaleSQL, route string, expected map[int]summaryExpectedRow, payloadDir string) summaryHTTPSample {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/panel/api/inbounds/"+route, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+summaryScaleToken)
	request.Header.Set("Accept-Encoding", "gzip")
	pool, err := database.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	var memBefore, memAfter runtime.MemStats
	runtime.ReadMemStats(&memBefore)
	waitBefore := pool.Stats().WaitDuration
	before, sqlBefore := meter.count.Load(), meter.nanos.Load()
	start := time.Now()
	var ttfb time.Duration
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		GotFirstResponseByte: func() { ttfb = time.Since(start) },
	}))
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	wire, err := io.ReadAll(response.Body)
	elapsed := time.Since(start)
	sqlCalls, sqlTime := meter.count.Load()-before, time.Duration(meter.nanos.Load()-sqlBefore)
	wait := pool.Stats().WaitDuration - waitBefore
	runtime.ReadMemStats(&memAfter)
	if err != nil || response.StatusCode != http.StatusOK || response.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("%s: status=%d encoding=%q error=%v", route, response.StatusCode, response.Header.Get("Content-Encoding"), err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	decoded, err := io.ReadAll(reader)
	if err != nil || !bytes.HasPrefix(decoded, []byte(`{"success":true`)) {
		t.Fatalf("read %s response: bytes=%d err=%v", route, len(decoded), err)
	}
	verifySummaryScaleHTTP(t, route, decoded, expected)
	if payloadDir != "" {
		name := strings.ReplaceAll(route, "/", "-") + ".json"
		if err := os.WriteFile(filepath.Join(payloadDir, name), decoded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return summaryHTTPSample{
		Decoded: len(decoded), Wire: len(wire), Request: elapsed, TTFB: ttfb, Queries: sqlCalls,
		SQL: sqlTime, Allocated: memAfter.TotalAlloc - memBefore.TotalAlloc, Allocs: memAfter.Mallocs - memBefore.Mallocs,
		HeapAfter: memAfter.HeapAlloc, GC: memAfter.NumGC - memBefore.NumGC, PoolWait: wait,
	}
}

func verifySummaryScaleHTTP(t *testing.T, route string, raw []byte, expected map[int]summaryExpectedRow) {
	t.Helper()
	if route == "summary" && (bytes.Contains(raw, []byte(`"clientStats"`)) || bytes.Contains(raw, []byte(`"settings"`))) {
		t.Fatal("summary exposed member projections")
	}
	var response struct {
		Obj []struct {
			inboundsummary.Row
			ClientStats []json.RawMessage `json:"clientStats"`
		}
	}
	if err := json.Unmarshal(raw, &response); err != nil || len(response.Obj) != len(expected) {
		t.Fatalf("decode %s: rows=%d error=%v", route, len(response.Obj), err)
	}
	seen := make(map[int]bool, len(expected))
	for _, row := range response.Obj {
		want, found := expected[row.ID]
		if !found || seen[row.ID] || row.Tag != want.row.Tag || row.Enable != want.row.Enable ||
			row.Protocol != string(want.row.Protocol) || !sameSummaryNode(row.NodeID, want.row.NodeID) {
			t.Fatalf("%s returned unexpected inbound %d (%s, %s)", route, row.ID, row.Tag, row.Protocol)
		}
		seen[row.ID] = true
		if route == "list/slim" {
			if len(row.ClientStats) != want.members {
				t.Fatalf("legacy inbound %d counted %d of %d membership stats", row.ID, len(row.ClientStats), want.members)
			}
			continue
		}
		counts := inboundsummary.InboundSummaryCounts{Total: want.members}
		attribution := "unavailable"
		switch {
		case want.row.Protocol == model.Mixed:
			attribution = "unsupported"
		case !want.row.Enable:
			counts.Disabled, attribution = want.members, "inbound"
		default:
			counts.Disabled = want.disabled
			counts.Active = want.members - want.disabled
		}
		onlineMatches := row.Online == nil
		if attribution == "inbound" {
			onlineMatches = row.Online != nil && *row.Online == 0
		}
		if row.Counts != counts || row.OnlineAttribution != attribution || !onlineMatches {
			t.Fatalf("summary inbound %d: counts=%+v online=%v attribution=%q, want counts=%+v attribution=%q", row.ID, row.Counts, row.Online, row.OnlineAttribution, counts, attribution)
		}
	}
}

func sameSummaryNode(left, right *int) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func reportSummaryHTTP(t *testing.T, engine, mode, route string, memberships int, result []summaryHTTPSample) {
	t.Helper()
	requests, ttfbs := make([]time.Duration, len(result)), make([]time.Duration, len(result))
	for i, sample := range result {
		requests[i], ttfbs[i] = sample.Request, sample.TTFB
	}
	slices.Sort(requests)
	slices.Sort(ttfbs)
	t.Logf("summary-ab engine=%s members=%d mode=%s route=%s samples=%d errors=0 http_ms=%.2f/%.2f/%.2f ttfb_ms=%.2f/%.2f/%.2f",
		engine, memberships, mode, route, len(result),
		summaryPercentileMS(requests, 50), summaryPercentileMS(requests, 95), summaryPercentileMS(requests, 99),
		summaryPercentileMS(ttfbs, 50), summaryPercentileMS(ttfbs, 95), summaryPercentileMS(ttfbs, 99))
}

func summaryPercentileMS(values []time.Duration, percent int) float64 {
	return float64(values[(len(values)*percent+99)/100-1].Microseconds()) / 1000
}
