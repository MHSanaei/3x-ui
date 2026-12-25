package controller

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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

func TestNodePendingDeletesAuthAndValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	var httpLogBuf bytes.Buffer
	engine := gin.New()
	engine.Use(gin.LoggerWithWriter(&httpLogBuf))
	engine.Use(gin.RecoveryWithWriter(&httpLogBuf))
	engine.Use(middleware.MaxBodyBytes(4096))
	engine.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("pending-deletes-test-secret-key!"))))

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

	group := engine.Group(
		"/panel/api/nodes",
		auth.checkAPIAuth,
		auth.enforceTokenScope,
		middleware.CSRFMiddleware(func(*gin.Context) string { return "127.0.0.1" }),
	)
	NewNodeController(group)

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
		Name: "edge-offline-disabled", Scheme: "http", Address: "127.0.0.1", Port: 2053, BasePath: "/",
		ApiToken: "secret-node-token", Enable: false, Status: "offline", AllowPrivateAddress: true,
	}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&node).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}

	longASCII := "a-long-" + strings.Repeat("x", 560) + "@example.test"
	longUTF8 := "b-utf8-" + strings.Repeat("ت", 280) + "@example.test"
	for _, row := range []model.NodePendingClientDelete{
		{
			NodeId:        node.Id,
			Email:         longASCII,
			ClientId:      76,
			Generation:    "gen-secret-76",
			Identity:      strings.Repeat("b", 64),
			RemoteVersion: "remote-ver-secret",
			QueuedAt:      1700000000000,
			LastAttemptAt: time.UnixMilli(1700000060000).UnixNano(),
			RecoveryState: "receiver_identity_mismatch",
		},
		{
			NodeId:        node.Id,
			Email:         longUTF8,
			ClientId:      77,
			Generation:    "gen-secret-77",
			Identity:      strings.Repeat("a", 64),
			RemoteVersion: "remote-ver-secret",
			QueuedAt:      1700000001000,
			LastAttemptAt: time.UnixMilli(1700000061000).UnixNano(),
			RecoveryState: "receiver_identity_mismatch",
		},
		{
			NodeId:        node.Id,
			Email:         "z-quarantined@example.test",
			ClientId:      78,
			Generation:    "gen-secret-78",
			Identity:      strings.Repeat("c", 64),
			RemoteVersion: "remote-ver-secret",
			QueuedAt:      1700000002000,
			LastAttemptAt: time.UnixMilli(1700000062000).UnixNano(),
			RecoveryState: "receiver_identity_mismatch",
		},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}

	nodePath := "/panel/api/nodes/pendingDeletes/" + strconv.Itoa(node.Id)
	doReq := func(method, path, body, bearer string, headers map[string]string, cookies []*http.Cookie, withMTLS bool) *httptest.ResponseRecorder {
		var bodyReader *strings.Reader
		if body != "" {
			bodyReader = strings.NewReader(body)
		} else {
			bodyReader = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, bodyReader)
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
			req.TLS = &tls.ConnectionState{
				VerifiedChains: [][]*x509.Certificate{{{}}},
			}
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET route does not exist; only read-only POST is registered.
	if rec := doReq(http.MethodGet, nodePath, "", "tok-admin", nil, nil, false); rec.Code != http.StatusNotFound {
		t.Fatalf("GET pendingDeletes status = %d, want 404", rec.Code)
	}

	// 2. Anonymous & bad tokens denied; scoped non-admin tokens and mTLS-only denied even with forged MasterPush.
	if rec := doReq(http.MethodPost, nodePath, `{}`, "", nil, nil, false); rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous status = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodPost, nodePath, `{}`, "wrong-token", nil, nil, false); rec.Code != http.StatusUnauthorized {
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
		{"forged-master-push-monitor", "tok-monitor", map[string]string{wirecodec.MasterPushHeader: "1"}, false},
		{"forged-binding-probe", "tok-sync", map[string]string{wirecodec.MasterPushHeader: "1"}, false},
	} {
		path := nodePath
		if tc.name == "forged-binding-probe" {
			path += "?deleteBinding=1"
		}
		rec := doReq(http.MethodPost, path, `{}`, tc.bearer, tc.headers, nil, tc.withMTLS)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s status = %d body=%s, want 403", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 3. Admin session cookie enforces CSRFMiddleware: missing/bad CSRF -> 403; valid CSRF -> 200.
	loginRec := httptest.NewRecorder()
	engine.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/test-login", nil))
	if loginRec.Code != http.StatusOK {
		t.Fatalf("test-login status = %d", loginRec.Code)
	}
	sessionCookies := loginRec.Result().Cookies()
	// SetLoginUser and EnsureCSRFToken each call s.Save(); keep only the final Set-Cookie header.
	if len(sessionCookies) > 1 {
		sessionCookies = sessionCookies[len(sessionCookies)-1:]
	}
	csrfToken := strings.TrimSpace(loginRec.Body.String())
	if rec := doReq(http.MethodPost, nodePath, `{}`, "", nil, sessionCookies, false); rec.Code != http.StatusForbidden {
		t.Fatalf("session POST without CSRF status = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodPost, nodePath, `{}`, "", map[string]string{session.CSRFHeaderName: "wrong"}, sessionCookies, false); rec.Code != http.StatusForbidden {
		t.Fatalf("session POST with bad CSRF status = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodPost, nodePath, `{"limit":1}`, "", map[string]string{session.CSRFHeaderName: csrfToken}, sessionCookies, false); rec.Code != http.StatusOK {
		t.Fatalf("session POST with valid CSRF status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}

	// 4. Admin token permitted on offline/disabled node with Cache-Control: no-store, no secret leakage,
	// and >512-byte ASCII / multibyte UTF-8 cursors round-trip cleanly via JSON POST.
	rec := doReq(http.MethodPost, nodePath, `{"limit":1}`, "tok-admin", nil, nil, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	bodyStr := rec.Body.String()
	for _, forbidden := range []string{"secret-node-token", "remote-ver-secret", "gen-secret-76", strings.Repeat("b", 16)} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("response leaked secret %q: %s", forbidden, bodyStr)
		}
	}
	type pageEnvelope struct {
		Success bool                           `json:"success"`
		Msg     string                         `json:"msg"`
		Obj     service.NodePendingDeletesPage `json:"obj"`
	}
	var p1 pageEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &p1); err != nil || !p1.Success {
		t.Fatalf("decode page 1: err=%v body=%s", err, bodyStr)
	}
	if p1.Obj.NodeId != node.Id || len(p1.Obj.Items) != 1 || p1.Obj.Items[0].Email != longASCII ||
		!p1.Obj.HasMore || p1.Obj.NextCursor != longASCII ||
		p1.Obj.Summary == nil || p1.Obj.Summary.TotalPending != 3 || p1.Obj.Summary.CountsByReason.ReceiverIdentityMismatch != 3 {
		t.Fatalf("unexpected page 1 payload: %+v", p1.Obj)
	}

	// Page 2 using the >512-byte ASCII cursor returns the >512-byte multibyte UTF-8 row with omitted includeSummary=false.
	p2Body, _ := json.Marshal(map[string]any{"afterEmail": p1.Obj.NextCursor, "limit": 1})
	rec2 := doReq(http.MethodPost, nodePath, string(p2Body), "tok-admin", nil, nil, false)
	var p2 pageEnvelope
	if err := json.Unmarshal(rec2.Body.Bytes(), &p2); err != nil || !p2.Success ||
		len(p2.Obj.Items) != 1 || p2.Obj.Items[0].Email != longUTF8 || p2.Obj.Summary != nil {
		t.Fatalf("unexpected page 2 payload after >512 ASCII cursor: %+v body=%s", p2, rec2.Body.String())
	}

	// Page 3 using the >512-byte UTF-8 cursor returns the final row cleanly.
	p3Body, _ := json.Marshal(map[string]any{"afterEmail": p2.Obj.NextCursor, "limit": 1})
	rec3 := doReq(http.MethodPost, nodePath, string(p3Body), "tok-admin", nil, nil, false)
	var p3 pageEnvelope
	if err := json.Unmarshal(rec3.Body.Bytes(), &p3); err != nil || !p3.Success ||
		len(p3.Obj.Items) != 1 || p3.Obj.Items[0].Email != "z-quarantined@example.test" || p3.Obj.HasMore {
		t.Fatalf("unexpected page 3 payload after >512 UTF-8 cursor: %+v body=%s", p3, rec3.Body.String())
	}

	// Empty body defaults cleanly to limit=50, includeSummary=true.
	recEmpty := doReq(http.MethodPost, nodePath, "", "tok-admin", nil, nil, false)
	var pEmpty pageEnvelope
	if err := json.Unmarshal(recEmpty.Body.Bytes(), &pEmpty); err != nil || !pEmpty.Success ||
		len(pEmpty.Obj.Items) != 3 || pEmpty.Obj.Summary == nil || pEmpty.Obj.Summary.TotalPending != 3 {
		t.Fatalf("empty body response = %+v body=%s", pEmpty, recEmpty.Body.String())
	}

	// 5. Synthetic HTTP Debug log canary on both success and error paths must never appear in Gin logs or error responses.
	const canary = "canary-http-7848-secret@example.test"
	canaryBody, _ := json.Marshal(map[string]any{"afterEmail": canary, "limit": 10})
	recCanary := doReq(http.MethodPost, nodePath, string(canaryBody), "tok-admin", nil, nil, false)
	if recCanary.Code != http.StatusOK {
		t.Fatalf("canary 200 status = %d body=%s", recCanary.Code, recCanary.Body.String())
	}

	// 6. Invalid/absent IDs and malformed JSON/pagination return sanitized errors with Cache-Control: no-store
	// and never reflect sensitive cursor values back into the response message or HTTP Debug logs.
	for _, tc := range []struct {
		name    string
		path    string
		body    string
		wantMsg string
	}{
		{"zero_id", "/panel/api/nodes/pendingDeletes/0", string(canaryBody), "invalid node ID"},
		{"neg_id", "/panel/api/nodes/pendingDeletes/-5", string(canaryBody), "invalid node ID"},
		{"alpha_id", "/panel/api/nodes/pendingDeletes/abc", string(canaryBody), "invalid node ID"},
		{"absent_id", "/panel/api/nodes/pendingDeletes/999999", string(canaryBody), "node not found"},
		{"zero_limit", nodePath, `{"afterEmail":"` + canary + `","limit":0}`, "invalid pagination parameters"},
		{"neg_limit", nodePath, `{"afterEmail":"` + canary + `","limit":-2}`, "invalid pagination parameters"},
		{"huge_limit", nodePath, `{"afterEmail":"` + canary + `","limit":101}`, "invalid pagination parameters"},
		{"bad_limit_type", nodePath, `{"afterEmail":"` + canary + `","limit":"abc"}`, "invalid pagination parameters"},
		{"bad_summary_type", nodePath, `{"afterEmail":"` + canary + `","includeSummary":"notabool"}`, "invalid pagination parameters"},
		{"malformed_json", nodePath, `{"afterEmail":"` + canary, "invalid pagination parameters"},
		{"trailing_garbage", nodePath, `{"afterEmail":"` + canary + `"} trailing`, "invalid pagination parameters"},
		{"nul_cursor", nodePath, `{"afterEmail":"` + canary + `\u0000tail"}`, "invalid pagination parameters"},
	} {
		r := doReq(http.MethodPost, tc.path, tc.body, "tok-admin", nil, nil, false)
		if r.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s missing Cache-Control: no-store", tc.name)
		}
		var errEnv struct {
			Success bool   `json:"success"`
			Msg     string `json:"msg"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &errEnv); err != nil {
			t.Fatalf("%s decode: %v (%s)", tc.name, err, r.Body.String())
		}
		if errEnv.Success || !strings.Contains(errEnv.Msg, tc.wantMsg) {
			t.Fatalf("%s = (%v, %q), want failure containing %q", tc.name, errEnv.Success, errEnv.Msg, tc.wantMsg)
		}
		if strings.Contains(r.Body.String(), "canary-http-7848-secret") {
			t.Fatalf("%s reflected raw cursor in error response: %s", tc.name, r.Body.String())
		}
	}

	// 7. Oversized body exceeding MaxBodyBytes returns 413 without echoing payload.
	oversized := `{"afterEmail":"` + canary + strings.Repeat("x", 5000) + `"}`
	recBig := doReq(http.MethodPost, nodePath, oversized, "tok-admin", nil, nil, false)
	if recBig.Code != http.StatusRequestEntityTooLarge || strings.Contains(recBig.Body.String(), "canary-http-7848-secret") {
		t.Fatalf("oversized body = status:%d body:%s, want 413 without cursor echo", recBig.Code, recBig.Body.String())
	}

	// Verify Debug Gin HTTP log actually logged the endpoint requests and NEVER logged the canary cursor.
	httpLogs := httpLogBuf.String()
	if !strings.Contains(httpLogs, "/panel/api/nodes/pendingDeletes/") {
		t.Fatalf("expected Gin HTTP logger output, got: %q", httpLogs)
	}
	if strings.Contains(httpLogs, canary) || strings.Contains(httpLogs, "canary-http-7848-secret") || strings.Contains(httpLogs, longASCII) {
		t.Fatalf("Gin Debug HTTP log leaked cursor identifier:\n%s", httpLogs)
	}
}
