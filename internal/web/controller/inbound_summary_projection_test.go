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
	"path/filepath"
	"runtime"
	"slices"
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

const summaryProjectionToken = "disposable-inbound-summary-scale-token"

type summaryProjectionSQL struct {
	gormlog.Interface
	count atomic.Int64
	rows  atomic.Int64
}

func (m *summaryProjectionSQL) Trace(_ context.Context, _ time.Time, record func() (string, int64), _ error) {
	m.count.Add(1)
	_, rows := record()
	if rows > 0 {
		m.rows.Add(rows)
	}
}

type summaryProjectionHTTPSample struct {
	decoded, wire int
	request, ttfb time.Duration
	queries, rows int64
	allocBytes    uint64
}

// TestInboundSummaryProjectionScale measures route parity and backend work under bearer authentication.
func TestInboundSummaryProjectionScale(t *testing.T) {
	sizes := []int{1000}
	samples := 1
	if os.Getenv("XUI_SUMMARY_SCALE_TEST") == "1" {
		sizes = append(sizes, 10000, 54000, 108000)
		samples = 7
	}
	for _, memberships := range sizes {
		t.Run(fmt.Sprint(memberships), func(t *testing.T) {
			cleanup, err := testpg.IsolatePackage("inbound_summary_scale")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "summary-scale.db"))
			inbounds := seedSummaryProjectionFixture(t, memberships)
			db := database.GetDB()
			meter := &summaryProjectionSQL{Interface: db.Logger}
			db.Logger = meter
			server := newSummaryProjectionHTTPServer(t)
			if samples > 1 {
				logSummaryProjectionPlans(t, inbounds)
			}
			routes := []string{"list/slim", "summary"}
			for _, mode := range []string{"cold", "warm"} {
				results := make([][]summaryProjectionHTTPSample, len(routes))
				if mode == "warm" {
					for _, route := range routes {
						measureSummaryProjectionHTTP(t, server, meter, route, memberships, true)
					}
				}
				for i := range samples {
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
						results[j] = append(results[j], measureSummaryProjectionHTTP(t, server, meter, routes[j], memberships, i == 0))
					}
				}
				for i, result := range results {
					reportSummaryProjectionHTTP(t, db.Name(), mode, routes[i], memberships, result)
				}
				if got, baseline := results[1][0].decoded, results[0][0].decoded; got*10 >= baseline {
					t.Fatalf("summary decoded bytes=%d, want at least 90%% reduction from %d", got, baseline)
				}
			}
		})
	}
}

