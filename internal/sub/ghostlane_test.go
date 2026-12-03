package sub

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestIsGhostlaneClient(t *testing.T) {
	matching := []string{
		"Ghostlane/1.0.509 (olcbox)",
		"ghostlane/1.0.509",
	}
	for _, ua := range matching {
		if !IsGhostlaneClient(ua) {
			t.Errorf("IsGhostlaneClient(%q) = false, want true", ua)
		}
	}

	nonMatching := []string{
		"Ghostlane-cli/1.0.509 (linux)",
		"Ghostlane",
		"olcbox/1.0.507",
		"Mozilla/5.0 Ghostlane/1.0.509",
		"Happ/3.1",
		"v2rayNG/1.8.5",
		"",
	}
	for _, ua := range nonMatching {
		if IsGhostlaneClient(ua) {
			t.Errorf("IsGhostlaneClient(%q) = true, want false", ua)
		}
	}
}

// ghostlaneHappConfig fills every field of the Happ tab, so a header that
// should not reach Ghostlane has a value to leak.
func ghostlaneHappConfig(autoDetect, ghostlane bool) HappConfig {
	return HappConfig{
		AutoDetect:          autoDetect,
		Ghostlane:           ghostlane,
		ProviderId:          "pid-test-123",
		NewUrl:              "https://new.example.com/sub",
		FallbackUrl:         "https://backup.example.com/sub",
		SubInfoColor:        "primary",
		SubInfoText:         "Welcome to VIP Network",
		SubInfoButtonText:   "Telegram",
		SubInfoButtonLink:   "https://t.me/example",
		SubExpire:           true,
		SubExpireButtonLink: "https://renew.example.com",
		NotificationExpire:  true,
		NoLimit:             true,
		AlwaysHwid:          true,
		TunMode:             "gvisor",
		TunType:             "singbox",
		ExcludeRoutes:       "192.168.1.0/24, 10.0.0.0/8",
		ExcludeApns:         true,
		ColorProfile:        "{\"serverRowBackgroundColor\":\"#21003D67\"}",
		PingType:            "http",
		AutoConnect:         true,
		AutoConnectType:     "fastest",
		PerAppMode:          "include",
		PerAppList:          "com.google.chrome,com.meta.instagram",
		LocalProxyAuth:      "auto",
	}
}

// ghostlaneReadHeaders are the Happ headers Ghostlane reads by the same names.
var ghostlaneReadHeaders = map[string]string{
	"New-Url":                  "https://new.example.com/sub",
	"Fallback-Url":             "https://backup.example.com/sub",
	"Sub-Info-Color":           "blue",
	"Sub-Info-Text":            "Welcome to VIP Network",
	"Sub-Info-Button-Text":     "Telegram",
	"Sub-Info-Button-Link":     "https://t.me/example",
	"Sub-Expire":               "1",
	"Sub-Expire-Button-Link":   "https://renew.example.com",
	"Notification-Subs-Expire": "1",
}

// happOnlyHeaders configure Happ itself and must never reach Ghostlane.
var happOnlyHeaders = []string{
	"ProviderID",
	"No-Limit-Enabled",
	"Subscription-Always-Hwid-Enable",
	"Tun-Mode",
	"Tun-Type",
	"Exclude-Routes",
	"Exclude-Apns-Enable",
	"Color-Profile",
	"Ping-Type",
	"Subscription-Autoconnect",
	"Subscription-Autoconnect-Type",
	"Socks-Auth-Mode",
	"Http-Auth-Mode",
	"Per-App-Proxy-Mode",
	"Per-App-Proxy-List",
}

const ghostlaneUserAgent = "Ghostlane/1.0.509 (olcbox)"

func ghostlaneRequestHeaders(t *testing.T, cfg HappConfig, userAgent string) http.Header {
	t.Helper()
	gin.SetMode(gin.TestMode)

	controller := &SUBController{happConfig: cfg}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/sub/test", nil)
	ctx.Request.Header.Set("User-Agent", userAgent)

	controller.ApplyCommonHeaders(ctx, "upload=0; download=100; total=1000; expire=1800000000", "12", "MyTitle", "", "", "", false, "", false)
	return recorder.Header()
}

// expectNoHeaders fails for every listed header the response carries.
func expectNoHeaders(t *testing.T, h http.Header, names []string, why string) {
	t.Helper()
	for _, name := range names {
		if _, ok := h[http.CanonicalHeaderKey(name)]; ok {
			t.Errorf("%s = %q emitted %s", name, h.Get(name), why)
		}
	}
}

// ghostlaneManagedHeaders are all the headers the Ghostlane opt-in can add.
func ghostlaneManagedHeaders() []string {
	names := []string{"Routing-Enable", "Hide-Settings"}
	for name := range ghostlaneReadHeaders {
		names = append(names, name)
	}
	return names
}

