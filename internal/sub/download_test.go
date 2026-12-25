package sub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func renderDownload(t *testing.T, srv *Server, ctx context.Context, subID, format, publicOrigin string) (string, error) {
	t.Helper()
	host, err := parseDownloadOriginHost(publicOrigin)
	if err != nil {
		return "", err
	}
	return srv.RenderSubscriptionDownload(ctx, subID, format, SubscriptionDownloadTarget{RequestHost: host})
}

func upsertSubSetting(t *testing.T, key, value string) {
	t.Helper()
	var row model.Setting
	if err := database.GetDB().Where("key = ?", key).
		Assign(model.Setting{Value: value}).
		FirstOrCreate(&row, model.Setting{Key: key}).Error; err != nil {
		t.Fatalf("upsert setting %s=%q: %v", key, value, err)
	}
}

func startTestSubServer(t *testing.T, overrides map[string]string) (*Server, int) {
	t.Helper()
	port := freeLoopbackPort(t)
	settings := map[string]string{
		"subEnable":      "true",
		"subListen":      "127.0.0.1",
		"subPort":        strconv.Itoa(port),
		"subPath":        "/sub/",
		"subJsonEnable":  "true",
		"subJsonPath":    "/json/",
		"subClashEnable": "true",
		"subClashPath":   "/clash/",
		"subEncrypt":     "false",
		"subDomain":      "",
		"subCertFile":    "",
		"subKeyFile":     "",
	}
	for k, v := range overrides {
		settings[k] = v
	}
	for k, v := range settings {
		upsertSubSetting(t, k, v)
	}
	service.InvalidateSettingsCache()

	srv := NewServer()
	if err := srv.Start(); err != nil {
		t.Fatalf("start sub server: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop() })
	return srv, port
}

func seedDownloadClient(t *testing.T, subID, email string, hwidLimit int) {
	t.Helper()
	tag := strings.TrimSuffix(email, "@e")
	ib := seedSubInbound(t, subID, tag, 44301, 0, `{"network":"tcp","security":"none"}`)
	if err := database.GetDB().Model(ib).Update("listen", "").Error; err != nil {
		t.Fatalf("clear listen: %v", err)
	}
	if err := database.GetDB().Create(&xray.ClientTraffic{
		InboundId: ib.Id,
		Enable:    true,
		Email:     tag + "@e",
	}).Error; err != nil {
		t.Fatalf("create traffic row: %v", err)
	}
	if hwidLimit > 0 {
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("sub_id = ?", subID).
			Update("limit_hwid", hwidLimit).Error; err != nil {
			t.Fatalf("set limit_hwid: %v", err)
		}
	}
}

func TestServerRenderSubscriptionDownload_DefaultAndFormats(t *testing.T) {
	for _, encrypt := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypt=%t", encrypt), func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			seedDownloadClient(t, "sub-dl-1", "dl1@e", 0)
			srv, _ := startTestSubServer(t, map[string]string{
				"subEncrypt": strconv.FormatBool(encrypt),
			})

			stdBody, err := renderDownload(t, srv, t.Context(), "sub-dl-1", "standard", "http://panel.example.test:2096")
			if err != nil {
				t.Fatalf("standard download: %v", err)
			}
			decoded := stdBody
			if encrypt {
				raw, decErr := base64.StdEncoding.DecodeString(stdBody)
				if decErr != nil {
					t.Fatalf("standard base64 decode: %v", decErr)
				}
				decoded = string(raw)
			}
			if !strings.Contains(decoded, "vless://") || !strings.Contains(decoded, "@panel.example.test:44301") {
				t.Fatalf("unexpected standard body: %q", decoded)
			}

			jsonBody, err := renderDownload(t, srv, t.Context(), "sub-dl-1", "json", "http://panel.example.test:2096")
			if err != nil {
				t.Fatalf("json download: %v", err)
			}
			var parsed any
			if err := json.Unmarshal([]byte(jsonBody), &parsed); err != nil {
				t.Fatalf("invalid json body: %v", err)
			}
			if !strings.Contains(jsonBody, "panel.example.test") {
				t.Fatalf("json body missing panel host: %s", jsonBody)
			}

			clashBody, err := renderDownload(t, srv, t.Context(), "sub-dl-1", "clash", "http://panel.example.test:2096")
			if err != nil {
				t.Fatalf("clash download: %v", err)
			}
			if !strings.Contains(clashBody, "proxies:") || !strings.Contains(clashBody, "panel.example.test") {
				t.Fatalf("unexpected clash body: %s", clashBody)
			}
		})
	}
}

