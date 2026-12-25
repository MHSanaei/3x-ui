package controller

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	yaml "github.com/goccy/go-yaml"
	"gorm.io/gorm"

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
	return doDownloadRequestWithHost(t, engine, rawPath, token, https, "panel.example.test:2053")
}

func doDownloadRequestWithHost(t *testing.T, engine *gin.Engine, rawPath, token string, https bool, host string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, rawPath, nil)
	req.Host = host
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

func decodedDownloadAddress(t *testing.T, format subscriptionFormat, content string) (string, int) {
	t.Helper()
	switch format {
	case subscriptionFormatStandard:
		raw := content
		if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(content)); err == nil && strings.Contains(string(decoded), "://") {
			raw = string(decoded)
		}
		line := strings.Split(strings.TrimSpace(raw), "\n")[0]
		parsed, err := url.Parse(line)
		if err != nil || parsed.Hostname() == "" {
			t.Fatalf("parse standard download link %q: %v", line, err)
		}
		port, _ := strconv.Atoi(parsed.Port())
		return parsed.Hostname(), port
	case subscriptionFormatJSON:
		var doc struct {
			Outbounds []struct {
				Settings struct {
					Address string `json:"address"`
					Port    int    `json:"port"`
				} `json:"settings"`
			} `json:"outbounds"`
		}
		if err := json.Unmarshal([]byte(content), &doc); err != nil || len(doc.Outbounds) == 0 {
			t.Fatalf("parse JSON download: len=%d err=%v", len(doc.Outbounds), err)
		}
		return doc.Outbounds[0].Settings.Address, doc.Outbounds[0].Settings.Port
	case subscriptionFormatClash:
		var doc struct {
			Proxies []struct {
				Server string `yaml:"server"`
				Port   int    `yaml:"port"`
			} `yaml:"proxies"`
		}
		if err := yaml.Unmarshal([]byte(content), &doc); err != nil || len(doc.Proxies) == 0 {
			t.Fatalf("parse Clash download: len=%d err=%v", len(doc.Proxies), err)
		}
		return doc.Proxies[0].Server, doc.Proxies[0].Port
	default:
		t.Fatalf("unknown format %q", format)
		return "", 0
	}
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
		{format: "standard", wantHost: "public-sub.example.test"},
		{format: "json", wantHost: "public-json.example.test"},
		{format: "clash", wantHost: "2001:db8::1"},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/custom-uri-sub?format="+tc.format, f.adminToken, true)
			assertNoStoreHeaders(t, rec)
			resp := decodeDownloadResponse(t, rec)
			if !resp.Success || resp.Obj == nil {
				t.Fatalf("%s download = %+v", tc.format, resp)
			}
			host, port := decodedDownloadAddress(t, subscriptionFormat(tc.format), resp.Obj.Content)
			if host != tc.wantHost || port != 44310 {
				t.Fatalf("%s download address = %s:%d, want %s:44310", tc.format, host, port, tc.wantHost)
			}
		})
	}
}

func TestDownloadSubscription_DerivedHostKeepsConfiguredPublicPrecedence(t *testing.T) {
	cases := []struct {
		name          string
		overrides     map[string]string
		wantHost      string
		publicReqHost string
	}{
		{
			name:          "web domain beats alternate request host",
			overrides:     map[string]string{"subEncrypt": "false", "webDomain": "proxy.example.test"},
			wantHost:      "proxy.example.test",
			publicReqHost: "alternate.example.test:2053",
		},
		{
			name:          "sub domain beats alternate request host",
			overrides:     map[string]string{"subEncrypt": "false", "subDomain": "sub.example.test"},
			wantHost:      "sub.example.test",
			publicReqHost: "sub.example.test:2053",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSubscriptionDownloadFixture(t, tc.overrides)
			seedControllerSubClient(t, "derived-host-sub", "derived-host@e", 0)
			publicPaths := map[subscriptionFormat]string{
				subscriptionFormatStandard: "/sub/",
				subscriptionFormatJSON:     "/json/",
				subscriptionFormatClash:    "/clash/",
			}
			for _, format := range []subscriptionFormat{subscriptionFormatStandard, subscriptionFormatJSON, subscriptionFormatClash} {
				t.Run(string(format), func(t *testing.T) {
					rec := doDownloadRequestWithHost(t, f.engine,
						"/panel/api/clients/subscription/download/derived-host-sub?format="+string(format),
						f.adminToken, true, "alternate.example.test:2053")
					assertNoStoreHeaders(t, rec)
					resp := decodeDownloadResponse(t, rec)
					if !resp.Success || resp.Obj == nil {
						t.Fatalf("download failed: %+v", resp)
					}
					gotHost, gotPort := decodedDownloadAddress(t, format, resp.Obj.Content)
					if gotHost != tc.wantHost || gotPort != 44310 {
						t.Fatalf("download address = %s:%d, want %s:44310", gotHost, gotPort, tc.wantHost)
					}

					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
						fmt.Sprintf("http://127.0.0.1:%d%sderived-host-sub", f.subPort, publicPaths[format]), nil)
					if err != nil {
						t.Fatalf("public request: %v", err)
					}
					req.Host = tc.publicReqHost
					publicResp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatalf("public request: %v", err)
					}
					body, readErr := io.ReadAll(publicResp.Body)
					_ = publicResp.Body.Close()
					if readErr != nil || publicResp.StatusCode != http.StatusOK {
						t.Fatalf("public status=%d readErr=%v", publicResp.StatusCode, readErr)
					}
					publicHost, publicPort := decodedDownloadAddress(t, format, string(body))
					if publicHost != gotHost || publicPort != gotPort {
						t.Fatalf("download address %s:%d != public address %s:%d", gotHost, gotPort, publicHost, publicPort)
					}
				})
			}
		})
	}
}

