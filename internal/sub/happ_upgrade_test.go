package sub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func seedLegacySettingRow(t *testing.T, key, value string) {
	t.Helper()
	db := database.GetDB()
	if err := db.Where("key = ?", key).Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("clear setting %s: %v", key, err)
	}
	if err := db.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
		t.Fatalf("seed setting %s: %v", key, err)
	}
	service.InvalidateSettingsCache()
}

func startUpgradedSubRouter(t *testing.T, settingSvc *service.SettingService, saveUnrelated bool) (*gin.Engine, string) {
	t.Helper()
	all, err := settingSvc.GetAllSetting()
	if err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	if saveUnrelated {
		all.SubUpdates = 24
		if err := settingSvc.UpdateAllSetting(all, service.SecretClears{}); err != nil {
			t.Fatalf("UpdateAllSetting unrelated save: %v", err)
		}
	}
	router, err := (&Server{}).initRouter()
	if err != nil {
		t.Fatalf("initRouter: %v", err)
	}
	subPath, err := settingSvc.GetSubPath()
	if err != nil {
		t.Fatalf("GetSubPath: %v", err)
	}
	return router, subPath
}

func requestSubHeaders(router *gin.Engine, path, userAgent string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "sub.example.com"
	req.Header.Set("User-Agent", userAgent)
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

// Regression for PR #7485 review: upgraded panels holding valid legacy New-Url or
// Fallback-Url settings must keep emitting headers before and after unrelated saves.
func TestHappUpgradeLegacyMigrationURLsEndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name          string
		legacyValue   string
		wantHeader    string
		wantAfterSave string
		saveUnrelated bool
	}{
		{
			name:          "static https URL",
			legacyValue:   "https://static.example.com/sub/fixed",
			wantHeader:    "https://static.example.com/sub/fixed",
			wantAfterSave: "https://static.example.com/sub/fixed",
			saveUnrelated: true,
		},
		{
			name:          "legacy schemeless URL normalized on unrelated save",
			legacyValue:   "legacy.example.com/sub/fixed",
			wantHeader:    "https://legacy.example.com/sub/fixed",
			wantAfterSave: "https://legacy.example.com/sub/fixed",
			saveUnrelated: true,
		},
		{
			name:          "legacy schemeless URL works before any save",
			legacyValue:   "legacy-nosave.example.com/sub/fixed",
			wantHeader:    "https://legacy-nosave.example.com/sub/fixed",
			wantAfterSave: "legacy-nosave.example.com/sub/fixed",
			saveUnrelated: false,
		},
		{
			name:          "single-label internal DNS hostname",
			legacyValue:   "https://sub-internal:8443/sub/fixed",
			wantHeader:    "https://sub-internal:8443/sub/fixed",
			wantAfterSave: "https://sub-internal:8443/sub/fixed",
			saveUnrelated: true,
		},
		{
			name:          "absolute single-label DNS hostname preserves trailing root dot",
			legacyValue:   "https://router./sub/fixed",
			wantHeader:    "https://router./sub/fixed",
			wantAfterSave: "https://router./sub/fixed",
			saveUnrelated: true,
		},
		{
			name:          "leading-zero decimal port normalized on emission",
			legacyValue:   "https://legacy.example.com:0443/sub/fixed",
			wantHeader:    "https://legacy.example.com:443/sub/fixed",
			wantAfterSave: "https://legacy.example.com:0443/sub/fixed",
			saveUnrelated: true,
		},
		{
			name:          "localhost with port",
			legacyValue:   "http://localhost:2096/sub/fixed",
			wantHeader:    "http://localhost:2096/sub/fixed",
			wantAfterSave: "http://localhost:2096/sub/fixed",
			saveUnrelated: true,
		},
		{
			name:          "Unicode IDN host preserved in DB and emitted as Punycode",
			legacyValue:   "https://пример.рф/sub/fixed?a=1",
			wantHeader:    "https://xn--e1afmkfd.xn--p1ai/sub/fixed?a=1",
			wantAfterSave: "https://пример.рф/sub/fixed?a=1",
			saveUnrelated: true,
		},
		{
			name:          "Punycode host",
			legacyValue:   "https://xn--bcher-kva.example.com/sub/fixed",
			wantHeader:    "https://xn--bcher-kva.example.com/sub/fixed",
			wantAfterSave: "https://xn--bcher-kva.example.com/sub/fixed",
			saveUnrelated: true,
		},
		{
			name:          "IPv4 host",
			legacyValue:   "https://203.0.113.10:2096/sub/fixed",
			wantHeader:    "https://203.0.113.10:2096/sub/fixed",
			wantAfterSave: "https://203.0.113.10:2096/sub/fixed",
			saveUnrelated: true,
		},
		{
			name:          "bracketed IPv6 host",
			legacyValue:   "https://[2001:db8::1]:8443/sub/fixed",
			wantHeader:    "https://[2001:db8::1]:8443/sub/fixed",
			wantAfterSave: "https://[2001:db8::1]:8443/sub/fixed",
			saveUnrelated: true,
		},
	}

	headers := []struct {
		settingKey string
		headerName string
		otherKey   string
		otherHdr   string
		getter     func(*service.SettingService) (string, error)
	}{
		{
			settingKey: "subHappNewUrl",
			headerName: "New-Url",
			otherKey:   "subHappFallbackUrl",
			otherHdr:   "Fallback-Url",
			getter:     (*service.SettingService).GetSubHappNewUrl,
		},
		{
			settingKey: "subHappFallbackUrl",
			headerName: "Fallback-Url",
			otherKey:   "subHappNewUrl",
			otherHdr:   "New-Url",
			getter:     (*service.SettingService).GetSubHappFallbackUrl,
		},
	}

	for hi, hdr := range headers {
		for ci, tc := range cases {
			t.Run(hdr.headerName+"/"+tc.name, func(t *testing.T) {
				initSubDB(t)
				subID := fmt.Sprintf("upg-sub-%d-%d", hi, ci)
				email := fmt.Sprintf("upgrade-%d-%d@example.com", hi, ci)
				seedInfoEndpointSub(t, subID, email)
				seedLegacySettingRow(t, "subHappAutoDetect", "true")
				seedLegacySettingRow(t, "subJsonEnable", "true")
				seedLegacySettingRow(t, "subClashEnable", "true")
				seedLegacySettingRow(t, hdr.settingKey, tc.legacyValue)
				seedLegacySettingRow(t, hdr.otherKey, "")

				settingSvc := &service.SettingService{}
				router, subPath := startUpgradedSubRouter(t, settingSvc, tc.saveUnrelated)

				stored, err := hdr.getter(settingSvc)
				if err != nil || stored != tc.wantAfterSave {
					t.Fatalf("stored %s = %q, %v; want %q", hdr.settingKey, stored, err, tc.wantAfterSave)
				}

				jsonPath, _ := settingSvc.GetSubJsonPath()
				clashPath, _ := settingSvc.GetSubClashPath()
				for _, path := range []string{subPath + subID, jsonPath + subID, clashPath + subID} {
					resp := requestSubHeaders(router, path, "Happ/3.22.0 (Android)")
					if resp.Code != http.StatusOK {
						t.Fatalf("%s status = %d, want 200", path, resp.Code)
					}
					if got := resp.Header().Get(hdr.headerName); got != tc.wantHeader {
						t.Fatalf("%s %s = %q, want %q", path, hdr.headerName, got, tc.wantHeader)
					}
					if _, present := resp.Header()[hdr.otherHdr]; present {
						t.Fatalf("%s unexpectedly emitted %s = %q", path, hdr.otherHdr, resp.Header().Get(hdr.otherHdr))
					}
				}

				// Non-Happ client must never receive migration headers.
				nonHappResp := requestSubHeaders(router, subPath+subID, "v2rayNG/1.8.5")
				if nonHappResp.Code != http.StatusOK {
					t.Fatalf("non-Happ status = %d, want 200", nonHappResp.Code)
				}
				if _, present := nonHappResp.Header()[hdr.headerName]; present {
					t.Fatalf("non-Happ client received %s = %q", hdr.headerName, nonHappResp.Header().Get(hdr.headerName))
				}
			})
		}
	}
}