func TestServerRenderSubscriptionDownload_PublicOriginAndSubDomain(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-origin-1", "origin1@e", 0)
	srv, port := startTestSubServer(t, map[string]string{
		"subDomain":   "backend.internal.test",
		"subURI":      "https://public-sub.example.test:8443/prefix/sub/",
		"subJsonURI":  "https://public-json.example.test:9443/prefix/json/",
		"subClashURI": "https://[2001:db8::1]:8443/prefix/clash/",
	})

	// Public listener still enforces DomainValidatorMiddleware for subDomain.
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/sub/sub-origin-1", port), nil)
	req.Host = "public-sub.example.test:8443"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("public listener check: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("public listener status = %d, want 403 for mismatched subDomain", resp.StatusCode)
	}

	// Explicit per-format URIs keep their last-resort advertised host exception without dialing.
	stdBody, err := srv.RenderSubscriptionDownload(t.Context(), "sub-origin-1", "standard", SubscriptionDownloadTarget{
		ConfiguredURI: "https://public-sub.example.test:8443/prefix/sub/",
		RequestHost:   "panel.example.test",
	})
	if err != nil || !strings.Contains(stdBody, "@public-sub.example.test:44301") {
		t.Fatalf("standard origin render = (%q, %v)", stdBody, err)
	}
	jsonBody, err := srv.RenderSubscriptionDownload(t.Context(), "sub-origin-1", "json", SubscriptionDownloadTarget{
		ConfiguredURI: "https://public-json.example.test:9443/prefix/json/",
		RequestHost:   "panel.example.test",
	})
	if err != nil || !strings.Contains(jsonBody, "public-json.example.test") {
		t.Fatalf("json origin render = (%q, %v)", jsonBody, err)
	}
	clashBody, err := srv.RenderSubscriptionDownload(t.Context(), "sub-origin-1", "clash", SubscriptionDownloadTarget{
		ConfiguredURI: "https://[2001:db8::1]:8443/prefix/clash/",
		RequestHost:   "panel.example.test",
	})
	if err != nil || !strings.Contains(clashBody, "2001:db8::1") {
		t.Fatalf("ipv6 clash origin render = (%q, %v)", clashBody, err)
	}
	stdIPv6, err := srv.RenderSubscriptionDownload(t.Context(), "sub-origin-1", "standard", SubscriptionDownloadTarget{
		ConfiguredURI: "https://[2001:db8::1]:8443/prefix/sub/",
		RequestHost:   "panel.example.test",
	})
	if err != nil || !strings.Contains(stdIPv6, "@[2001:db8::1]:44301") {
		t.Fatalf("ipv6 standard origin render = (%q, %v)", stdIPv6, err)
	}
}

func TestServerRenderSubscriptionDownload_ExplicitStandardIgnoresAutoDetect(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-auto-1", "auto1@e", 0)
	srv, _ := startTestSubServer(t, map[string]string{
		"subJsonAutoDetect":      "true",
		"subJsonUserAgentRegex":  ".*",
		"subClashAutoDetect":     "true",
		"subClashUserAgentRegex": ".*",
	})

	stdBody, err := renderDownload(t, srv, t.Context(), "sub-auto-1", "standard", "https://sub.example.test/sub/")
	if err != nil {
		t.Fatalf("standard download with catch-all auto-detect: %v", err)
	}
	if !strings.HasPrefix(stdBody, "vless://") || strings.Contains(stdBody, "proxies:") {
		t.Fatalf("standard download was hijacked by auto-detect: %q", stdBody)
	}
	jsonBody, err := renderDownload(t, srv, t.Context(), "sub-auto-1", "json", "https://sub.example.test/json/")
	if err != nil || !strings.Contains(jsonBody, `"outbounds"`) {
		t.Fatalf("json download = (%q, %v)", jsonBody, err)
	}
	clashBody, err := renderDownload(t, srv, t.Context(), "sub-auto-1", "clash", "https://sub.example.test/clash/")
	if err != nil || !strings.Contains(clashBody, "proxies:") {
		t.Fatalf("clash download = (%q, %v)", clashBody, err)
	}
}

