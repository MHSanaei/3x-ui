package controller

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func TestNodeScopedImportAuthCSRFAndValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	engine := gin.New()
	engine.Use(middleware.MaxBodyBytes(4096))
	engine.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("scoped-import-test-secret-key!!"))))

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
		tok, err := session.EnsureCSRFToken(c)
		if err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.String(http.StatusOK, tok)
	})

	api := engine.Group(
		"/panel/api",
		auth.checkAPIAuth,
		auth.enforceTokenScope,
		middleware.CSRFMiddleware(func(*gin.Context) string { return "127.0.0.1" }),
	)
	NewNodeController(api.Group("/nodes"))
	NewInboundController(api.Group("/inbounds"))

	db := database.GetDB()
	for _, tok := range []struct {
		name  string
		raw   string
		scope string
	}{
		{"admin", "tok-admin", model.ApiScopeAdmin},
		{"monitor", "tok-monitor", model.ApiScopeMonitor},
		{"node-sync", "tok-sync", model.ApiScopeNodeSync},
		{"node-admin", "tok-nadmin", model.ApiScopeNodeAdmin},
	} {
		if err := db.Create(&model.ApiToken{
			Name: tok.name, Token: crypto.HashTokenSHA256(tok.raw), Enabled: true, Scope: tok.scope,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	node := model.Node{
		Name: "edge-offline", Scheme: "http", Address: "127.0.0.1", Port: 2053, BasePath: "/",
		ApiToken: "secret-node-token", Enable: false, Status: "offline", AllowPrivateAddress: true,
		InboundSyncMode: "selected", InboundTags: []string{"in-c"},
	}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}

	doReq := func(method, path, body, bearer string, headers map[string]string, cookies []*http.Cookie, withMTLS bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		if withMTLS {
			req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	masterPath := "/panel/api/nodes/importSelectedInbound/" + strconv.Itoa(node.Id)
	validBody := `{"remoteInboundId":7,"tag":"in-c"}`

	// 1. Master mutation endpoint: GET 404, anonymous 404, bad bearer 401, restricted scopes & mTLS-only 403.
	if rec := doReq(http.MethodGet, masterPath, "", "tok-admin", nil, nil, false); rec.Code != http.StatusNotFound {
		t.Fatalf("GET master import status = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodPost, masterPath, validBody, "", nil, nil, false); rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous status = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodPost, masterPath, validBody, "wrong-token", nil, nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad bearer status = %d, want 401", rec.Code)
	}
	for _, tc := range []struct {
		name     string
		bearer   string
		headers  map[string]string
		withMTLS bool
	}{
		{"monitor", "tok-monitor", nil, false},
		{"node-sync", "tok-sync", nil, false},
		{"node-admin", "tok-nadmin", nil, false},
		{"mtls-only", "", nil, true},
		{"mtls-node-admin", "tok-nadmin", nil, true},
		{"forged-master-push-sync", "tok-sync", map[string]string{wirecodec.MasterPushHeader: "1"}, false},
	} {
		rec := doReq(http.MethodPost, masterPath, validBody, tc.bearer, tc.headers, nil, tc.withMTLS)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s status = %d body=%s, want 403", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 2. Admin session requires valid CSRF token; valid CSRF reaches handler and returns Cache-Control: no-store.
	loginRec := httptest.NewRecorder()
	engine.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/test-login", nil))
	sessionCookies := loginRec.Result().Cookies()
	if len(sessionCookies) > 1 {
		sessionCookies = sessionCookies[len(sessionCookies)-1:]
	}
	csrfTok := strings.TrimSpace(loginRec.Body.String())
	if rec := doReq(http.MethodPost, masterPath, validBody, "", nil, sessionCookies, false); rec.Code != http.StatusForbidden {
		t.Fatalf("session without CSRF status = %d, want 403", rec.Code)
	}
	recSess := doReq(http.MethodPost, masterPath, validBody, "", map[string]string{session.CSRFHeaderName: csrfTok}, sessionCookies, false)
	if recSess.Code != http.StatusOK || recSess.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("session with CSRF = status:%d cc:%q body:%s", recSess.Code, recSess.Header().Get("Cache-Control"), recSess.Body.String())
	}
	var resEnv struct {
		Success bool                                  `json:"success"`
		Obj     service.NodeScopedInboundImportResult `json:"obj"`
	}
	if err := json.Unmarshal(recSess.Body.Bytes(), &resEnv); err != nil || !resEnv.Success ||
		resEnv.Obj.Outcome != service.ScopedImportOutcomeDeferred || resEnv.Obj.Reason != "node_offline" {
		t.Fatalf("unexpected offline deferred payload: %+v body=%s", resEnv, recSess.Body.String())
	}
	if strings.Contains(recSess.Body.String(), "secret-node-token") {
		t.Fatalf("response leaked node secret: %s", recSess.Body.String())
	}

	// 3. Invalid IDs, malformed/trailing JSON, and oversized bodies return sanitized errors.
	for _, tc := range []struct {
		name    string
		path    string
		body    string
		wantMsg string
	}{
		{"zero_id", "/panel/api/nodes/importSelectedInbound/0", validBody, "invalid node ID"},
		{"absent_id", "/panel/api/nodes/importSelectedInbound/999999", validBody, "node not found"},
		{"bad_json", masterPath, `{"remoteInboundId":`, "invalid scoped inbound import request"},
		{"trailing", masterPath, validBody + ` extra`, "invalid scoped inbound import request"},
		{"zero_remote_id", masterPath, `{"remoteInboundId":0,"tag":"in-c"}`, "invalid scoped inbound import request"},
		{"blank_tag", masterPath, `{"remoteInboundId":7,"tag":"  "}`, "invalid scoped inbound import request"},
	} {
		rec := doReq(http.MethodPost, tc.path, tc.body, "tok-admin", nil, nil, false)
		if rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), tc.wantMsg) {
			t.Fatalf("%s = status:%d cc:%q body:%s, want %q", tc.name, rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String(), tc.wantMsg)
		}
	}
	big := doReq(http.MethodPost, masterPath, `{"remoteInboundId":7,"tag":"`+strings.Repeat("x", 5000)+`"}`, "tok-admin", nil, nil, false)
	if big.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", big.Code)
	}

	// 4. Receiver proof endpoint requires node-sync/admin AND MasterPushHeader: 1.
	proofPath := "/panel/api/inbounds/7/scopedImportProof"
	proofBody := `{"tag":"in-c","snapshotRevision":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`
	if rec := doReq(http.MethodPost, proofPath, proofBody, "tok-monitor", map[string]string{wirecodec.MasterPushHeader: "1"}, nil, false); rec.Code != http.StatusForbidden {
		t.Fatalf("monitor on receiver proof status = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodPost, proofPath, proofBody, "tok-sync", nil, nil, false); rec.Code != http.StatusForbidden {
		t.Fatalf("node-sync without MasterPushHeader status = %d, want 403", rec.Code)
	}
	recProof := doReq(http.MethodPost, proofPath, proofBody, "tok-sync", map[string]string{wirecodec.MasterPushHeader: "1"}, nil, false)
	if recProof.Code != http.StatusOK || recProof.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("node-sync receiver proof = status:%d cc:%q body:%s", recProof.Code, recProof.Header().Get("Cache-Control"), recProof.Body.String())
	}
}