// Invalid retained legacy settings must not block saves or startup, must omit unsafe
// headers, and must log one safe warning without leaking URLs or spamming per request.
func TestHappUpgradeInvalidLegacyConfigWarnsSafelyWithoutSpam(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name          string
		settingKey    string
		headerName    string
		invalidValue  string
		wantReason    string
		secretMarkers []string
		withNewDomain string
		wantNewDomain string
	}{
		{
			name:          "invalid New-Url with legacy braces warns and falls back to New-Domain",
			settingKey:    "subHappNewUrl",
			headerName:    "New-Url",
			invalidValue:  "https://secret-new-host.example.com/private-token/{subId}",
			wantReason:    "invalid_braces",
			secretMarkers: []string{"secret-new-host.example.com", "private-token", "{subId}"},
			withNewDomain: "mirror.example.com",
			wantNewDomain: "mirror.example.com",
		},
		{
			name:          "invalid Fallback-Url with spaces warns and omits Fallback-Url",
			settingKey:    "subHappFallbackUrl",
			headerName:    "Fallback-Url",
			invalidValue:  "https://secret-fallback.example.com/my secret path",
			wantReason:    "whitespace",
			secretMarkers: []string{"secret-fallback.example.com", "my secret path"},
		},
		{
			name:          "invalid New-Url with credentials warns without leaking credentials",
			settingKey:    "subHappNewUrl",
			headerName:    "New-Url",
			invalidValue:  "https://admin:supersecretpass@cred-host.example.com/sub",
			wantReason:    "credentials_not_allowed",
			secretMarkers: []string{"admin", "supersecretpass", "cred-host.example.com"},
		},
		{
			name:          "invalid New-Domain with port warns without leaking host",
			settingKey:    "subHappNewDomain",
			headerName:    "New-Domain",
			invalidValue:  "secret-domain.example.com:2096",
			wantReason:    "invalid_domain",
			secretMarkers: []string{"secret-domain.example.com", "2096"},
		},
	}

	for ci, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			initSubDB(t)
			subID := fmt.Sprintf("warn-sub-xyz-%d", ci)
			email := fmt.Sprintf("sensitive.user-%d@example.com", ci)
			seedInfoEndpointSub(t, subID, email)
			seedLegacySettingRow(t, "subHappAutoDetect", "true")
			seedLegacySettingRow(t, "subHappNewDomain", "")
			seedLegacySettingRow(t, "subHappNewUrl", "")
			seedLegacySettingRow(t, "subHappFallbackUrl", "")
			seedLegacySettingRow(t, tc.settingKey, tc.invalidValue)
			if tc.withNewDomain != "" {
				seedLegacySettingRow(t, "subHappNewDomain", tc.withNewDomain)
			}

			settingSvc := &service.SettingService{}
			beforeCount := len(logger.GetLogs(10000, "WARNING"))

			// Unrelated save must succeed for legacy New-Url/Fallback-Url (New-Domain is a new field validated in CheckValid).
			saveUnrelated := tc.settingKey != "subHappNewDomain"
			router, subPath := startUpgradedSubRouter(t, settingSvc, saveUnrelated)

			afterInitLogs := logger.GetLogs(10000, "WARNING")
			newLogs := afterInitLogs[:max(0, len(afterInitLogs)-beforeCount)]
			wantSubstr := fmt.Sprintf("sub: ignoring invalid Happ migration setting %s (reason=%s)", tc.settingKey, tc.wantReason)
			foundInitWarn := 0
			for _, line := range newLogs {
				if strings.Contains(line, wantSubstr) {
					foundInitWarn++
				}
				for _, secret := range tc.secretMarkers {
					if strings.Contains(line, secret) {
						t.Fatalf("warning log leaked sensitive data %q: %s", secret, line)
					}
				}
			}
			if foundInitWarn != 1 {
				t.Fatalf("expected exactly 1 config-load warning containing %q, got %d in %v", wantSubstr, foundInitWarn, newLogs)
			}

			// Repeated concurrent requests must not spam additional warnings.
			beforeReqCount := len(logger.GetLogs(10000, "WARNING"))
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp := requestSubHeaders(router, subPath+subID, "Happ/3.22.0 (Android)")
					if resp.Code != http.StatusOK {
						t.Errorf("status = %d, want 200", resp.Code)
					}
					if _, present := resp.Header()[tc.headerName]; present {
						t.Errorf("%s must be omitted for invalid legacy value, got %q", tc.headerName, resp.Header().Get(tc.headerName))
					}
					if tc.wantNewDomain != "" && resp.Header().Get("New-Domain") != tc.wantNewDomain {
						t.Errorf("New-Domain = %q, want %q", resp.Header().Get("New-Domain"), tc.wantNewDomain)
					}
				}()
			}
			wg.Wait()

			afterReqLogs := logger.GetLogs(10000, "WARNING")
			reqNewLogs := afterReqLogs[:max(0, len(afterReqLogs)-beforeReqCount)]
			for _, line := range reqNewLogs {
				if strings.Contains(line, tc.settingKey) {
					t.Fatalf("per-request warning spam detected for %s: %s", tc.settingKey, line)
				}
			}

			// Fixing the setting and reloading must stop logging the warning.
			seedLegacySettingRow(t, tc.settingKey, "")
			beforeReloadCount := len(logger.GetLogs(10000, "WARNING"))
			if _, err := (&Server{}).initRouter(); err != nil {
				t.Fatalf("reload initRouter: %v", err)
			}
			afterReloadLogs := logger.GetLogs(10000, "WARNING")
			reloadLogs := afterReloadLogs[:max(0, len(afterReloadLogs)-beforeReloadCount)]
			for _, line := range reloadLogs {
				if strings.Contains(line, tc.settingKey) {
					t.Fatalf("unexpected warning after clearing %s on reload: %s", tc.settingKey, line)
				}
			}
		})
	}
}