func TestServerRenderSubscriptionDownload_LifecycleAndStaleSettings(t *testing.T) {
	t.Run("disabled json and clash formats", func(t *testing.T) {
		dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
		seedDownloadClient(t, "sub-fmt-1", "fmt1@e", 0)
		srv, _ := startTestSubServer(t, map[string]string{
			"subJsonEnable":  "false",
			"subClashEnable": "false",
		})
		if _, err := renderDownload(t, srv, t.Context(), "sub-fmt-1", "json", "http://panel.example.test:2096"); !errors.Is(err, ErrSubscriptionJSONDisabled) {
			t.Fatalf("disabled json err = %v, want ErrSubscriptionJSONDisabled", err)
		}
		if _, err := renderDownload(t, srv, t.Context(), "sub-fmt-1", "clash", "http://panel.example.test:2096"); !errors.Is(err, ErrSubscriptionClashDisabled) {
			t.Fatalf("disabled clash err = %v, want ErrSubscriptionClashDisabled", err)
		}
	})

	t.Run("disabled not started stopped and canceled", func(t *testing.T) {
		dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
		seedDownloadClient(t, "sub-life-1", "life1@e", 0)
		unstarted := NewServer()
		t.Cleanup(func() { _ = unstarted.Stop() })
		if _, err := renderDownload(t, unstarted, t.Context(), "sub-life-1", "standard", "http://panel.example.test:2096"); !errors.Is(err, ErrSubscriptionUnavailable) {
			t.Fatalf("unstarted server err = %v, want ErrSubscriptionUnavailable", err)
		}

		disabledSrv, _ := startTestSubServer(t, map[string]string{"subEnable": "false"})
		if _, err := renderDownload(t, disabledSrv, t.Context(), "sub-life-1", "standard", "http://panel.example.test:2096"); !errors.Is(err, ErrSubscriptionUnavailable) {
			t.Fatalf("disabled server err = %v, want ErrSubscriptionUnavailable", err)
		}

		srv, _ := startTestSubServer(t, nil)
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := renderDownload(t, srv, canceledCtx, "sub-life-1", "standard", "http://panel.example.test:2096"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
		}

		if err := srv.Stop(); err != nil {
			t.Fatalf("stop server: %v", err)
		}
		if _, err := renderDownload(t, srv, t.Context(), "sub-life-1", "standard", "http://panel.example.test:2096"); !errors.Is(err, ErrSubscriptionUnavailable) {
			t.Fatalf("stopped server err = %v, want ErrSubscriptionUnavailable", err)
		}
	})

	t.Run("settings changed before restart never dial unrelated listener", func(t *testing.T) {
		dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
		seedDownloadClient(t, "sub-stale-1", "stale1@e", 0)
		srv, _ := startTestSubServer(t, nil)

		var unrelatedHits atomic.Int32
		unrelated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			unrelatedHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(unrelated.Close)
		parsed, _ := url.Parse(unrelated.URL)
		_, newPort, _ := net.SplitHostPort(parsed.Host)

		upsertSubSetting(t, "subPort", newPort)
		upsertSubSetting(t, "subPath", "/reconfigured/")
		service.InvalidateSettingsCache()

		body, err := renderDownload(t, srv, t.Context(), "sub-stale-1", "standard", "https://sub.example.test/sub/")
		if err != nil || !strings.Contains(body, "vless://") {
			t.Fatalf("render after unapplied settings change = (%q, %v)", body, err)
		}
		if unrelatedHits.Load() != 0 {
			t.Fatalf("download contacted unrelated listener %d times", unrelatedHits.Load())
		}
	})
}