func TestDownloadSubscription_DerivedIPv4AndIPv6RequestHosts(t *testing.T) {
	f := newSubscriptionDownloadFixture(t, map[string]string{"subEncrypt": "false"})
	seedControllerSubClient(t, "derived-ip-sub", "derived-ip@e", 0)
	for _, tc := range []struct {
		requestHost string
		wantHost    string
	}{
		{requestHost: "203.0.113.9:2053", wantHost: "203.0.113.9"},
		{requestHost: "[2001:db8::1]:2053", wantHost: "2001:db8::1"},
	} {
		t.Run(tc.requestHost, func(t *testing.T) {
			rec := doDownloadRequestWithHost(t, f.engine,
				"/panel/api/clients/subscription/download/derived-ip-sub?format=standard",
				f.adminToken, true, tc.requestHost)
			assertNoStoreHeaders(t, rec)
			resp := decodeDownloadResponse(t, rec)
			if !resp.Success || resp.Obj == nil {
				t.Fatalf("download failed: %+v", resp)
			}
			host, port := decodedDownloadAddress(t, subscriptionFormatStandard, resp.Obj.Content)
			if host != tc.wantHost || port != 44310 {
				t.Fatalf("download address = %s:%d, want %s:44310", host, port, tc.wantHost)
			}
		})
	}
}

func TestDownloadSubscription_MalformedConfiguredURIRejected(t *testing.T) {
	for _, format := range []subscriptionFormat{subscriptionFormatStandard, subscriptionFormatJSON, subscriptionFormatClash} {
		t.Run(string(format), func(t *testing.T) {
			overrides := map[string]string{"subEncrypt": "false"}
			switch format {
			case subscriptionFormatJSON:
				overrides["subJsonURI"] = "example.com/json/"
			case subscriptionFormatClash:
				overrides["subClashURI"] = "ftp://clash.example.test/clash/"
			default:
				overrides["subURI"] = "https://user:secret@sub.example.test/sub/"
			}
			f := newSubscriptionDownloadFixture(t, overrides)
			seedControllerSubClient(t, "bad-uri-sub", "bad-uri@e", 0)
			rec := doDownloadRequestWithHost(t, f.engine,
				"/panel/api/clients/subscription/download/bad-uri-sub?format="+string(format),
				f.adminToken, true, "panel.example.test:2053")
			assertNoStoreHeaders(t, rec)
			resp := decodeDownloadResponse(t, rec)
			if resp.Success || resp.Obj != nil {
				t.Fatalf("malformed URI download succeeded: %+v", resp)
			}
			if resp.Msg != "subscription download configuration is invalid" {
				t.Fatalf("malformed URI message = %q", resp.Msg)
			}
			if strings.Contains(resp.Msg, "secret") || strings.Contains(resp.Msg, "bad-uri-sub") || strings.Contains(resp.Msg, "example.test") {
				t.Fatalf("malformed URI leaked input: %q", resp.Msg)
			}
		})
	}
}

type failingSubscriptionRenderer struct {
	err error
}

func (f failingSubscriptionRenderer) GetCtx() context.Context {
	return context.Background()
}

func (f failingSubscriptionRenderer) RenderSubscriptionDownload(context.Context, string, string, sub.SubscriptionDownloadTarget) (string, error) {
	return "", f.err
}

