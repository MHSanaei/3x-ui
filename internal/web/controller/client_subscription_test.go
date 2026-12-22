package controller

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/sub"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func setSubscriptionTestSetting(t *testing.T, key, value string) {
	t.Helper()
	var setting model.Setting
	if err := database.GetDB().Where("key = ?", key).
		Assign(model.Setting{Value: value}).
		FirstOrCreate(&setting, model.Setting{Key: key}).Error; err != nil {
		t.Fatalf("seed setting %s=%q: %v", key, value, err)
	}
}

func freeControllerSubPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func seedControllerSubClient(t *testing.T, subID, email string, hwidLimit int) {
	t.Helper()
	settings, _ := json.Marshal(map[string]any{
		"clients": []map[string]any{{
			"id":     "11111111-2222-4333-8444-555555555555",
			"email":  email,
			"enable": true,
			"subId":  subID,
		}},
		"decryption": "none",
	})
	ib := &model.Inbound{
		UserId:         1,
		Enable:         true,
		Remark:         "ctrl-sub-" + email,
		Tag:            "ctrl-sub-" + email,
		Listen:         "",
		Port:           44310,
		Protocol:       model.VLESS,
		Settings:       string(settings),
		StreamSettings: `{"network":"tcp","security":"none"}`,
		Sniffing:       `{"enabled":true}`,
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	cs := &service.ClientService{}
	if err := cs.SyncInbound(database.GetDB(), ib.Id, []model.Client{{
		ID:     "11111111-2222-4333-8444-555555555555",
		Email:  email,
		Enable: true,
		SubID:  subID,
	}}); err != nil {
		t.Fatalf("sync inbound client: %v", err)
	}
	if err := database.GetDB().Create(&xray.ClientTraffic{
		InboundId: ib.Id,
		Enable:    true,
		Email:     email,
	}).Error; err != nil {
		t.Fatalf("create traffic: %v", err)
	}
	if hwidLimit > 0 {
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("sub_id = ?", subID).
			Update("limit_hwid", hwidLimit).Error; err != nil {
			t.Fatalf("set limit_hwid: %v", err)
		}
	}
}

func mintSubscriptionTestToken(t *testing.T, name, scope string) string {
	t.Helper()
	plain := "sub-dl-token-" + name + "-" + scope
	if err := database.GetDB().Create(&model.ApiToken{
		Name:    name,
		Token:   crypto.HashTokenSHA256(plain),
		Enabled: true,
		Scope:   scope,
	}).Error; err != nil {
		t.Fatalf("seed %s token: %v", scope, err)
	}
	return plain
}

type subscriptionDownloadFixture struct {
	engine     *gin.Engine
	subServer  *sub.Server
	adminToken string
	subPort    int
}

func newSubscriptionDownloadFixture(t *testing.T, overrides map[string]string) *subscriptionDownloadFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	engine := gin.New()
	engine.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("sub-dl-test-secret"))))
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	auth := &APIController{}
	engine.GET("/test-login", func(c *gin.Context) {
		u, err := auth.userService.GetFirstUser()
		if err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		if err := session.SetLoginUser(c, u); err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusOK)
	})
	clients := engine.Group("/panel/api/clients", auth.checkAPIAuth, auth.enforceTokenScope)
	NewClientController(clients)

	port := freeControllerSubPort(t)
	settings := map[string]string{
		"subEnable":      "true",
		"subListen":      "127.0.0.1",
		"subPort":        strconv.Itoa(port),
		"subPath":        "/sub/",
		"subJsonEnable":  "true",
		"subJsonPath":    "/json/",
		"subClashEnable": "true",
		"subClashPath":   "/clash/",
		"subEncrypt":     "true",
		"subDomain":      "",
		"subURI":         "",
		"subJsonURI":     "",
		"subClashURI":    "",
		"subCertFile":    "",
		"subKeyFile":     "",
	}
	for k, v := range overrides {
		settings[k] = v
	}
	for k, v := range settings {
		setSubscriptionTestSetting(t, k, v)
	}
	service.InvalidateSettingsCache()

	prevSub := global.GetSubServer()
	srv := sub.NewServer()
	if err := srv.Start(); err != nil {
		t.Fatalf("start sub server: %v", err)
	}
	global.SetSubServer(srv)
	t.Cleanup(func() {
		global.SetSubServer(prevSub)
		_ = srv.Stop()
	})

	plain := mintSubscriptionTestToken(t, "sub-dl-admin", model.ApiScopeAdmin)
	return &subscriptionDownloadFixture{
		engine:     engine,
		subServer:  srv,
		adminToken: plain,
		subPort:    port,
	}
}

