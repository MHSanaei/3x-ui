package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/sub"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestClientGetBySubIDHTTP(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	clients := []model.ClientRecord{
		{Email: "alice@example.com", SubID: "shared_%", UUID: "alice-uuid", Enable: true},
		{Email: "bob@example.com", SubID: "shared_%", UUID: "bob-uuid", ExpiryTime: 1},
		{Email: "carol@example.com", SubID: "solo", Enable: true},
		{Email: "shared_%", SubID: "shared_extra", Enable: true},
	}
	for i := range clients {
		if err := db.Create(&clients[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&clients[1]).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{Tag: "lookup", Port: 443, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: clients[0].Id, InboundId: inbound.Id, FlowOverride: "xtls-rprx-vision"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: clients[0].Email, Up: 111, Down: 222}).Error; err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewClientController(router.Group("/panel/api/clients"))

	for _, tt := range []struct {
		name   string
		subID  string
		emails []string
	}{
		{"shared subscription includes disabled orphan", "shared_%", []string{"alice@example.com", "bob@example.com"}},
		{"single match", "solo", []string{"carol@example.com"}},
		{"missing subscription", "missing", nil},
		{"partial subscription is not a match", "shared", nil},
		{"wildcard is not a match", "%", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/clients/get/subId/"+url.PathEscape(tt.subID), nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
			var response struct {
				Success bool   `json:"success"`
				Msg     string `json:"msg"`
				Obj     []struct {
					Client      model.ClientRecord `json:"client"`
					InboundIDs  []int              `json:"inboundIds"`
					UsedTraffic int64              `json:"usedTraffic"`
				} `json:"obj"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if tt.emails == nil {
				if response.Success || !strings.Contains(response.Msg, gorm.ErrRecordNotFound.Error()) || response.Obj != nil {
					t.Fatalf("want record-not-found envelope, got %s", w.Body.String())
				}
				return
			}
			if !response.Success || len(response.Obj) != len(tt.emails) {
				t.Fatalf("want %d client payloads, got %s", len(tt.emails), w.Body.String())
			}
			for i, payload := range response.Obj {
				if payload.Client.Email != tt.emails[i] || payload.Client.SubID != tt.subID {
					t.Fatalf("client %d = %+v, want email %q and subId %q", i, payload.Client, tt.emails[i], tt.subID)
				}
				switch payload.Client.Email {
				case "alice@example.com":
					if payload.Client.UUID != "alice-uuid" || payload.Client.Flow != "xtls-rprx-vision" || payload.UsedTraffic != 333 || !reflect.DeepEqual(payload.InboundIDs, []int{inbound.Id}) {
						t.Fatalf("attached client payload = %+v", payload)
					}
				case "bob@example.com":
					if payload.Client.Enable || payload.Client.ExpiryTime != 1 || payload.Client.UUID != "bob-uuid" || len(payload.InboundIDs) != 0 {
						t.Fatalf("disabled orphan payload = %+v", payload)
					}
				}
			}
		})
	}
}

func TestClientGetBySubIDRequiresAdmin(t *testing.T) {
	router, api := newAPIAuthTestEngine(t)
	NewClientController(router.Group("/base/panel/api/clients", api.checkAPIAuth, api.enforceTokenScope))
	if err := database.GetDB().Create(&model.ClientRecord{Email: "private@example.com", SubID: "private-sub", UUID: "private-uuid"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
		if err := database.GetDB().Create(&model.ApiToken{Name: scope, Token: crypto.HashTokenSHA256(scope), Enabled: true, Scope: scope}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		scope string
		code  int
	}{
		{"", http.StatusUnauthorized},
		{model.ApiScopeMonitor, http.StatusForbidden},
		{model.ApiScopeNodeSync, http.StatusForbidden},
		{model.ApiScopeNodeAdmin, http.StatusForbidden},
		{model.ApiScopeAdmin, http.StatusOK},
	} {
		t.Run("scope="+tt.scope, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/base/panel/api/clients/get/subId/private-sub", nil)
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
			if tt.scope != "" {
				req.Header.Set("Authorization", "Bearer "+tt.scope)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tt.code {
				t.Fatalf("status = %d, want %d, body = %s", w.Code, tt.code, w.Body.String())
			}
			hasCredentials := strings.Contains(w.Body.String(), "private-uuid")
			if hasCredentials != (tt.code == http.StatusOK) {
				t.Fatalf("unexpected credential access: %s", w.Body.String())
			}
		})
	}
}

func TestClientQueryAliasTokenScopes(t *testing.T) {
	router, api := newAPIAuthTestEngine(t)
	NewClientController(router.Group("/base/panel/api/clients", api.checkAPIAuth, api.enforceTokenScope))
	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
		if err := database.GetDB().Create(&model.ApiToken{Name: scope, Token: crypto.HashTokenSHA256(scope), Enabled: true, Scope: scope}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "get"},
		{http.MethodPost, "update"},
		{http.MethodPost, "del"},
	} {
		for _, scope := range []string{"", model.ApiScopeAdmin, model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
			t.Run(route.path+"/scope="+scope, func(t *testing.T) {
				req := httptest.NewRequest(route.method, "/base/panel/api/clients/"+route.path+"?email=missing", strings.NewReader(`{"email":"restored-client"}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Requested-With", "XMLHttpRequest")
				if scope != "" {
					req.Header.Set("Authorization", "Bearer "+scope)
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				want := http.StatusOK
				if scope == "" {
					want = http.StatusUnauthorized
				} else if scope == model.ApiScopeMonitor || (route.method == http.MethodGet && scope != model.ApiScopeAdmin) {
					want = http.StatusForbidden
				}
				if w.Code != want {
					t.Fatalf("status = %d, want %d, body = %s", w.Code, want, w.Body.String())
				}
			})
		}
	}
}

