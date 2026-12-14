package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func adGuardServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	old := adGuardClient.Transport
	adGuardClient.Transport = server.Client().Transport
	t.Cleanup(func() { adGuardClient.Transport = old })
	return server.URL
}

func TestAdGuardRefreshKeepsLastGoodDatabase(t *testing.T) {
	var body atomic.Value
	body.Store("||ads.example^")
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, body.Load())
	}) + "/list?key=private"
	update := func(wantChanged bool, wantErr string) string {
		t.Helper()
		changed, err := updateAdGuardList(t.Context(), source, true)
		if changed != wantChanged || (wantErr == "" && err != nil) || (wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr))) {
			t.Fatalf("changed=%t err=%v, want %t %q", changed, err, wantChanged, wantErr)
		}
		token, err := adGuardToken(source)
		if err != nil || !strings.HasPrefix(token, "ext:") || strings.Contains(token, "private") {
			t.Fatalf("unusable token %q: %v", token, err)
		}
		return token
	}
	initial := update(true, "")
	body.Store("! update\n||ads.example^")
	if update(false, "") != initial {
		t.Fatal("comment caused a reload")
	}
	body.Store("||ads.example^\n||other.example^$third-party")
	if update(false, "") != initial {
		t.Fatal("statistics-only change caused a reload")
	}
	raw := fmt.Sprintf(`{"adGuardLists":[%q]}`, source)
	stats := AdGuardImportStats(raw)[source]
	if stats.Accepted != 1 || stats.Skipped != 1 || stats.Active != 1 {
		t.Fatalf("unexpected statistics %+v", stats)
	}
	body.Store("<html>error</html>")
	if update(false, "text filter list") != initial {
		t.Fatal("invalid update replaced last good database")
	}
	if AdGuardImportStats(raw)[source] != stats {
		t.Fatal("failed refresh replaced last good statistics")
	}
	body.Store("||tracker.example^")
	if update(true, "") == initial {
		t.Fatal("changed content did not invalidate matcher")
	}
	files, err := os.ReadDir(assetDir())
	if err != nil || len(files) != 2 || filepath.Ext(files[0].Name()) != ".dat" || files[1].Name() != files[0].Name()+".stats" {
		t.Fatalf("unexpected cache files: %v %v", files, err)
	}
	for _, metadata := range []string{"broken", fmt.Sprintf(`{"code":%q,"active":1,"accepted":1}`, stats.Code)} {
		if err := os.WriteFile(filepath.Join(assetDir(), files[1].Name()), []byte(metadata), 0o600); err != nil {
			t.Fatal(err)
		}
		if len(AdGuardImportStats(raw)) != 0 {
			t.Fatal("exposed corrupt or stale statistics")
		}
		if _, err := adGuardToken(source); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAdGuardRefusesPrivateDestinations(t *testing.T) {
	t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
	_, err := updateAdGuardList(t.Context(), "https://127.0.0.1/list?secret", true)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "private") {
		t.Fatalf("expected a redacted private address error, got %v", err)
	}
}

func TestAdGuardRejectsUnsafeDownloads(t *testing.T) {
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/insecure":
			http.Redirect(w, r, "http://example.org/a", http.StatusFound)
		case "/partial":
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprintln(w, "||partial.example^")
		default:
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	})
	for path, want := range map[string]string{"/insecure": "HTTPS", "/partial": "206", "/loop": "redirects"} {
		_, err := updateAdGuardList(t.Context(), source+path+"?secret", true)
		if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: expected %q, got %v", path, want, err)
		}
	}
}

