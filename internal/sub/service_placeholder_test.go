package sub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func seedPlaceholderSubscriber(t *testing.T, subID, email string, enabled bool, expiryMs, total, up, down int64) {
	t.Helper()
	db := database.GetDB()
	uuid := "uuid-" + subID
	settings := fmt.Sprintf(
		`{"clients":[{"id":%q,"email":%q,"subId":%q,"enable":%t,"expiryTime":%d,"totalGB":%d}],"decryption":"none"}`,
		uuid, email, subID, enabled, expiryMs, total)
	ib := &model.Inbound{
		UserId: 1, Tag: subID, Enable: true, Listen: "203.0.113.5", Port: 4443,
		Protocol: model.VLESS, Remark: subID, Settings: settings,
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	rec := &model.ClientRecord{Email: email, SubID: subID, UUID: uuid, Enable: enabled, ExpiryTime: expiryMs, TotalGB: total}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	// The clients table defaults enable to true, so a disabled row must be written explicitly.
	if !enabled {
		if err := db.Model(rec).Update("enable", false).Error; err != nil {
			t.Fatalf("disable client: %v", err)
		}
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}).Error; err != nil {
		t.Fatalf("seed client inbound: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: email, Up: up, Down: down, Total: total, ExpiryTime: expiryMs, Enable: enabled}).Error; err != nil {
		t.Fatalf("seed traffic: %v", err)
	}
}

func placeholderRemarkFromLink(t *testing.T, link string) string {
	t.Helper()
	const prefix = "socks://127.0.0.1:1080#"
	if !strings.HasPrefix(link, prefix) {
		t.Fatalf("link = %q, want placeholder socks link", link)
	}
	remark, err := url.QueryUnescape(strings.TrimPrefix(link, prefix))
	if err != nil {
		t.Fatalf("decode placeholder remark: %v", err)
	}
	return remark
}

func TestSubService_Placeholder_ReplacesBlockedLinksWithMessage(t *testing.T) {
	expiredAt := time.Now().Add(-2 * time.Hour).UnixMilli()
	cases := []struct {
		name        string
		enabled     bool
		expiryMs    int64
		total, up   int64
		down        int64
		templateKey string
		template    string
		wantRemark  string
	}{
		{
			name: "expired", enabled: true, expiryMs: expiredAt,
			templateKey: "subPlaceholderExpiredTemplate", template: "⛔ {{EMAIL}} | Subscription expired",
			wantRemark: "⛔ exp@test.com | Subscription expired",
		},
		{
			name: "traffic depleted", enabled: true, total: 1000, up: 600, down: 400,
			templateKey: "subPlaceholderDepletedTemplate", template: "🚫 {{EMAIL}} | Traffic depleted",
			wantRemark: "🚫 exp@test.com | Traffic depleted",
		},
		{
			name: "disabled", enabled: false,
			templateKey: "subPlaceholderDisabledTemplate", template: "⛔ {{EMAIL}} | Subscription disabled",
			wantRemark: "⛔ exp@test.com | Subscription disabled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedSubDB(t)
			seedPlaceholderSubscriber(t, "sub-placeholder", "exp@test.com", tc.enabled, tc.expiryMs, tc.total, tc.up, tc.down)
			seedRenderSettings(t,
				model.Setting{Key: "subPlaceholderEnable", Value: "true"},
				model.Setting{Key: tc.templateKey, Value: tc.template},
			)

			svc := NewSubService("{{EMAIL}}")
			svc.subscriptionBody = true
			links, _, _, _, err := svc.GetSubs("sub-placeholder", "sub.example.com")
			if err != nil {
				t.Fatalf("GetSubs: %v", err)
			}
			if len(links) != 1 {
				t.Fatalf("blocked subscription must contain only the placeholder, got %d links: %v", len(links), links)
			}
			if got := placeholderRemarkFromLink(t, links[0]); got != tc.wantRemark {
				t.Fatalf("placeholder remark = %q, want %q", got, tc.wantRemark)
			}
		})
	}
}

