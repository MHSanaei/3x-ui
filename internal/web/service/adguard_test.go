package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray/geodata"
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
	setupSettingTestDB(t)
	var body atomic.Value
	body.Store("||ads.example^")
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, body.Load())
	}) + "/list?key=private"
	seedXrayTemplate(t, fmt.Sprintf(`{"adGuardLists":[%q]}`, source))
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
	if len(tokens) != 1 || !strings.HasPrefix(tokens[0], "ext:") {
		t.Fatalf("invalid runtime blocklist: %v", tokens)
	}
	ref, err := geodata.ParseReference(tokens[0], geodata.KindSite)
	if err != nil || ref.File != adGuardFile(source+"/list?key=private") {
		t.Fatalf("invalid runtime reference: %+v %v", ref, err)
	}
	if category, err := assetStore().Lookup(ref.File, ref.Code); err != nil || category.Entries != 1 {
		t.Fatalf("runtime category: %+v %v", category, err)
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

func TestAdGuardInitialImportDoesNotBlockRenameOrOverwriteIt(t *testing.T) {
	setupSettingTestDB(t)
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var calls atomic.Int32
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		fmt.Fprintln(w, "||ads.example^")
	})
	const base = `{"outbounds":[{"tag":"blocked","protocol":"blackhole"}],"routing":{"rules":[{"inboundTag":["old"],"outboundTag":"blocked"}]}}`
	seedXrayTemplate(t, base)
	s := &XraySettingService{}
	var wg sync.WaitGroup
	defer func() { resume(); wg.Wait() }()
	imported := make(chan error, 1)
	wg.Go(func() { imported <- s.SaveXraySetting(fmt.Sprintf(`{"adGuardLists":[%q],`, source) + base[1:]) })
	select {
	case <-started:
	case err := <-imported:
		t.Fatalf("import stopped before download: %v", err)
	}
	renamed := make(chan error, 1)
	wg.Go(func() {
		_, err := s.PropagateInboundTagRename("old", "new")
		renamed <- err
	})
	select {
	case err := <-renamed:
		if err != nil || calls.Load() != 1 {
			t.Fatalf("rename: %v, HTTP calls: %d", err, calls.Load())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("routing rename waited for initial import")
	}
	resume()
	if err := <-imported; err == nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("stale import should report a retryable conflict: %v", err)
	}
	got, err := s.GetXrayConfigTemplate()
	if err != nil || !strings.Contains(got, `"new"`) || strings.Contains(got, source) || calls.Load() != 1 {
		t.Fatalf("rename lost or downloaded lists: %s %v (%d calls)", got, err, calls.Load())
	}
	if files, err := os.ReadDir(assetDir()); err != nil || len(files) != 0 {
		t.Fatalf("conflict left staged files: %v %v", files, err)
	}
}