func TestServerRenderSubscriptionDownload_HwidPolicy(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-hwid-off", "hwidoff@e", 0)
	seedDownloadClient(t, "sub-hwid-on", "hwidon@e", 1)
	srv, _ := startTestSubServer(t, nil)

	// HWID disabled: succeeds and registers zero devices.
	body, err := renderDownload(t, srv, t.Context(), "sub-hwid-off", "standard", "https://sub.example.test/sub/")
	if err != nil || !strings.Contains(body, "vless://") {
		t.Fatalf("hwid disabled download = (%q, %v)", body, err)
	}
	var count int64
	if err := database.GetDB().Model(&model.ClientHwid{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("hwid disabled registered rows=%d err=%v, want 0", count, err)
	}

	// HWID enabled without device identity: fails clearly without dummy replacement or registration.
	body, err = renderDownload(t, srv, t.Context(), "sub-hwid-on", "standard", "https://sub.example.test/sub/")
	if err == nil || body != "" {
		t.Fatalf("hwid enabled download = (%q, %v), want error and empty body", body, err)
	}
	if !strings.Contains(err.Error(), "HWID") {
		t.Fatalf("hwid error = %q, want HWID explanation", err.Error())
	}
	if err := database.GetDB().Model(&model.ClientHwid{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("hwid enabled registered rows=%d err=%v, want 0", count, err)
	}

	// Verify explicit error mapping for every HWID denial reason.
	for _, tc := range []struct {
		name   string
		result service.HwidGateResult
		want   string
	}{
		{name: "blocked", result: service.HwidGateResult{Blocked: true}, want: "blocked"},
		{name: "not_supported", result: service.HwidGateResult{NotSupported: true}, want: "HWID"},
		{name: "max_devices", result: service.HwidGateResult{MaxDevicesReached: true}, want: "limit"},
		{name: "limit_reached", result: service.HwidGateResult{LimitReached: true}, want: "limit"},
		{name: "fallback", result: service.HwidGateResult{}, want: "denied"},
	} {
		got := hwidDownloadError(tc.result)
		if got == nil || !strings.Contains(got.Error(), tc.want) {
			t.Fatalf("hwidDownloadError(%s) = %v, want substring %q", tc.name, got, tc.want)
		}
	}
}

func TestServerRenderSubscriptionDownload_DoesNotRecordFetchOrConsumeRateLimit(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-acct-1", "acct1@e", 0)
	srv, port := startTestSubServer(t, map[string]string{
		"subRateLimitEnable": "true",
		"subRateLimit":       "1",
	})

	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)

	for _, format := range []string{"standard", "json", "clash"} {
		body, err := renderDownload(t, srv, t.Context(), "sub-acct-1", format, "http://panel.example.test:2096")
		if err != nil || body == "" {
			t.Fatalf("panel download %s = (%q, %v)", format, body, err)
		}
	}
	service.StopTrafficWriter()

	var traffic xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", "acct1@e").First(&traffic).Error; err != nil {
		t.Fatalf("load traffic: %v", err)
	}
	if traffic.LastSubFetch != 0 {
		t.Fatalf("panel download mutated LastSubFetch = %d, want 0", traffic.LastSubFetch)
	}

	// Public fetch still gets its full rate-limit bucket (first 200, second 429) and records fetch.
	service.StartTrafficWriter()
	resp1, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/sub/sub-acct-1", port))
	if err != nil {
		t.Fatalf("first public sub GET: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first public sub GET = %d, want 200 (panel download consumed rate limit)", resp1.StatusCode)
	}
	resp2, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/sub/sub-acct-1", port))
	if err != nil {
		t.Fatalf("second public sub GET: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second public sub GET = %d, want 429", resp2.StatusCode)
	}
	service.StopTrafficWriter()

	if err := database.GetDB().Where("email = ?", "acct1@e").First(&traffic).Error; err != nil {
		t.Fatalf("reload traffic: %v", err)
	}
	if traffic.LastSubFetch == 0 {
		t.Fatal("public sub GET did not record LastSubFetch")
	}
}

func TestServerRenderSubscriptionDownload_SizeBoundary(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-size-1", "size1@e", 0)
	srv, _ := startTestSubServer(t, nil)

	exactBody, err := renderDownload(t, srv, t.Context(), "sub-size-1", "standard", "https://sub.example.test/sub/")
	if err != nil {
		t.Fatalf("baseline render: %v", err)
	}
	n := len(exactBody)
	if n == 0 {
		t.Fatal("empty baseline render")
	}

	// Exact boundary succeeds; one byte over fails closed with empty content.
	srv.mu.Lock()
	srv.sub.maxDownloadBytes = n
	srv.mu.Unlock()
	got, err := renderDownload(t, srv, t.Context(), "sub-size-1", "standard", "https://sub.example.test/sub/")
	if err != nil || got != exactBody {
		t.Fatalf("exact boundary render = (len=%d, %v), want len=%d", len(got), err, n)
	}

	srv.mu.Lock()
	srv.sub.maxDownloadBytes = n - 1
	srv.mu.Unlock()
	got, err = renderDownload(t, srv, t.Context(), "sub-size-1", "standard", "https://sub.example.test/sub/")
	if err == nil || got != "" || !errors.Is(err, ErrSubscriptionPayloadTooLarge) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("over-boundary render = (len=%d, %v), want fail-closed error", len(got), err)
	}
}

func TestServerRenderSubscriptionDownload_ConcurrentStopRace(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedDownloadClient(t, "sub-race-1", "race1@e", 0)
	srv, _ := startTestSubServer(t, nil)

	var wg sync.WaitGroup
	formats := []string{"standard", "json", "clash"}
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 25 {
				format := formats[(id+j)%len(formats)]
				body, err := renderDownload(t, srv, t.Context(), "sub-race-1", format, "https://sub.example.test/sub/")
				if err == nil && body == "" {
					t.Errorf("worker %d iter %d got empty body with nil error", id, j)
				}
				if err != nil && !errors.Is(err, ErrSubscriptionUnavailable) && !errors.Is(err, context.Canceled) {
					t.Errorf("worker %d iter %d unexpected err: %v", id, j, err)
				}
			}
		}(i)
	}
	if err := srv.Stop(); err != nil {
		t.Fatalf("concurrent stop: %v", err)
	}
	wg.Wait()
}