// When a valid template omits a header because a subscriber lacks metadata (e.g. TELEGRAM_ID),
// warn at most once per controller lifecycle without leaking subscriber identifiers.
func TestHappUnresolvedTokenWarnsOnceWithoutPII(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "no-tg-sub-secret", "private.email@example.com")
	seedLegacySettingRow(t, "subHappAutoDetect", "true")
	seedLegacySettingRow(t, "subHappNewDomain", "fallback-domain.example.com")
	seedLegacySettingRow(t, "subHappNewUrl", "https://new.example.com/sub/{{TELEGRAM_ID}}")
	seedLegacySettingRow(t, "subHappFallbackUrl", "https://backup.example.com/sub/{{TELEGRAM_ID}}")

	settingSvc := &service.SettingService{}
	router, subPath := startUpgradedSubRouter(t, settingSvc, false)

	beforeCount := len(logger.GetLogs(10000, "WARNING"))
	for range 5 {
		resp := requestSubHeaders(router, subPath+"no-tg-sub-secret", "Happ/3.22.0 (Android)")
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Code)
		}
		if _, present := resp.Header()["New-Url"]; present {
			t.Fatalf("New-Url must be omitted when TELEGRAM_ID is empty")
		}
		if _, present := resp.Header()["Fallback-Url"]; present {
			t.Fatalf("Fallback-Url must be omitted when TELEGRAM_ID is empty")
		}
		if got := resp.Header().Get("New-Domain"); got != "fallback-domain.example.com" {
			t.Fatalf("New-Domain = %q, want fallback-domain.example.com", got)
		}
	}

	afterLogs := logger.GetLogs(10000, "WARNING")
	newLogs := afterLogs[:max(0, len(afterLogs)-beforeCount)]
	newURLWarns := 0
	fallbackWarns := 0
	for _, line := range newLogs {
		if strings.Contains(line, "New-Url") && strings.Contains(line, "resolved empty") {
			newURLWarns++
		}
		if strings.Contains(line, "Fallback-Url") && strings.Contains(line, "resolved empty") {
			fallbackWarns++
		}
		for _, secret := range []string{"no-tg-sub-secret", "private.email@example.com", "https://new.example.com", "https://backup.example.com"} {
			if strings.Contains(line, secret) {
				t.Fatalf("unresolved token warning leaked sensitive data %q: %s", secret, line)
			}
		}
	}
	if newURLWarns != 1 || fallbackWarns != 1 {
		t.Fatalf("expected 1 New-Url and 1 Fallback-Url unresolved warning across 5 requests, got %d and %d in %v", newURLWarns, fallbackWarns, newLogs)
	}
}