func TestAdGuardCanceledBatchLeavesActiveTemplateAndAssets(t *testing.T) {
	setupSettingTestDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cancel" {
			cancel()
		}
		fmt.Fprintf(w, "||%s.example^", r.URL.Path[1:])
	})
	s := &XraySettingService{}
	const template = `{"adGuardLists":[%s],"outbounds":[{"tag":"blocked","protocol":"blackhole"}]}`
	if err := s.SaveXraySetting(fmt.Sprintf(template, fmt.Sprintf(`%q`, server+"/old"))); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	old := AdGuardImportStats(before)[server+"/old"]
	batch := fmt.Sprintf(template, fmt.Sprintf(`%q,%q`, server+"/new", server+"/cancel"))
	if err := s.SaveXraySettingContext(ctx, batch); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled batch, got %v", err)
	}
	if got, err := s.GetXrayConfigTemplate(); err != nil || got != before || old.Active != 1 || AdGuardImportStats(got)[server+"/old"] != old {
		t.Fatalf("cancellation changed active list: %s %v", got, err)
	}
	if files, err := os.ReadDir(assetDir()); err != nil || len(files) != 2 {
		t.Fatalf("unexpected files after cancellation: %v %v", files, err)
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

func TestAdGuardEmptyRefreshWithdrawsOnlyGeneratedRule(t *testing.T) {
	setupSettingTestDB(t)
	previous := isNeedXrayReconcile.Swap(false)
	stopped := isManuallyStopped.Swap(true)
	t.Cleanup(func() { isNeedXrayReconcile.Store(previous); isManuallyStopped.Store(stopped) })
	var body atomic.Value
	body.Store("||ads.example^")
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, body.Load()) })
	raw := fmt.Sprintf(`{"adGuardLists":[%q],"outbounds":[{"tag":"blocked","protocol":"blackhole"}],"routing":{"rules":[{"network":"tcp","outboundTag":"direct"},{"enabled":false,"outboundTag":"blocked","domain":["disabled.example"]}]}}`, source)
	if err := (&XraySettingService{}).SaveXraySetting(raw); err != nil {
		t.Fatal(err)
	}
	s := &XrayService{}
	for _, tc := range []struct {
		body      string
		active    int
		reconcile bool
	}{
		{"||ads.example^\n@@||ads.example^", 0, true},
		{"||ads.example^\n||ads.example^$badfilter", 0, false},
		{"||again.example^", 1, true},
	} {
		body.Store(tc.body)
		if err := s.RefreshAdGuardLists(t.Context(), true); err != nil || isNeedXrayReconcile.Swap(false) != tc.reconcile {
			t.Fatalf("refresh %q: want reconcile=%t, err=%v", tc.body, tc.reconcile, err)
		}
		stats, ok := AdGuardImportStats(raw)[source]
		if !ok || stats.Active != tc.active || !isManuallyStopped.Load() {
			t.Fatalf("refresh %q: stats=%+v present=%t stopped=%t", tc.body, stats, ok, isManuallyStopped.Load())
		}
		cfg, err := s.GetXrayConfig()
		if err != nil {
			t.Fatal(err)
		}
		rules := routingRulesFromTemplate(t, `{"routing":`+string(cfg.RouterConfig)+`}`)
		if len(rules) != 2+tc.active || rules[0]["outboundTag"] != "api" || rules[len(rules)-1]["outboundTag"] != "direct" || strings.Count(string(cfg.RouterConfig), "ext:") != tc.active {
			t.Fatalf("unexpected routing after %q: %s", tc.body, cfg.RouterConfig)
		}
	}
}

func TestAdGuardManagedGeodataCannotBreakManualReferences(t *testing.T) {
	setupSettingTestDB(t)
	var body atomic.Value
	body.Store("||first.example^")
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, body.Load()) })
	s := &XraySettingService{}
	raw := fmt.Sprintf(`{"adGuardLists":[%q],"outbounds":[{"tag":"blocked","protocol":"blackhole"}]}`, source)
	if err := s.SaveXraySetting(raw); err != nil {
		t.Fatal(err)
	}
	token, err := adGuardToken(source)
	if err != nil {
		t.Fatal(err)
	}
	file := adGuardFile(source)
	code := AdGuardImportStats(raw)[source].Code
	const ordinary = "geosite_3xui_adguard_personal.dat"
	data, err := os.ReadFile(filepath.Join(assetDir(), file))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetDir(), ordinary), data, 0o600); err != nil {
		t.Fatal(err)
	}
	browser := &GeodataService{}
	if files, err := browser.Files(); err != nil || len(files) != 1 || files[0].Name != ordinary || files[0].Categories != 1 {
		t.Fatalf("manual file list: %+v %v", files, err)
	}
	if _, err := browser.Categories(file, "", 0, 1); !errors.Is(err, geodata.ErrInvalidName) {
		t.Fatalf("managed categories exposed: %v", err)
	}
	if _, err := browser.Entries(file, code, "", 0, 1); !errors.Is(err, geodata.ErrInvalidName) {
		t.Fatalf("managed entries exposed: %v", err)
	}
	if issues := browser.Validate(false, []string{token, "ext:" + ordinary + ":" + code}); len(issues) != 1 || issues[0].Token != token {
		t.Fatalf("manual validation: %+v", issues)
	}
	for _, conflict := range []string{
		fmt.Sprintf(`{"geodata":{"assets":[{"file":%q}]}}`, file),
		fmt.Sprintf(`{"dns":{"servers":[{"domains":["ext-domain:\u0067%s:%s"]}]}}`, file[1:], code),
	} {
		if err := s.CheckXrayConfig(conflict); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected reserved filename conflict for %s: %v", conflict, err)
		}
	}
	manual := fmt.Sprintf(`"routing":{"rules":[{"domain":[%q],"outboundTag":"direct"}]}`, strings.Replace(token, "ext:", "ext-site:", 1))
	legacy := raw[:len(raw)-1] + "," + manual + "}"
	seedXrayTemplate(t, legacy)
	body.Store("||updated.example^")
	if err := (&XrayService{}).RefreshAdGuardLists(t.Context(), true); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("expected manual reference conflict on refresh: %v", err)
	}
	if err := s.SaveXraySetting("{" + manual + "}"); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("expected manual reference conflict on removal: %v", err)
	}
	if got, err := s.GetXrayConfigTemplate(); err != nil || got != legacy {
		t.Fatalf("rewrote manual routing: %s %v", got, err)
	}
	if got, err := adGuardToken(source); err != nil || got != token {
		t.Fatalf("invalidated manual category: %s %v", got, err)
	}
	if err := s.SaveXraySetting(strings.ReplaceAll("{"+manual+"}", file, ordinary)); err != nil {
		t.Fatal(err)
	}
	if got, err := browser.Entries(ordinary, code, "", 0, 1); err != nil || got.Total != 1 || got.Items[0].Value != "first.example" {
		t.Fatalf("ordinary geodata changed: %+v %v", got, err)
	}
}