func TestSubService_Placeholder_LeavesActiveSubscriptionUntouched(t *testing.T) {
	seedSubDB(t)
	seedPlaceholderSubscriber(t, "sub-active-placeholder", "ok@test.com", true, 0, 1000, 100, 100)
	seedRenderSettings(t, model.Setting{Key: "subPlaceholderEnable", Value: "true"})

	svc := NewSubService("{{EMAIL}}")
	svc.subscriptionBody = true
	links, _, _, _, err := svc.GetSubs("sub-active-placeholder", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if len(links) != 1 || !strings.HasPrefix(links[0], "vless://") {
		t.Fatalf("active subscription links = %v, want one real vless config", links)
	}
}

func TestSubService_Placeholder_DisabledByDefaultKeepsExpiredLinks(t *testing.T) {
	seedSubDB(t)
	seedPlaceholderSubscriber(t, "sub-expired", "exp@test.com", true, time.Now().Add(-time.Hour).UnixMilli(), 0, 0, 0)

	svc := NewSubService("{{EMAIL}}")
	svc.subscriptionBody = true
	links, _, _, _, err := svc.GetSubs("sub-expired", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if len(links) != 1 || !strings.HasPrefix(links[0], "vless://") {
		t.Fatalf("placeholder must be opt-in: links = %v", links)
	}
}

func TestSubService_Placeholder_TakesPrecedenceOverInfoNode(t *testing.T) {
	seedSubDB(t)
	seedPlaceholderSubscriber(t, "sub-both", "exp@test.com", true, time.Now().Add(-time.Hour).UnixMilli(), 0, 0, 0)
	seedRenderSettings(t,
		model.Setting{Key: "subPlaceholderEnable", Value: "true"},
		model.Setting{Key: "subPlaceholderExpiredTemplate", Value: "placeholder wins"},
		model.Setting{Key: "subInfoNodeEnable", Value: "true"},
		model.Setting{Key: "subExpiredTemplate", Value: "info node loses"},
	)

	svc := NewSubService("{{EMAIL}}")
	svc.subscriptionBody = true
	links, _, _, _, err := svc.GetSubs("sub-both", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if len(links) != 1 {
		t.Fatalf("links = %v, want one placeholder", links)
	}
	if got := placeholderRemarkFromLink(t, links[0]); got != "placeholder wins" {
		t.Fatalf("remark = %q, want the placeholder remark", got)
	}
}

func TestSubService_Placeholder_PanelExportsKeepRealLinks(t *testing.T) {
	seedSubDB(t)
	seedPlaceholderSubscriber(t, "sub-export", "exp@test.com", true, time.Now().Add(-time.Hour).UnixMilli(), 0, 0, 0)
	seedRenderSettings(t, model.Setting{Key: "subPlaceholderEnable", Value: "true"})

	svc := NewSubService("{{EMAIL}}")
	links, _, _, _, err := svc.GetSubs("sub-export", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if len(links) != 1 || !strings.HasPrefix(links[0], "vless://") {
		t.Fatalf("panel link export must keep the real config: %v", links)
	}
}

func TestSubJson_Placeholder_ReplacesConfigs(t *testing.T) {
	seedSubDB(t)
	seedPlaceholderSubscriber(t, "sub-json-placeholder", "exp@test.com", true, time.Now().Add(-time.Hour).UnixMilli(), 0, 0, 0)
	seedRenderSettings(t,
		model.Setting{Key: "subPlaceholderEnable", Value: "true"},
		model.Setting{Key: "subPlaceholderExpiredTemplate", Value: "⛔ {{EMAIL}} | Subscription expired"},
	)

	svc := NewSubService("{{EMAIL}}")
	jsonSvc := NewSubJsonService("", "", "", "", svc)
	out, _, err := jsonSvc.GetJson("sub-json-placeholder", "sub.example.com", false)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	if !strings.Contains(out, "Subscription expired") {
		t.Fatalf("JSON subscription lacks the placeholder message: %s", out)
	}
	if strings.Contains(out, `"protocol": "vless"`) || strings.Contains(out, `"protocol":"vless"`) {
		t.Fatalf("JSON subscription still contains a real config: %s", out)
	}
}

func TestSubClash_Placeholder_ReplacesConfigs(t *testing.T) {
	seedSubDB(t)
	seedPlaceholderSubscriber(t, "sub-clash-placeholder", "exp@test.com", true, time.Now().Add(-time.Hour).UnixMilli(), 0, 0, 0)
	seedRenderSettings(t,
		model.Setting{Key: "subPlaceholderEnable", Value: "true"},
		model.Setting{Key: "subPlaceholderExpiredTemplate", Value: "⛔ {{EMAIL}} | Subscription expired"},
	)

	svc := NewSubService("{{EMAIL}}")
	clash := NewSubClashService(false, "", false, svc)
	out, _, err := clash.GetClash("sub-clash-placeholder", "sub.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	if !strings.Contains(out, "Subscription expired") {
		t.Fatalf("Clash subscription lacks the placeholder message: %s", out)
	}
	if strings.Contains(out, "type: vless") {
		t.Fatalf("Clash subscription still contains a real config: %s", out)
	}
}

func TestSubPage_Placeholder_ReplacesConfigListWithMessage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedPlaceholderSubscriber(t, "sub-page-placeholder", "exp@test.com", true, time.Now().Add(-time.Hour).UnixMilli(), 0, 0, 0)
	seedRenderSettings(t,
		model.Setting{Key: "subPlaceholderEnable", Value: "true"},
		model.Setting{Key: "subPlaceholderExpiredTemplate", Value: "⛔ {{EMAIL}} | Subscription expired"},
	)
	oldDistFS := distFS
	distFS = testDistFS
	t.Cleanup(func() { distFS = oldDistFS })

	router := newSubscriptionTestRouter(subscriptionTestRouterConfig{})
	req := httptest.NewRequest(http.MethodGet, "/sub/sub-page-placeholder?format=info", nil)
	req.Host = "sub.example.com"
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("info status = %d, body = %s", w.Code, w.Body.String())
	}
	var info map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("info body is not JSON: %v, body = %s", err, w.Body.String())
	}
	if info["placeholderMessage"] != "⛔ exp@test.com | Subscription expired" {
		t.Fatalf("placeholderMessage = %v", info["placeholderMessage"])
	}

	req = httptest.NewRequest(http.MethodGet, "/sub/sub-page-placeholder", nil)
	req.Host = "sub.example.com"
	req.Header.Set("Accept", "text/html")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("page status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Subscription expired") {
		t.Fatalf("page payload lacks the placeholder message: %s", w.Body.String())
	}
}