type subscriptionDownloadTestResponse struct {
	Success bool                 `json:"success"`
	Msg     string               `json:"msg"`
	Obj     *subscriptionPayload `json:"obj"`
}

func assertNoStoreHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Cache-Control"); got != "no-store, no-cache, must-revalidate" {
		t.Fatalf("Cache-Control = %q, want no-store, no-cache, must-revalidate", got)
	}
	if got := rec.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}
	if got := rec.Header().Get("Expires"); got != "0" {
		t.Fatalf("Expires = %q, want 0", got)
	}
}

func doDownloadRequest(t *testing.T, engine *gin.Engine, rawPath, token string, https bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, rawPath, nil)
	req.Host = "panel.example.test:2053"
	if https {
		req.TLS = &tls.ConnectionState{}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

func decodeDownloadResponse(t *testing.T, rec *httptest.ResponseRecorder) subscriptionDownloadTestResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var resp subscriptionDownloadTestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %s: %v", rec.Body.String(), err)
	}
	return resp
}

func TestDownloadSubscription_HTTPSPanelOverHTTPSubListener(t *testing.T) {
	f := newSubscriptionDownloadFixture(t, nil)
	seedControllerSubClient(t, "abcdef1234567890", "https-panel@e", 0)

	for _, tc := range []struct {
		format string
		check  func(t *testing.T, content string)
	}{
		{
			format: "standard",
			check: func(t *testing.T, content string) {
				raw, err := base64.StdEncoding.DecodeString(content)
				if err != nil {
					t.Fatalf("base64 decode: %v", err)
				}
				if !strings.Contains(string(raw), "vless://") || !strings.Contains(string(raw), "@panel.example.test:44310") {
					t.Fatalf("unexpected standard payload: %q", string(raw))
				}
			},
		},
		{
			format: "json",
			check: func(t *testing.T, content string) {
				if !strings.Contains(content, `"outbounds"`) || !strings.Contains(content, "panel.example.test") {
					t.Fatalf("unexpected json payload: %s", content)
				}
			},
		},
		{
			format: "clash",
			check: func(t *testing.T, content string) {
				if !strings.Contains(content, "proxies:") || !strings.Contains(content, "panel.example.test") {
					t.Fatalf("unexpected clash payload: %s", content)
				}
			},
		},
	} {
		t.Run(tc.format, func(t *testing.T) {
			rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/abcdef1234567890?format="+tc.format, f.adminToken, true)
			assertNoStoreHeaders(t, rec)
			resp := decodeDownloadResponse(t, rec)
			if !resp.Success || resp.Obj == nil || resp.Obj.Content == "" {
				t.Fatalf("%s download failed: %+v", tc.format, resp)
			}
			tc.check(t, resp.Obj.Content)
		})
	}
}