func TestClientGetMatchesSubIdAndTgIdPayloadShape(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "client_payload_parity.db"))
	db := database.GetDB()

	rec := model.ClientRecord{
		Email:  "ParityUser@example.com",
		SubID:  "parity-sub-1",
		TgID:   99887766,
		UUID:   "11111111-2222-4333-8444-555555555555",
		Enable: true,
	}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	vless := model.Inbound{Tag: "p-vless", Port: 25001, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	wg := model.Inbound{
		Tag:      "p-wg",
		Port:     25002,
		Protocol: model.WireGuard,
		Settings: `{"secretKey":"k","clients":[{"email":"parityuser@example.com","allowedIPs":["10.9.0.2/32"]}]}`,
	}
	if err := db.Create(&vless).Error; err != nil {
		t.Fatalf("create vless: %v", err)
	}
	if err := db.Create(&wg).Error; err != nil {
		t.Fatalf("create wg: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: vless.Id, FlowOverride: "xtls-rprx-vision"}).Error; err != nil {
		t.Fatalf("link vless: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: wg.Id}).Error; err != nil {
		t.Fatalf("link wg: %v", err)
	}
	if err := db.Create(&model.ClientExternalLink{ClientId: rec.Id, Kind: "link", Value: "vless://a@b:443", SortIndex: 1}).Error; err != nil {
		t.Fatalf("create ext link: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: rec.Email, Up: 400, Down: 600}).Error; err != nil {
		t.Fatalf("create traffic: %v", err)
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewClientController(router.Group("/panel/api/clients"))

	fetch := func(path string) json.RawMessage {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, body = %s", path, w.Code, w.Body.String())
		}
		var env struct {
			Success bool            `json:"success"`
			Obj     json.RawMessage `json:"obj"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || !env.Success {
			t.Fatalf("GET %s unexpected envelope: %s", path, w.Body.String())
		}
		return env.Obj
	}

	singleRaw := fetch("/panel/api/clients/get/" + url.PathEscape(rec.Email))
	subRaw := fetch("/panel/api/clients/get/subId/" + rec.SubID)
	tgRaw := fetch("/panel/api/clients/get/tgId/99887766")

	var singleObj map[string]any
	if err := json.Unmarshal(singleRaw, &singleObj); err != nil {
		t.Fatalf("unmarshal single: %v", err)
	}
	var subList, tgList []map[string]any
	if err := json.Unmarshal(subRaw, &subList); err != nil || len(subList) != 1 {
		t.Fatalf("unmarshal subId list = (%v, %v)", subList, err)
	}
	if err := json.Unmarshal(tgRaw, &tgList); err != nil || len(tgList) != 1 {
		t.Fatalf("unmarshal tgId list = (%v, %v)", tgList, err)
	}

	if !reflect.DeepEqual(singleObj, subList[0]) {
		t.Fatalf("/get payload differs from /get/subId:\nget:   %s\nsubId: %s", singleRaw, subRaw)
	}
	if !reflect.DeepEqual(singleObj, tgList[0]) {
		t.Fatalf("/get payload differs from /get/tgId:\nget:  %s\ntgId: %s", singleRaw, tgRaw)
	}
	allowed, _ := singleObj["tunnelAllowedIPs"].(map[string]any)
	if len(allowed) != 1 {
		t.Fatalf("tunnelAllowedIPs = %v, want 1 case-insensitive match", singleObj["tunnelAllowedIPs"])
	}
}

// TestClientGetListsItsTunnelEndpoints: the clients page builds the WireGuard configs from this answer, so
// it must hold the host the rules of the client choose.
func TestClientGetListsItsTunnelEndpoints(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "client_tunnel_endpoints.db"))
	db := database.GetDB()
	service.RegisterSubLinkProvider(sub.NewLinkProvider())
	t.Cleanup(func() { service.RegisterSubLinkProvider(nil) })

	wg := model.Inbound{Tag: "wg", Port: 25002, Enable: true, Protocol: model.WireGuard, Settings: `{"secretKey":"k","clients":[]}`}
	bare := model.Inbound{Tag: "bare", Port: 25003, Enable: true, Protocol: model.WireGuard, Settings: `{"secretKey":"k","clients":[]}`}
	for _, inbound := range []*model.Inbound{&wg, &bare} {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
	}
	own := model.Host{InboundId: wg.Id, GroupId: "own", Address: "own.example", Port: 443}
	other := model.Host{InboundId: wg.Id, GroupId: "other", Address: "other.example"}
	for _, host := range []*model.Host{&own, &other} {
		if err := db.Create(host).Error; err != nil {
			t.Fatal(err)
		}
	}
	rec := model.ClientRecord{Email: "tunnel@example.com", SubID: "tunnel", Enable: true, ClientHostRuleIds: []int{own.Id}}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{wg.Id, bare.Id} {
		if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: id}).Error; err != nil {
			t.Fatal(err)
		}
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewClientController(router.Group("/panel/api/clients"))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/clients/get/"+url.PathEscape(rec.Email), nil))
	var answer struct {
		Obj struct {
			TunnelEndpoints map[int][]service.TunnelEndpoint `json:"tunnelEndpoints"`
		} `json:"obj"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	want := map[int][]service.TunnelEndpoint{wg.Id: {{Dest: "own.example", Port: 443}}}
	if !reflect.DeepEqual(answer.Obj.TunnelEndpoints, want) {
		t.Fatalf("tunnelEndpoints = %v, want %v; body = %s", answer.Obj.TunnelEndpoints, want, w.Body.String())
	}
}