func TestAdGuardTemplateSaveAndRuntime(t *testing.T) {
	setupSettingTestDB(t)
	var calls atomic.Int32
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/bad" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "||ads.example^")
	})
	settings := &XraySettingService{}
	const template = `{"adGuardLists":[%q],"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"blocked","protocol":"blackhole"}],"routing":{"domainStrategy":"AsIs","rules":[{"outboundTag":"direct","network":"tcp"},{"enabled":false,"outboundTag":"blocked","domain":["disabled.example"]}]}}`
	raw := fmt.Sprintf(template, source+"/list?key=private")
	if err := settings.SaveXraySetting(raw); err != nil {
		t.Fatal(err)
	}
	saved, err := settings.GetXrayConfigTemplate()
	if err != nil || !strings.Contains(saved, "key=private") || strings.Contains(saved, "ext:") {
		t.Fatalf("unexpected template %s %v", saved, err)
	}
	if err := settings.SaveXraySetting(saved); err != nil {
		t.Fatal(err)
	}
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	var routing struct {
		DomainStrategy string
		Rules          []struct {
			OutboundTag string
			Domain      []string
		}
	}
	if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
		t.Fatal(err)
	}
	if len(routing.Rules) != 3 || routing.Rules[0].OutboundTag != "api" || routing.Rules[1].OutboundTag != "blocked" || routing.Rules[2].OutboundTag != "direct" || routing.DomainStrategy != "AsIs" {
		t.Fatalf("wrong runtime precedence: %s", cfg.RouterConfig)
	}
	tokens := routing.Rules[1].Domain
	if len(tokens) != 1 || !strings.HasPrefix(tokens[0], "ext:") || len((&GeodataService{}).Validate(false, tokens)) != 0 {
		t.Fatalf("invalid runtime blocklist: %v", tokens)
	}
	if full, err := json.Marshal(cfg); err != nil || strings.Contains(string(full), "private") || calls.Load() != 1 {
		t.Fatalf("runtime leaked URL or fetched again: %s (%d calls) %v", full, calls.Load(), err)
	}
	if err := settings.SaveXraySetting(fmt.Sprintf(template, source+"/bad")); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("failed initial import: %v", err)
	}
	if got, err := settings.GetXrayConfigTemplate(); err != nil || got != saved {
		t.Fatalf("failed import changed template: %s %v", got, err)
	}
	if err := settings.SaveXraySetting(`{"routing":{"rules":[]}}`); err != nil {
		t.Fatal(err)
	}
	cfg, err = (&XrayService{}).GetXrayConfig()
	if err != nil || strings.Contains(string(cfg.RouterConfig), "ext:") {
		t.Fatalf("deleted blocklist remained active: %v %v", cfg, err)
	}
}

func TestAdGuardMissingAssetDoesNotBlockRoutingEdits(t *testing.T) {
	setupSettingTestDB(t)
	var calls atomic.Int32
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	raw := fmt.Sprintf(`{"adGuardLists":[%q],"outbounds":[{"tag":"blocked","protocol":"blackhole"}],"routing":{"rules":[{"inboundTag":["old"],"outboundTag":"blocked"}]}}`, source)
	seedXrayTemplate(t, fmt.Sprintf(`{"xraySetting":%s}`, raw))
	s := &XraySettingService{}
	if err := s.SaveXraySetting(strings.Replace(raw, source, source+"#fragment", 1)); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.PropagateInboundTagRename("old", "renamed"); err != nil || !changed {
		t.Fatalf("rename: changed=%t err=%v", changed, err)
	}
	if changed, err := s.RemoveInboundTagReferences("renamed"); err != nil || !changed {
		t.Fatalf("delete: changed=%t err=%v", changed, err)
	}
	saved, err := s.GetXrayConfigTemplate()
	if err != nil || !strings.Contains(saved, source) || len(routingRulesFromTemplate(t, saved)) != 1 || calls.Load() != 0 {
		t.Fatalf("expected only API routing and no downloads, got %s (%d calls): %v", saved, calls.Load(), err)
	}
}

