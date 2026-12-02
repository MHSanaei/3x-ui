package sub

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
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
func ghostlaneHappConfig(autoDetect bool) HappConfig {
	return HappConfig{
		AutoDetect:          autoDetect,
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

func TestApplyCommonHeaders_GhostlaneClientHeaders(t *testing.T) {
	h := ghostlaneRequestHeaders(t, ghostlaneHappConfig(true), "Ghostlane/1.0.509 (olcbox)")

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
	for _, name := range happOnlyHeaders {
		if _, ok := h[http.CanonicalHeaderKey(name)]; ok {
			t.Errorf("%s = %q emitted to Ghostlane, want it Happ-only", name, h.Get(name))
		}
	}
}

func TestApplyCommonHeaders_GhostlaneKeepsEnabledRouting(t *testing.T) {
	gin.SetMode(gin.TestMode)

	controller := &SUBController{happConfig: ghostlaneHappConfig(true)}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/sub/test", nil)
	ctx.Request.Header.Set("User-Agent", "Ghostlane/1.0.509 (olcbox)")

	controller.ApplyCommonHeaders(ctx, "", "", "MyTitle", "", "", "", true, "happ://routing/onadd/existing-rules", true)

	h := recorder.Header()
	if got := h.Get("Routing-Enable"); got != "true" {
		t.Errorf("Routing-Enable = %q, want true when routing is enabled", got)
	}
	if got := h.Get("Hide-Settings"); got != "1" {
		t.Errorf("Hide-Settings = %q, want 1 when hideSettings is on", got)
	}
}

func TestApplyCommonHeaders_GhostlaneAutoDetectOff(t *testing.T) {
	h := ghostlaneRequestHeaders(t, ghostlaneHappConfig(false), "Ghostlane/1.0.509 (olcbox)")

	names := []string{"Routing-Enable", "Hide-Settings"}
	for name := range ghostlaneReadHeaders {
		names = append(names, name)
	}
	names = append(names, happOnlyHeaders...)
	for _, name := range names {
		if _, ok := h[http.CanonicalHeaderKey(name)]; ok {
			t.Errorf("%s = %q emitted to Ghostlane when AutoDetect is false", name, h.Get(name))
		}
	}
}

func TestApplyCommonHeaders_HappStillGetsHappOnlyHeaders(t *testing.T) {
	h := ghostlaneRequestHeaders(t, ghostlaneHappConfig(true), "Happ/1.2.0 (iPhone; iOS 17.5)")

	for name, want := range ghostlaneReadHeaders {
		if got := h.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for _, name := range happOnlyHeaders {
		if h.Get(name) == "" {
			t.Errorf("%s missing for Happ, want it set", name)
		}
	}
}