func logSummaryProjectionPlans(t *testing.T, inbounds []model.Inbound) {
	t.Helper()
	db := database.GetDB()
	prefix := "EXPLAIN QUERY PLAN "
	if db.Name() == database.DialectPostgres {
		prefix = "EXPLAIN (ANALYZE, BUFFERS) "
		if err := db.Exec("ANALYZE").Error; err != nil {
			t.Fatal(err)
		}
	}
	var ids []int
	for _, row := range inbounds {
		ids = append(ids, row.Id)
	}
	for _, query := range []struct {
		name string
		sql  string
		args []any
	}{
		{"owned inbounds", "SELECT id, snapshot_revision FROM inbounds WHERE user_id = ? ORDER BY id", []any{1}},
		{"owner traffic", "SELECT inbound_id, email, up, down, total, expiry_time FROM client_traffics WHERE inbound_id IN ? ORDER BY id", []any{ids}},
		{"sibling identities", "SELECT ci.inbound_id, c.email FROM client_inbounds ci JOIN clients c ON c.id = ci.client_id WHERE ci.inbound_id IN ? ORDER BY ci.inbound_id, c.id", []any{ids}},
	} {
		rows, err := db.Raw(prefix+query.sql, query.args...).Rows()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var plan string
			if db.Name() == database.DialectPostgres {
				err = rows.Scan(&plan)
			} else {
				var id, parent, unused int
				err = rows.Scan(&id, &parent, &unused, &plan)
			}
			if err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			t.Logf("%s plan: %s", query.name, plan)
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		if err = rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func seedSummaryProjectionFixture(t *testing.T, memberships int) []model.Inbound {
	t.Helper()
	db := database.GetDB()
	const inboundCount, membershipsPerClient = 20, 5
	const groups = inboundCount / membershipsPerClient
	records := make([]model.ClientRecord, memberships/membershipsPerClient)
	var byGroup [groups][]model.Client
	for i := range records {
		email := fmt.Sprintf("fixture-%06d@example.test", i)
		uuid := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		records[i] = model.ClientRecord{Email: email, UUID: uuid, Enable: true}
		byGroup[i%groups] = append(byGroup[i%groups], model.Client{Email: email, ID: uuid, Enable: true, Comment: "scale fixture"})
	}
	if err := db.CreateInBatches(&records, 100).Error; err != nil {
		t.Fatal(err)
	}
	rows := make([]model.Inbound, inboundCount)
	for i := range rows {
		settings, err := json.Marshal(map[string]any{"clients": byGroup[i/membershipsPerClient], "decryption": "none"})
		if err != nil {
			t.Fatal(err)
		}
		rows[i] = model.Inbound{
			UserId: 1, Tag: fmt.Sprintf("scale-%d", i), Remark: fmt.Sprintf("Scale %d", i), Port: 20000 + i,
			Enable: true, Protocol: model.VLESS, Settings: string(settings), StreamSettings: `{"network":"tcp","security":"none"}`,
		}
	}
	rows[0].Enable = false
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	links := make([]model.ClientInbound, 0, memberships)
	stats := make([]xray.ClientTraffic, 0, len(records))
	for i, record := range records {
		start := i % groups * membershipsPerClient
		for _, row := range rows[start : start+membershipsPerClient] {
			links = append(links, model.ClientInbound{ClientId: record.Id, InboundId: row.Id})
		}
		stats = append(stats, xray.ClientTraffic{InboundId: rows[start].Id, Email: record.Email, Enable: true, Up: 1234, Down: 6789})
	}
	if err := db.CreateInBatches(links, 200).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInBatches(stats, 200).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func newSummaryProjectionHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	token := model.ApiToken{
		Name: "summary HTTP fixture", Token: crypto.HashTokenSHA256(summaryProjectionToken), Scope: model.ApiScopeAdmin, Enabled: true,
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

func measureSummaryProjectionHTTP(t *testing.T, server *httptest.Server, meter *summaryProjectionSQL, route string, memberships int, verify bool) summaryProjectionHTTPSample {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/panel/api/inbounds/"+route, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+summaryProjectionToken)
	request.Header.Set("Accept-Encoding", "gzip")
	before, previousRows := meter.count.Load(), meter.rows.Load()
	var beforeMemory, afterMemory runtime.MemStats
	runtime.ReadMemStats(&beforeMemory)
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
	runtime.ReadMemStats(&afterMemory)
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
	if verify {
		verifySummaryProjectionHTTP(t, route, decoded, memberships)
	}
	return summaryProjectionHTTPSample{
		decoded: len(decoded), wire: len(wire), request: elapsed, ttfb: ttfb, queries: meter.count.Load() - before, rows: meter.rows.Load() - previousRows,
		allocBytes: afterMemory.TotalAlloc - beforeMemory.TotalAlloc,
	}
}

func verifySummaryProjectionHTTP(t *testing.T, route string, raw []byte, memberships int) {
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
	if err := json.Unmarshal(raw, &response); err != nil || len(response.Obj) != 20 {
		t.Fatalf("decode %s: rows=%d error=%v", route, len(response.Obj), err)
	}
	count := 0
	for _, row := range response.Obj {
		if route == "summary" {
			count += row.Counts.Total
			if row.Enable && (row.Online != nil || row.Counts.Active != row.Counts.Total) {
				t.Fatalf("active/unknown summary mismatch for %d", row.ID)
			}
			if !row.Enable && (row.Online == nil || *row.Online != 0 || row.Counts.Disabled != row.Counts.Total) {
				t.Fatalf("disabled summary mismatch for %d", row.ID)
			}
		} else {
			count += len(row.ClientStats)
		}
	}
	if count != memberships {
		t.Fatalf("%s counted %d of %d memberships", route, count, memberships)
	}
}

func reportSummaryProjectionHTTP(t *testing.T, engine, mode, route string, memberships int, result []summaryProjectionHTTPSample) {
	t.Helper()
	requests, ttfbs := make([]time.Duration, len(result)), make([]time.Duration, len(result))
	allocated := make([]uint64, len(result))
	for i, sample := range result {
		requests[i], ttfbs[i], allocated[i] = sample.request, sample.ttfb, sample.allocBytes
	}
	slices.Sort(requests)
	slices.Sort(ttfbs)
	slices.Sort(allocated)
	t.Logf("summary-ab engine=%s members=%d mode=%s route=%s samples=%d errors=0 decoded=%d gzip=%d sql=%d sql_rows=%d alloc_bytes_p50=%d http_ms=%.2f/%.2f/%.2f ttfb_ms=%.2f/%.2f/%.2f",
		engine, memberships, mode, route, len(result), result[0].decoded, result[0].wire, result[0].queries, result[0].rows, allocated[len(allocated)/2],
		summaryProjectionPercentileMS(requests, 50), summaryProjectionPercentileMS(requests, 95), summaryProjectionPercentileMS(requests, 99),
		summaryProjectionPercentileMS(ttfbs, 50), summaryProjectionPercentileMS(ttfbs, 95), summaryProjectionPercentileMS(ttfbs, 99))
}

func summaryProjectionPercentileMS(values []time.Duration, percent int) float64 {
	return float64(values[(len(values)*percent+99)/100-1].Microseconds()) / 1000
}