func TestAdGuardCleansOnlyUnreferencedAssets(t *testing.T) {
	setupSettingTestDB(t)
	server := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "||ads.example^")
	})
	s := &XraySettingService{}
	save := func(paths ...string) error {
		urls := make([]string, len(paths))
		for i, path := range paths {
			urls[i] = server + path
		}
		data, err := json.Marshal(urls)
		if err != nil {
			t.Fatal(err)
		}
		return s.SaveXraySetting(fmt.Sprintf(`{"adGuardLists":%s,"outbounds":[{"tag":"blocked","protocol":"blackhole"}]}`, data))
	}
	check := func(path string, present bool) {
		t.Helper()
		for _, suffix := range []string{"", ".stats"} {
			_, err := os.Stat(filepath.Join(assetDir(), adGuardFile(server+path)+suffix))
			if (present && err != nil) || (!present && !errors.Is(err, os.ErrNotExist)) {
				t.Errorf("%s%s: want present=%t, stat: %v", path, suffix, present, err)
			}
		}
	}
	if err := save("/list?v=1", "/keep"); err != nil {
		t.Fatal(err)
	}
	if err := save("/partial", "/bad"); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected failed second import: %v", err)
	}
	check("/partial", false)
	check("/list?v=1", true)
	if err := save("/keep", "/list?v=2"); err != nil {
		t.Fatal(err)
	}
	check("/list?v=1", false)
	check("/list?v=2", true)
	check("/keep", true)
	if err := save(); err != nil {
		t.Fatal(err)
	}
	check("/list?v=2", false)
	check("/keep", false)
}

func TestAdGuardRefreshCannotRestoreRemovedList(t *testing.T) {
	setupSettingTestDB(t)
	previous := isNeedXrayReconcile.Load()
	t.Cleanup(func() { isNeedXrayReconcile.Store(previous) })
	started, resume := make(chan struct{}), make(chan struct{})
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-resume
		fmt.Fprintln(w, "||ads.example^")
	})
	seedXrayTemplate(t, fmt.Sprintf(`{"adGuardLists":[%q],"outbounds":[{"tag":"blocked","protocol":"blackhole"}]}`, source))
	done := make(chan error, 1)
	go func() { done <- (&XrayService{}).RefreshAdGuardLists(t.Context(), true) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("refresh stopped before download: %v", err)
	}
	err := (&XraySettingService{}).SaveXraySetting(`{"routing":{"rules":[]}}`)
	close(resume)
	if err := errors.Join(err, <-done); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(assetDir()); err != nil || len(files) != 0 {
		t.Fatalf("refresh left orphaned assets: %v %v", files, err)
	}
}

func TestAdGuardTemplateValidation(t *testing.T) {
	for _, tc := range []struct{ urls, protocol, want string }{
		{`["http://example.org"]`, "blackhole", "HTTPS"},
		{`["https://a:b@example.org"]`, "blackhole", "credentials"},
		{`["https://example.org","https://example.org#fragment"]`, "blackhole", "duplicate"},
		{`["https://example.org"]`, "freedom", "blackhole"},
	} {
		raw := fmt.Sprintf(`{"adGuardLists":%s,"outbounds":[{"tag":"blocked","protocol":%q}]}`, tc.urls, tc.protocol)
		if err := (&XraySettingService{}).CheckXrayConfig(raw); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected %q, got %v", raw, tc.want, err)
		}
	}
}

func TestAdGuardRefreshRecoversMissingAssetsAndIsolatesFailures(t *testing.T) {
	setupSettingTestDB(t)
	previous := isNeedXrayReconcile.Swap(false)
	t.Cleanup(func() { isNeedXrayReconcile.Store(previous) })
	var changed atomic.Bool
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		if changed.Load() {
			if r.URL.Path == "/first" {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintln(w, "||updated.example^")
			return
		}
		fmt.Fprintln(w, "||initial.example^")
	})
	s := &XrayService{}
	template := fmt.Sprintf(`{"adGuardLists":[%q,%q],"outbounds":[{"tag":"blocked","protocol":"blackhole"}],"routing":{"rules":[{"inboundTag":["api"],"outboundTag":"api"}]}}`, source+"/first", source+"/second")
	if err := s.settingService.saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshAdGuardLists(t.Context(), false); err != nil || !isNeedXrayReconcile.Swap(false) {
		t.Fatalf("missing lists not recovered: %v", err)
	}
	first, err := adGuardToken(source + "/first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := adGuardToken(source + "/second")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshAdGuardLists(t.Context(), true); err != nil || isNeedXrayReconcile.Load() {
		t.Fatalf("unchanged lists requested reload: %v", err)
	}
	changed.Store(true)
	if err := s.RefreshAdGuardLists(t.Context(), true); err == nil || !strings.Contains(err.Error(), "503") || !isNeedXrayReconcile.Load() {
		t.Fatalf("expected partial refresh and reload: %v", err)
	}
	cfg, err := s.GetXrayConfig()
	if err != nil || !strings.Contains(string(cfg.RouterConfig), first) || strings.Contains(string(cfg.RouterConfig), second) {
		t.Fatalf("wrong lists after partial refresh: %v %v", cfg, err)
	}
}