func TestAdGuardBuildPinsAssetsUntilConfigIsReady(t *testing.T) {
	setupSettingTestDB(t)
	var body atomic.Value
	body.Store("||first.example^")
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, body.Load()) })
	s := &XraySettingService{}
	raw := fmt.Sprintf(`{"adGuardLists":[%q],"outbounds":[{"tag":"blocked","protocol":"blackhole"}]}`, source)
	if err := s.SaveXraySetting(raw); err != nil {
		t.Fatal(err)
	}
	token, err := adGuardToken(source)
	if err != nil {
		t.Fatal(err)
	}
	building, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	queries := database.GetDB().Callback().Query()
	const hook = "test:pause_adguard_build"
	var once sync.Once
	if err := queries.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" {
			once.Do(func() { close(building); <-release })
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queries.Remove(hook) })
	var wg sync.WaitGroup
	defer func() { resume(); wg.Wait() }()
	built := make(chan error, 1)
	wg.Go(func() {
		cfg, err := (&XrayService{}).GetXrayConfig()
		if err == nil && !strings.Contains(string(cfg.RouterConfig), token) {
			err = fmt.Errorf("missing original category: %s", cfg.RouterConfig)
		}
		built <- err
	})
	select {
	case <-building:
	case err := <-built:
		t.Fatalf("config did not reach inbound read: %v", err)
	}
	body.Store("||other.example^")
	for _, publish := range []func(context.Context) error{
		func(ctx context.Context) error { return (&XrayService{}).RefreshAdGuardLists(ctx, true) },
		func(ctx context.Context) error { return s.SaveXraySettingContext(ctx, `{"routing":{"rules":[]}}`) },
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		err := publish(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("publication did not wait for in-flight config: %v", err)
		}
		if got, err := adGuardToken(source); err != nil || got != token {
			t.Fatalf("in-flight category changed: %s %v", got, err)
		}
	}
	resume()
	if err := <-built; err != nil {
		t.Fatal(err)
	}
	if err := s.SaveXraySetting(`{"routing":{"rules":[]}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(assetDir(), adGuardFile(source))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed list survived completed build: %v", err)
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
	body.Store("||one.example^\n@@||one.example^")
	if err := s.RefreshAdGuardLists(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	check(map[string]string{"sub.one.example": "direct", "safe.one.example": "proxy-a", "exact.example": "direct"})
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

func TestSharedRoutingRefusesManagedAdGuardSelectors(t *testing.T) {
	initRoutingDB(t)
	tested := coreAccepts(t)
	nodes, masters := &NodeService{}, &MasterRoutingService{}
	file := adGuardFile("https://lists.example/ads")
	want := file + " is reserved for AdGuard; remove the manual reference or use a separate geodata file"
	for name, domain := range map[string]string{
		"list":            fmt.Sprintf(`["a.example","ext:%s:block-1"]`, file),
		"escaped":         fmt.Sprintf(`["ext-site:\u0067%s:block-1"]`, file[1:]),
		"comma-separated": fmt.Sprintf(`"a.example,ext:%s:block-1"`, file),
	} {
		t.Run(name, func(t *testing.T) {
			raw := fmt.Appendf(nil, `[{"domain":%s,"outboundTag":"blocked"}]`, domain)
			if _, err := nodes.SaveSharedRouting(raw, nil); err == nil || err.Error() != want {
				t.Errorf("SaveSharedRouting = %v, want %q", err, want)
			}
			if _, err := masters.Accept(masterA, raw); err == nil || err.Error() != want {
				t.Errorf("Accept = %v, want %q", err, want)
			}
		})
	}
	if rows, err := masters.List(); err != nil || len(rows) != 0 || len(*tested) != 0 {
		t.Fatalf("refused rules reached storage or the core: %v %v %v", rows, *tested, err)
	}

	reserved := fmt.Sprintf(`{"enabled":%%t,"domain":["ext:%s:block-1"],"outboundTag":"blocked"}`, file)
	allowed := "[" + fmt.Sprintf(reserved, false) + `,{"domain":["ext:geosite_3xui_adguard_personal.dat:ads","geosite:cn"],"outboundTag":"blocked"}]`
	if _, err := nodes.SaveSharedRouting([]byte(allowed), nil); err != nil {
		t.Fatalf("ordinary geodata or a disabled rule was refused: %v", err)
	}
	// Restored data can predate the check; the admin must still be able to open and fix it.
	legacy := "[" + fmt.Sprintf(reserved, true) + "]"
	if err := (&SettingService{}).saveSetting(sharedRoutingSettingKey, legacy); err != nil {
		t.Fatal(err)
	}
	if shared, err := nodes.GetSharedRouting(); err != nil || string(shared.Rules) != legacy {
		t.Fatalf("stored rules cannot be opened: %+v %v", shared, err)
	}
}

func TestAdGuardStoredMasterRulesKeepTheirCategory(t *testing.T) {
	initRoutingDB(t)
	previous := isNeedXrayReconcile.Load()
	t.Cleanup(func() { isNeedXrayReconcile.Store(previous) })
	var body atomic.Value
	body.Store("||first.example^")
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, body.Load()) })
	s := &XraySettingService{}
	const bare = `{"outbounds":[{"tag":"blocked","protocol":"blackhole"}],"routing":{"rules":[]}}`
	if err := s.SaveXraySetting(fmt.Sprintf(`{"adGuardLists":[%q],`, source) + bare[1:]); err != nil {
		t.Fatal(err)
	}
	template, err := s.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	token, err := adGuardToken(source)
	if err != nil {
		t.Fatal(err)
	}
	stats := AdGuardImportStats(template)[source]
	rowFor := func(guid, selector string) model.MasterRouting {
		return model.MasterRouting{MasterGuid: guid, Hash: guid, Rules: fmt.Sprintf(`[{"domain":[%q],"outboundTag":"blocked"}]`, selector)}
	}
	pinning, ordinary := rowFor(masterA, token), rowFor(masterB, "ext:"+adGuardFile("https://other.example/list")+":block-1")
	for _, row := range []*model.MasterRouting{&pinning, &ordinary} {
		if err := database.GetDB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	body.Store("||second.example^")
	want := "routing rules from master " + masterA + ": " + adGuardFile(source) + " is reserved for AdGuard"
	for name, change := range map[string]func() error{
		"refresh": func() error { return (&XrayService{}).RefreshAdGuardLists(t.Context(), true) },
		"removal": func() error { return s.SaveXraySetting(bare) },
	} {
		if err := change(); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s = %v, want %q", name, err, want)
		}
		if got, err := adGuardToken(source); err != nil || got != token {
			t.Fatalf("%s changed the category in use: %s %v", name, got, err)
		}
		if got, err := s.GetXrayConfigTemplate(); err != nil || got != template || AdGuardImportStats(got)[source] != stats {
			t.Fatalf("%s changed the template or statistics: %s %v", name, got, err)
		}
		rows, err := masterRoutingRows(database.GetDB())
		if err != nil || len(rows) != 2 || rows[0].Rules != pinning.Rules || rows[1].Rules != ordinary.Rules {
			t.Fatalf("%s rewrote the master rules: %v %v", name, rows, err)
		}
	}

	if err := (&MasterRoutingService{}).Remove(masterA); err != nil {
		t.Fatal(err)
	}
	if err := (&XrayService{}).RefreshAdGuardLists(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if got, err := adGuardToken(source); err != nil || got == token {
		t.Fatalf("refresh kept the old category: %s %v", got, err)
	}
	if err := s.SaveXraySetting(bare); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(assetDir()); err != nil || len(files) != 0 {
		t.Fatalf("removal left files: %v %v", files, err)
	}
}

func TestAdGuardCoreUpdatePinsAssetsForTheCheckNotTheDownload(t *testing.T) {
	mkfifo, err := exec.LookPath("mkfifo")
	if err != nil {
		t.Skip("the staged core stand-in is a shell script paused on a FIFO")
	}
	setupSettingTestDB(t)
	resetXrayAdmissionGlobals(t)
	needReconcile := isNeedXrayReconcile.Swap(false)
	t.Cleanup(func() { isNeedXrayReconcile.Store(needReconcile) })
	var body atomic.Value
	body.Store("||one.example^")
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, body.Load()) })
	bin := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", bin)
	t.Setenv("XRAY_LOCATION_ASSET", bin)
	clear(xrayGeofileFetches.failures)
	t.Cleanup(xrayGeofileFetches.running.Wait)

	const ranges = "iran ranges"
	downloading, release := make(chan struct{}), make(chan struct{})
	started := sync.OnceFunc(func() { close(downloading) })
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	mux := http.NewServeMux()
	mux.HandleFunc("/ir/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ir/releases/download/v1/geoip.dat", http.StatusFound)
	})
	mux.HandleFunc("/ir/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		started()
		<-release
		fmt.Fprint(w, ranges)
	})
	mux.HandleFunc("/ir/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%x  geoip.dat\n", sha256.Sum256([]byte(ranges)))
	})
	upstream := httptest.NewServer(mux)
	t.Cleanup(upstream.Close)
	t.Cleanup(SetGeofileUpstreamForTest("geoip_IR.dat", upstream.URL+"/ir", "geoip.dat"))

	checking, finish := filepath.Join(bin, "checking"), filepath.Join(bin, "finish")
	if out, err := exec.Command(mkfifo, checking, finish).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v %s", err, out)
	}
	staged, target := filepath.Join(bin, ".staged"), filepath.Join(bin, xray.GetBinaryName())
	script := fmt.Sprintf("#!/bin/sh\necho x > %q\nread _ < %q\n", checking, finish)
	for _, path := range []string{staged, target} {
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	raw := fmt.Sprintf(`{"adGuardLists":[%q],"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"blocked","protocol":"blackhole"}],"routing":{"rules":[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"direct"}]}}`, source)
	if err := (&XraySettingService{}).SaveXraySetting(raw); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- (&ServerService{}).prepareAndCheckStagedXray(t.Context(), "v26.12.22", staged, target)
	}()
	select {
	case <-downloading:
	case err := <-done:
		t.Fatalf("update ended before the geo database download: %v", err)
	}
	body.Store("||two.example^")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := (&XrayService{}).RefreshAdGuardLists(ctx, true); err != nil {
		t.Fatalf("a geo database download blocked the list refresh: %v", err)
	}
	resume()

	inCheck := make(chan error, 1)
	go func() {
		_, err := os.ReadFile(checking)
		inCheck <- err
	}()
	select {
	case err := <-inCheck:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("update ended before the config check: %v", err)
	}
	if adGuardAssets.TryAcquire(adGuardExclusive) {
		adGuardAssets.Release(adGuardExclusive)
		t.Error("the staged core is checked while its AdGuard files can be replaced")
	}
	if err := os.WriteFile(finish, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !adGuardAssets.TryAcquire(adGuardExclusive) {
		t.Fatal("the update kept the AdGuard files pinned")
	}
	adGuardAssets.Release(adGuardExclusive)
}

func TestAdGuardRuleGoesWithTheDisabledBlockedOutbound(t *testing.T) {
	setupSettingTestDB(t)
	source := adGuardServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "||one.example^") })
	const template = `{"adGuardLists":[%q],"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"blocked","protocol":"blackhole","enabled":%t}],"routing":{"rules":[]}}`
	for _, enabled := range []bool{true, false} {
		if err := (&XraySettingService{}).SaveXraySetting(fmt.Sprintf(template, source, enabled)); err != nil {
			t.Fatal(err)
		}
		token, err := adGuardToken(source)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := (&XrayService{}).GetXrayConfig()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(cfg.RouterConfig), token); got != enabled {
			t.Errorf("blocked enabled=%t: list rule present=%t in %s", enabled, got, cfg.RouterConfig)
		}
	}
}