func TestDownloadSubscription_ErrorsAreSafeTypedAndNoStore(t *testing.T) {
	f := newSubscriptionDownloadFixture(t, map[string]string{"subEncrypt": "false"})
	seedControllerSubClient(t, "error-sub", "error-sub@e", 0)
	prevSub := global.GetSubServer()
	t.Cleanup(func() { global.SetSubServer(prevSub) })

	t.Run("unexpected error hides internals and credentials", func(t *testing.T) {
		secret := "postgres://user:secret-password@db.internal/panel?token=top-secret"
		global.SetSubServer(failingSubscriptionRenderer{err: errors.New("query failed for " + secret + " subId=error-sub")})
		rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/error-sub?format=standard", f.adminToken, true)
		assertNoStoreHeaders(t, rec)
		resp := decodeDownloadResponse(t, rec)
		if resp.Success || resp.Obj != nil {
			t.Fatalf("unexpected error succeeded: %+v", resp)
		}
		if strings.Contains(resp.Msg, "secret") || strings.Contains(resp.Msg, "postgres") || strings.Contains(resp.Msg, "error-sub") || strings.Contains(resp.Msg, "query failed") {
			t.Fatalf("unexpected error leaked internals: %q", resp.Msg)
		}
		if resp.Msg == "" {
			t.Fatal("unexpected error returned an empty message")
		}
	})

	t.Run("typed failures return safe messages", func(t *testing.T) {
		for _, tc := range []struct {
			err  error
			want string
		}{
			{sub.ErrSubscriptionUnavailable, "subscription server is unavailable"},
			{sub.ErrSubscriptionJSONDisabled, "json subscription is disabled"},
			{sub.ErrSubscriptionClashDisabled, "clash subscription is disabled"},
			{sub.ErrSubscriptionNotFound, "subscription not found"},
			{sub.ErrSubscriptionPayloadTooLarge, "subscription payload exceeds size limit"},
			{sub.ErrSubscriptionHWIDRequired, "subscription requires a device HWID and cannot be downloaded from the panel"},
			{sub.ErrSubscriptionHWIDLimit, "subscription device limit reached"},
			{sub.ErrSubscriptionHWIDBlocked, "subscription download blocked by HWID policy"},
			{sub.ErrSubscriptionHWIDDenied, "subscription download denied by HWID policy"},
			{sub.ErrSubscriptionInvalidOrigin, "subscription download configuration is invalid"},
			{context.Canceled, "subscription download canceled"},
			{context.DeadlineExceeded, "subscription download timed out"},
		} {
			global.SetSubServer(failingSubscriptionRenderer{err: tc.err})
			rec := doDownloadRequest(t, f.engine, "/panel/api/clients/subscription/download/error-sub?format=standard", f.adminToken, true)
			assertNoStoreHeaders(t, rec)
			resp := decodeDownloadResponse(t, rec)
			if resp.Success || resp.Obj != nil || resp.Msg != tc.want {
				t.Fatalf("error %v response = %+v, want safe message %q", tc.err, resp, tc.want)
			}
		}
	})
}

func TestDownloadSubscription_PreflightDeadlineStopsBeforeRender(t *testing.T) {
	f := newSubscriptionDownloadFixture(t, map[string]string{"subEncrypt": "false"})
	seedControllerSubClient(t, "preflight-timeout-sub", "preflight-timeout@e", 0)

	db := database.GetDB()
	name := fmt.Sprintf("test:preflight-block-%d", time.Now().UnixNano())
	var settingsOnce sync.Once
	settingsEntered := make(chan struct{})
	var renderQueries atomic.Int32
	cb := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		if tx.Statement.Table == "inbounds" {
			renderQueries.Add(1)
			return
		}
		if tx.Statement.Table != "settings" {
			return
		}
		settingsOnce.Do(func() { close(settingsEntered) })
		select {
		case <-tx.Statement.Context.Done():
		case <-time.After(2 * time.Second):
		}
	}
	if err := db.Callback().Query().Before("gorm:query").Register(name, cb); err != nil {
		t.Fatalf("register preflight query callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })

	reqCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/panel/api/clients/subscription/download/preflight-timeout-sub?format=standard", nil).WithContext(reqCtx)
	req.Host = "panel.example.test:2053"
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Authorization", "Bearer "+f.adminToken)
	rec := httptest.NewRecorder()
	started := time.Now()
	f.engine.ServeHTTP(rec, req)
	elapsed := time.Since(started)
	if elapsed > 2*time.Second {
		t.Fatalf("preflight timeout took %v, want bounded by context deadline", elapsed)
	}
	assertNoStoreHeaders(t, rec)
	resp := decodeDownloadResponse(t, rec)
	if resp.Success || resp.Obj != nil || resp.Msg != "subscription download timed out" {
		t.Fatalf("preflight timeout response = %+v, want safe timeout error with no content", resp)
	}
	select {
	case <-settingsEntered:
	default:
		t.Fatal("preflight settings read was never entered")
	}
	if got := renderQueries.Load(); got != 0 {
		t.Fatalf("render queries after preflight timeout = %d, want 0", got)
	}
}