func TestHappUpgradeEmptyAndDisabledAutoDetect(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("empty migration settings emit no headers and no warnings", func(t *testing.T) {
		initSubDB(t)
		seedInfoEndpointSub(t, "empty-sub", "empty@example.com")
		seedLegacySettingRow(t, "subHappAutoDetect", "true")
		seedLegacySettingRow(t, "subHappNewDomain", "")
		seedLegacySettingRow(t, "subHappNewUrl", "")
		seedLegacySettingRow(t, "subHappFallbackUrl", "")

		beforeCount := len(logger.GetLogs(10000, "WARNING"))
		router, subPath := startUpgradedSubRouter(t, &service.SettingService{}, true)
		resp := requestSubHeaders(router, subPath+"empty-sub", "Happ/3.22.0 (Android)")
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Code)
		}
		for _, hdr := range []string{"New-Domain", "New-Url", "Fallback-Url"} {
			if _, present := resp.Header()[hdr]; present {
				t.Fatalf("%s must be omitted when empty", hdr)
			}
		}
		afterLogs := logger.GetLogs(10000, "WARNING")
		for _, line := range afterLogs[:max(0, len(afterLogs)-beforeCount)] {
			if strings.Contains(line, "Happ migration") {
				t.Fatalf("unexpected Happ warning for empty settings: %s", line)
			}
		}
	})

	t.Run("disabled AutoDetect emits no Happ headers even with valid legacy URLs", func(t *testing.T) {
		initSubDB(t)
		seedInfoEndpointSub(t, "off-sub", "off@example.com")
		seedLegacySettingRow(t, "subHappAutoDetect", "false")
		seedLegacySettingRow(t, "subHappNewDomain", "next.example.com")
		seedLegacySettingRow(t, "subHappNewUrl", "https://sub-internal/sub/fixed")
		seedLegacySettingRow(t, "subHappFallbackUrl", "https://пример.рф/sub/fixed")

		router, subPath := startUpgradedSubRouter(t, &service.SettingService{}, true)
		resp := requestSubHeaders(router, subPath+"off-sub", "Happ/3.22.0 (Android)")
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Code)
		}
		for _, hdr := range []string{"New-Domain", "New-Url", "Fallback-Url"} {
			if _, present := resp.Header()[hdr]; present {
				t.Fatalf("%s must be omitted when AutoDetect is off", hdr)
			}
		}
	})

	t.Run("valid legacy New-Url takes precedence over New-Domain across reload", func(t *testing.T) {
		initSubDB(t)
		seedInfoEndpointSub(t, "prec-sub", "prec@example.com")
		seedLegacySettingRow(t, "subHappAutoDetect", "true")
		seedLegacySettingRow(t, "subHappNewDomain", "mirror.example.com")
		seedLegacySettingRow(t, "subHappNewUrl", "https://sub-internal/sub/{{SUB_ID}}")

		router, subPath := startUpgradedSubRouter(t, &service.SettingService{}, true)
		resp := requestSubHeaders(router, subPath+"prec-sub", "Happ/3.22.0 (Android)")
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Code)
		}
		if got := resp.Header().Get("New-Url"); got != "https://sub-internal/sub/prec-sub" {
			t.Fatalf("New-Url = %q, want https://sub-internal/sub/prec-sub", got)
		}
		if _, present := resp.Header()["New-Domain"]; present {
			t.Fatalf("New-Domain must be omitted when New-Url is emitted, got %q", resp.Header().Get("New-Domain"))
		}
	})
}