func TestApplyCommonHeaders_GhostlaneClientHeaders(t *testing.T) {
	h := ghostlaneRequestHeaders(t, ghostlaneHappConfig(true, true), ghostlaneUserAgent)

	for name, want := range ghostlaneReadHeaders {
		if got := h.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := h.Get("Routing-Enable"); got != "0" {
		t.Errorf("Routing-Enable = %q, want 0 for Ghostlane with disabled routing", got)
	}
	if got := h.Get("Hide-Settings"); got != "0" {
		t.Errorf("Hide-Settings = %q, want 0 for Ghostlane with disabled hideSettings", got)
	}
	expectNoHeaders(t, h, happOnlyHeaders, "to Ghostlane, want it Happ-only")
}

func TestApplyCommonHeaders_GhostlaneKeepsEnabledRouting(t *testing.T) {
	gin.SetMode(gin.TestMode)

	controller := &SUBController{happConfig: ghostlaneHappConfig(true, true)}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/sub/test", nil)
	ctx.Request.Header.Set("User-Agent", ghostlaneUserAgent)

	controller.ApplyCommonHeaders(ctx, "", "", "MyTitle", "", "", "", true, "happ://routing/onadd/existing-rules", true)

	h := recorder.Header()
	if got := h.Get("Routing-Enable"); got != "true" {
		t.Errorf("Routing-Enable = %q, want true when routing is enabled", got)
	}
	if got := h.Get("Hide-Settings"); got != "1" {
		t.Errorf("Hide-Settings = %q, want 1 when hideSettings is on", got)
	}
}

// An install that configured the tab for Happ before the Ghostlane switch
// existed upgrades with the switch off: Ghostlane must get nothing from it.
func TestApplyCommonHeaders_GhostlaneOffByDefault(t *testing.T) {
	h := ghostlaneRequestHeaders(t, ghostlaneHappConfig(true, false), ghostlaneUserAgent)

	expectNoHeaders(t, h, append(ghostlaneManagedHeaders(), happOnlyHeaders...), "to Ghostlane with its switch off")
}

// The Ghostlane switch stands alone: it does not need Happ auto-detection.
func TestApplyCommonHeaders_GhostlaneWithoutHapp(t *testing.T) {
	h := ghostlaneRequestHeaders(t, ghostlaneHappConfig(false, true), ghostlaneUserAgent)

	for name, want := range ghostlaneReadHeaders {
		if got := h.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	expectNoHeaders(t, h, happOnlyHeaders, "to Ghostlane, want it Happ-only")
}

// Ghostlane keeps a control until it is told otherwise, so a fallback URL, banner
// or expiry setting cleared after it was sent must be answered with an explicit off.
func TestApplyCommonHeaders_GhostlaneClearedSettingsAreWithdrawn(t *testing.T) {
	cfg := ghostlaneHappConfig(true, true)

	sent := ghostlaneRequestHeaders(t, cfg, ghostlaneUserAgent)
	for _, name := range ghostlaneOffHeaders {
		if got := sent.Get(name); got == "" || got == "0" {
			t.Fatalf("%s = %q on the first response, want the configured value", name, got)
		}
	}

	cfg.FallbackUrl = ""
	cfg.SubInfoText = ""
	cfg.SubExpire = false
	cfg.NotificationExpire = false
	cleared := ghostlaneRequestHeaders(t, cfg, ghostlaneUserAgent)
	for _, name := range ghostlaneOffHeaders {
		if got := cleared.Get(name); got != "0" {
			t.Errorf("%s = %q after it was cleared, want 0", name, got)
		}
	}
	if got := cleared.Get("Fallback-Url"); got != "0" {
		t.Errorf("Fallback-Url = %q after it was cleared, want 0", got)
	}
	expectNoHeaders(t, cleared, []string{"Sub-Info-Color", "Sub-Info-Button-Text", "Sub-Info-Button-Link", "Sub-Expire-Button-Link"}, "for a cleared control")
	if got := cleared.Get("New-Url"); got != ghostlaneReadHeaders["New-Url"] {
		t.Errorf("New-Url = %q, want %q", got, ghostlaneReadHeaders["New-Url"])
	}
}

// An install that saved its Happ tab before the Ghostlane switch existed has no
// row for it: the upgrade must leave Ghostlane out until the switch is saved on.
func TestInitRouter_GhostlaneFollowsItsSavedSwitch(t *testing.T) {
	oldFS, oldMode := distFS, gin.Mode()
	oldWriter, oldErrorWriter := gin.DefaultWriter, gin.DefaultErrorWriter
	SetDistFS(testDistFS)
	gin.DefaultWriter, gin.DefaultErrorWriter = io.Discard, io.Discard
	t.Cleanup(func() {
		SetDistFS(oldFS)
		gin.SetMode(oldMode)
		gin.DefaultWriter, gin.DefaultErrorWriter = oldWriter, oldErrorWriter
	})
	const newURL = "https://new.example.com/sub"

	for _, tc := range []struct {
		name  string
		saved string
		on    bool
	}{
		{name: "upgraded install with no saved switch"},
		{name: "switch saved on", saved: "true", on: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initSubDB(t)
			seedInfoEndpointSub(t, "ghost-sub", "ghost@example.com")
			settings := []model.Setting{
				{Key: "subPath", Value: "/sub/"},
				{Key: "subHappAutoDetect", Value: "true"},
				{Key: "subHappNewUrl", Value: newURL},
				{Key: "subHappSubInfoText", Value: "Welcome"},
			}
			if tc.saved != "" {
				settings = append(settings, model.Setting{Key: "subHappGhostlane", Value: tc.saved})
			}
			for _, setting := range settings {
				if err := database.GetDB().Where("key = ?", setting.Key).Delete(&model.Setting{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := database.GetDB().Create(&setting).Error; err != nil {
					t.Fatal(err)
				}
			}
			router, err := (&Server{}).initRouter()
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/ghost-sub", nil)
			req.Header.Set("User-Agent", ghostlaneUserAgent)
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", resp.Code, resp.Body.String())
			}

			ghostlane := resp.Header()
			if tc.on {
				for name, want := range map[string]string{"New-Url": newURL, "Sub-Info-Text": "Welcome", "Sub-Expire": "0"} {
					if got := ghostlane.Get(name); got != want {
						t.Errorf("%s = %q to Ghostlane, want %q", name, got, want)
					}
				}
			} else {
				expectNoHeaders(t, ghostlane, ghostlaneManagedHeaders(), "to Ghostlane with its switch not saved on")
			}
		})
	}
}