func TestAdGuardRefreshRealXray(t *testing.T) {
	if os.Getenv("XRAY_E2E_BINARY") == "" {
		t.Skip("set XRAY_E2E_BINARY to verify live blocklist refresh")
	}
	setupSettingTestDB(t)
	previous := isNeedXrayReconcile.Swap(false)
	t.Cleanup(func() { isNeedXrayReconcile.Store(previous) })
	var body atomic.Value
	body.Store(`||one.example^
@@||safe.one.example^
exact.example
||ad*.example^
/^track[0-9]+\.example$/
||priority.example^$important
@@||priority.example^
||disabled.example^
||disabled.example^$badfilter`)
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, body.Load()) })
	_, port := startBalancerTestXray(t, balancerTestConfig{outbounds: allBalancerTestOutbounds})
	api := &xray.XrayAPI{}
	if err := api.Init(port); err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	raw := fmt.Sprintf(`{"adGuardLists":[%q],"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"blocked","protocol":"blackhole"}],"routing":{"rules":[{"domain":["domain:safe.one.example"],"outboundTag":"proxy-a"},{"network":"tcp","outboundTag":"direct"}]}}`, source)
	if err := (&XraySettingService{}).SaveXraySetting(raw); err != nil {
		t.Fatal(err)
	}
	s := &XrayService{}
	check := func(want map[string]string) {
		t.Helper()
		cfg, err := s.GetXrayConfig()
		if err != nil {
			t.Fatal(err)
		}
		if err := api.ApplyRoutingConfig(cfg.RouterConfig); err != nil {
			t.Fatal(err)
		}
		for host, tag := range want {
			result, err := api.TestRoute(xray.RouteTestRequest{Domain: host, Port: 443, Network: "tcp"})
			if err != nil || result.OutboundTag != tag {
				t.Fatalf("route %s: got %+v %v, want %s", host, result, err, tag)
			}
		}
	}
	check(map[string]string{
		"sub.one.example": "blocked", "exact.example": "blocked", "sub.exact.example": "direct",
		"safe.one.example": "proxy-a", "sub.safe.one.example": "proxy-a",
		"ads.example": "blocked", "track42.example": "blocked",
		"priority.example": "blocked", "disabled.example": "direct",
	})
	body.Store("||two.example^")
	if err := s.RefreshAdGuardLists(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	check(map[string]string{"sub.one.example": "direct", "two.example": "blocked"})
}

func TestAdGuardCachedSaveBypassesSlowRefresh(t *testing.T) {
	setupSettingTestDB(t)
	started := make(chan struct{})
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(started)
			<-r.Context().Done()
			return
		}
		fmt.Fprintln(w, "||cached.example^")
	})
	settings := &XraySettingService{}
	raw := fmt.Sprintf(`{"adGuardLists":[%q],"outbounds":[{"tag":"blocked","protocol":"blackhole"}]}`, source)
	if err := settings.SaveXraySetting(raw); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = updateAdGuardList(ctx, source+"/slow", true)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh never started")
	}
	saveCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	saved := make(chan error, 1)
	go func() { saved <- settings.SaveXraySettingContext(saveCtx, raw) }()
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal(err)
		}
	case <-saveCtx.Done():
		cancel()
		<-saved
		t.Fatal("cached save blocked by network refresh")
	}
	stop()
	if _, err := updateAdGuardList(saveCtx, source+"/missing", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued import did not respect cancellation: %v", err)
	}
}