func TestDownloadSubscription_AuthAndTokenScopes(t *testing.T) {
	f := newSubscriptionDownloadFixture(t, nil)
	seedControllerSubClient(t, "scope-sub-1", "scope@e", 0)

	// Anonymous request is denied.
	rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/scope-sub-1?format=standard", "", true)
	if rec.Code == http.StatusOK {
		t.Fatalf("anonymous download unexpectedly returned 200: %s", rec.Body.String())
	}

	// Restricted scopes are denied; admin token and logged-in session succeed.
	for _, scope := range []string{model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
		tok := mintSubscriptionTestToken(t, "tok-"+scope, scope)
		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/scope-sub-1?format=standard", tok, true)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("scope %s got HTTP %d, want 403", scope, rec.Code)
		}
	}

	rec = doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/scope-sub-1?format=standard", f.adminToken, true)
	assertNoStoreHeaders(t, rec)
	resp := decodeDownloadResponse(t, rec)
	if !resp.Success || resp.Obj == nil || resp.Obj.Content == "" {
		t.Fatalf("admin token download failed: %+v", resp)
	}

	// Session cookie authentication also succeeds.
	loginRec := httptest.NewRecorder()
	f.engine.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/test-login", nil))
	if loginRec.Code != http.StatusOK {
		t.Fatalf("test-login HTTP %d", loginRec.Code)
	}
	sessReq := httptest.NewRequest(http.MethodGet, "/panel/api/clients/subscription/download/scope-sub-1?format=standard", nil)
	sessReq.Host = "panel.example.test:2053"
	sessReq.TLS = &tls.ConnectionState{}
	for _, ck := range loginRec.Result().Cookies() {
		sessReq.AddCookie(ck)
	}
	sessRec := httptest.NewRecorder()
	f.engine.ServeHTTP(sessRec, sessReq)
	assertNoStoreHeaders(t, sessRec)
	sessResp := decodeDownloadResponse(t, sessRec)
	if !sessResp.Success || sessResp.Obj == nil || sessResp.Obj.Content == "" {
		t.Fatalf("session download failed: %+v", sessResp)
	}
}

