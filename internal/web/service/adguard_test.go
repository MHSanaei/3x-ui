package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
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
	body.Store("<html>error</html>")
	if update(false, "text filter list") != initial {
		t.Fatal("invalid update replaced last good database")
	}
	body.Store("||tracker.example^")
	if update(true, "") == initial {
		t.Fatal("changed content did not invalidate matcher")
	}
	files, err := os.ReadDir(assetDir())
	if err != nil || len(files) != 1 || filepath.Ext(files[0].Name()) != ".dat" {
		t.Fatalf("unexpected cache files: %v %v", files, err)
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