func TestDownloadSubscription_SubIDValidationAndNoStoreOnErrors(t *testing.T) {
	f := newSubscriptionDownloadFixture(t, map[string]string{"subEncrypt": "false"})

	validIDs := []string{
		"123e4567-e89b-12d3-a456-426614174000",
		"custom-client-id.with-dots_and-a-very-long-suffix-0123456789",
		"user.sub.1",
	}
	for i, id := range validIDs {
		seedControllerSubClient(t, id, fmt.Sprintf("valid-%d@e", i), 0)
		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/"+url.PathEscape(id)+"?format=standard", f.adminToken, true)
		assertNoStoreHeaders(t, rec)
		resp := decodeDownloadResponse(t, rec)
		if !resp.Success || resp.Obj == nil || !strings.Contains(resp.Obj.Content, "vless://") {
			t.Fatalf("valid subId %q rejected: %+v", id, resp)
		}
	}

	// Encoded dot segments, slashes, backslashes, whitespace and control chars are rejected with no-store.
	badRawSegments := []string{"%2e", "%2e%2e", "a%2fb", "a%5cb", "a%20b", "a%07b"}
	for _, seg := range badRawSegments {
		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/"+seg+"?format=standard", f.adminToken, true)
		if rec.Code == http.StatusOK {
			assertNoStoreHeaders(t, rec)
			resp := decodeDownloadResponse(t, rec)
			if resp.Success || resp.Obj != nil {
				t.Fatalf("bad segment %q succeeded: %+v", seg, resp)
			}
		}
	}
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a b", "a\x00b"} {
		if service.SubIDValid(bad) {
			t.Fatalf("SubIDValid(%q) = true, want false", bad)
		}
	}

	// Every handler error path carries no-store headers and returns success:false.
	t.Run("unsupported format", func(t *testing.T) {
		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/user.sub.1?format=xml", f.adminToken, true)
		assertNoStoreHeaders(t, rec)
		resp := decodeDownloadResponse(t, rec)
		if resp.Success || resp.Obj != nil {
			t.Fatalf("unsupported format succeeded: %+v", resp)
		}
	})

	t.Run("unknown subId", func(t *testing.T) {
		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/no-such-client?format=standard", f.adminToken, true)
		assertNoStoreHeaders(t, rec)
		resp := decodeDownloadResponse(t, rec)
		if resp.Success || resp.Obj != nil {
			t.Fatalf("unknown subId succeeded: %+v", resp)
		}
	})

	t.Run("hwid denied", func(t *testing.T) {
		seedControllerSubClient(t, "hwid-denied-1", "hwid-denied@e", 1)
		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/hwid-denied-1?format=standard", f.adminToken, true)
		assertNoStoreHeaders(t, rec)
		resp := decodeDownloadResponse(t, rec)
		if resp.Success || resp.Obj != nil || !strings.Contains(resp.Msg, "HWID") {
			t.Fatalf("hwid denied = %+v, want clear HWID failure", resp)
		}
	})

	t.Run("disabled subServer never contacts saved port", func(t *testing.T) {
		var hits atomic.Int32
		unrelated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(unrelated.Close)
		parsed, _ := url.Parse(unrelated.URL)
		_, p, _ := net.SplitHostPort(parsed.Host)

		setSubscriptionTestSetting(t, "subEnable", "false")
		setSubscriptionTestSetting(t, "subPort", p)
		service.InvalidateSettingsCache()

		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/user.sub.1?format=standard", f.adminToken, true)
		assertNoStoreHeaders(t, rec)
		resp := decodeDownloadResponse(t, rec)
		if resp.Success || resp.Obj != nil {
			t.Fatalf("disabled subEnable succeeded: %+v", resp)
		}
		if hits.Load() != 0 {
			t.Fatalf("disabled download contacted unrelated listener %d times", hits.Load())
		}
	})

	t.Run("stopped or nil subServer fails safely with no-store", func(t *testing.T) {
		setSubscriptionTestSetting(t, "subEnable", "true")
		service.InvalidateSettingsCache()
		_ = f.subServer.Stop()

		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/user.sub.1?format=standard", f.adminToken, true)
		assertNoStoreHeaders(t, rec)
		resp := decodeDownloadResponse(t, rec)
		if resp.Success || resp.Obj != nil {
			t.Fatalf("stopped subServer succeeded: %+v", resp)
		}

		global.SetSubServer(nil)
		rec = doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/user.sub.1?format=standard", f.adminToken, true)
		assertNoStoreHeaders(t, rec)
		resp = decodeDownloadResponse(t, rec)
		if resp.Success || resp.Obj != nil {
			t.Fatalf("nil subServer succeeded: %+v", resp)
		}
	})
}

func TestDownloadSubscription_ConfiguredPerFormatURIsAndSubDomain(t *testing.T) {
	f := newSubscriptionDownloadFixture(t, map[string]string{
		"subEncrypt":  "false",
		"subDomain":   "backend.internal.test",
		"subURI":      "https://public-sub.example.test:8443/prefix/sub/",
		"subJsonURI":  "https://public-json.example.test:9443/prefix/json/",
		"subClashURI": "https://[2001:db8::1]:8443/prefix/clash/",
	})
	seedControllerSubClient(t, "custom-uri-sub", "custom-uri@e", 0)

	cases := []struct {
		format   string
		wantHost string
	}{
		{format: "standard", wantHost: "@public-sub.example.test:44310"},
		{format: "json", wantHost: "public-json.example.test"},
		{format: "clash", wantHost: "2001:db8::1"},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/custom-uri-sub?format="+tc.format, f.adminToken, true)
			assertNoStoreHeaders(t, rec)
			resp := decodeDownloadResponse(t, rec)
			if !resp.Success || resp.Obj == nil || !strings.Contains(resp.Obj.Content, tc.wantHost) {
				t.Fatalf("%s download = %+v, want %q", tc.format, resp, tc.wantHost)
			}
		})
	}
}
