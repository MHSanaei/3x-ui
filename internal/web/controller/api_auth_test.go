package controller

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

// newAPIAuthTestEngine builds a gin engine that mirrors the production auth
// wiring: the sessions middleware, then checkAPIAuth guarding a sentinel
// handler that reports whether c.Next() was reached and whether api_authed was
// set. The APIController is the zero value, exactly as NewAPIController leaves
// its service fields (they query the global DB), so this exercises the real
// auth path. A fresh temp DB is initialised per test.
func newAPIAuthTestEngine(t *testing.T) (*gin.Engine, *APIController) {
	t.Helper()
	engine, a := newAPIAuthBareTestEngine(t)

	// Logs in as the first user so the session path can be exercised over a
	// cookie round-trip without reaching into checkAPIAuth's internals.
	engine.GET("/test-login", func(c *gin.Context) {
		u, err := a.userService.GetFirstUser()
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

	api := engine.Group("/panel/api")
	api.Use(a.checkAPIAuth)
	api.Use(a.enforceTokenScope)
	api.GET("/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"api_authed": c.GetBool("api_authed")})
	})
	api.GET("/server/status", func(c *gin.Context) {
		scope, _ := c.Get("api_token_scope")
		c.JSON(http.StatusOK, gin.H{"api_authed": c.GetBool("api_authed"), "scope": scope})
	})
	api.POST("/server/updatePanel", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"reached": true})
	})
	api.POST("/clients/:email/detach", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"reached": true})
	})
	api.POST("/inbounds/:id/resetTraffic", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"reached": true})
	})
	api.GET("/inbounds/summary", new(InboundController).getInboundSummaries)
	api.POST("/server/dropDepletedSessions", new(ServerController).dropDepletedSessions)
	api.POST("/clients/clientIpsByGuid", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"reached": true})
	})
	return engine, a
}

// newAPIAuthBareTestEngine sets up the isolated DB/session stack without sentinel routes.
// Endpoint tests can mount real handlers at production paths and exercise token scope checks.
func newAPIAuthBareTestEngine(t *testing.T) (*gin.Engine, *APIController) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	engine := gin.New()
	store := cookie.NewStore([]byte("api-auth-test-secret"))
	engine.Use(sessions.Sessions("3x-ui", store))
	return engine, &APIController{}
}

// TestCheckAPIAuth_BearerSuccess characterizes the bearer-token path: a valid
// token reaches the handler and sets api_authed (the contract the later
// client-cert branch must match).
func TestCheckAPIAuth_BearerSuccess(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)

	const plaintext = "characterization-token-value"
	if err := database.GetDB().Create(&model.ApiToken{
		Name:    "t1",
		Token:   crypto.HashTokenSHA256(plaintext),
		Enabled: true,
		Scope:   model.ApiScopeAdmin,
	}).Error; err != nil {
		t.Fatalf("seed token: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/panel/api/ping", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != `{"api_authed":true}` {
		t.Fatalf("body = %s, want api_authed true", got)
	}
}

func TestPanelUpdateRequiresNodeAdminScope(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)

	cases := []struct {
		name     string
		scope    string
		wantCode int
		wantBody string
	}{
		{"node sync denied", model.ApiScopeNodeSync, http.StatusForbidden, `{"msg":"this API token is not permitted to access this endpoint","success":false}`},
		{"node admin allowed", model.ApiScopeNodeAdmin, http.StatusOK, `{"reached":true}`},
		{"monitor denied", model.ApiScopeMonitor, http.StatusForbidden, `{"msg":"this API token is not permitted to access this endpoint","success":false}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plaintext := tc.name + "-token"
			if err := database.GetDB().Create(&model.ApiToken{
				Name:    tc.name,
				Token:   crypto.HashTokenSHA256(plaintext),
				Enabled: true,
				Scope:   tc.scope,
			}).Error; err != nil {
				t.Fatalf("seed token: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/panel/api/server/updatePanel", nil)
			req.Header.Set("Authorization", "Bearer "+plaintext)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			if w.Code != tc.wantCode || w.Body.String() != tc.wantBody {
				t.Fatalf("response = %d %s, want %d %s", w.Code, w.Body.String(), tc.wantCode, tc.wantBody)
			}
		})
	}
}

func TestManagedOpenVPNConfigurationAndReconnectRequireAdmin(t *testing.T) {
	engine, auth := newAPIAuthTestEngine(t)
	api := engine.Group("/panel/api", auth.checkAPIAuth, auth.enforceTokenScope)
	NewXraySettingController(api)
	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin, ""} {
		if scope != "" {
			if err := database.GetDB().Create(&model.ApiToken{
				Name: scope, Token: crypto.HashTokenSHA256(scope), Enabled: true, Scope: scope,
			}).Error; err != nil {
				t.Fatal(err)
			}
		}
		for _, endpoint := range []struct{ method, path string }{
			{http.MethodPost, "/"},
			{http.MethodPost, "/reconnectOpenVPN"},
			{http.MethodGet, "/openvpnStatus"},
			{http.MethodPost, "/openvpnPreflight"},
		} {
			path := endpoint.path
			req := httptest.NewRequest(endpoint.method, "/panel/api/xray"+path, nil)
			if scope != "" {
				req.Header.Set("Authorization", "Bearer "+scope)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			switch scope {
			case model.ApiScopeAdmin:
				if rec.Code != http.StatusOK {
					t.Fatalf("admin request to %s: %d", path, rec.Code)
				}
			case "":
				if rec.Code != http.StatusNotFound {
					t.Fatalf("unauthenticated request to %s: %d", path, rec.Code)
				}
			default:
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s scope reached %s: %d", scope, path, rec.Code)
				}
			}
		}
	}
}

func TestOpenVPNPreflightRequiresCSRFAndRedactsInput(t *testing.T) {
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "")
	engine, auth := newAPIAuthTestEngine(t)
	api := engine.Group("/panel/api", auth.checkAPIAuth, auth.enforceTokenScope, middleware.CSRFMiddleware(getRemoteIp))
	NewXraySettingController(api)
	engine.GET("/test-csrf", func(c *gin.Context) {
		token, err := session.EnsureCSRFToken(c)
		if err != nil {
			t.Fatal(err)
		}
		c.String(http.StatusOK, token)
	})
	login := httptest.NewRecorder()
	engine.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/test-login", nil))
	loginCookie := login.Result().Cookies()[0]
	csrf := httptest.NewRecorder()
	csrfReq := httptest.NewRequest(http.MethodGet, "/test-csrf", nil)
	csrfReq.AddCookie(loginCookie)
	engine.ServeHTTP(csrf, csrfReq)
	if cookies := csrf.Result().Cookies(); len(cookies) > 0 {
		loginCookie = cookies[0]
	}
	check := func(body string, withCSRF bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/panel/api/xray/openvpnPreflight", strings.NewReader(body))
		req.AddCookie(loginCookie)
		req.Header.Set("Content-Type", "application/json")
		if withCSRF {
			req.Header.Set("X-CSRF-Token", csrf.Body.String())
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	const draft = `{"profile":"verb 3\nup /SECRET\nSECRET_DIRECTIVE SECRET_ARG\n","username":"u","password":"SECRET_PASSWORD"}`
	if got := check(draft, false).Code; got != http.StatusForbidden {
		t.Fatalf("request without CSRF returned %d", got)
	}
	validRequest := check(draft, true)
	if validRequest.Code != http.StatusOK || validRequest.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(validRequest.Body.String(), `"success":true`) ||
		!strings.Contains(validRequest.Body.String(), "unsupported_directive") ||
		!strings.Contains(validRequest.Body.String(), "ignored_directive") ||
		strings.Contains(validRequest.Body.String(), "SECRET") {
		t.Fatalf("unexpected preflight metadata or status %d", validRequest.Code)
	}
	for _, invalid := range []string{`{"profile":"` + "\xff" + `"}`, `{"profile":"` + strings.Repeat("x", 1<<20) + `"}`} {
		if got := check(invalid, true).Body.String(); !strings.Contains(got, "invalid OpenVPN preflight request") {
			t.Fatal("preflight accepted invalid encoding or oversized request")
		}
	}
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "0")
	if got := check(draft, true).Body.String(); !strings.Contains(got, "managed OpenVPN is disabled") {
		t.Fatal("preflight ignored the configured opt-out")
	}
}

func TestDepletionCutoffTokenScopes(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)
	for _, tc := range []struct {
		scope string
		code  int
	}{
		{model.ApiScopeNodeSync, http.StatusOK},
		{model.ApiScopeAdmin, http.StatusOK},
		{model.ApiScopeNodeAdmin, http.StatusOK},
		{model.ApiScopeMonitor, http.StatusForbidden},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			token := "cutoff-" + tc.scope
			if err := database.GetDB().Create(&model.ApiToken{
				Name: token, Token: crypto.HashTokenSHA256(token), Scope: tc.scope, Enabled: true,
			}).Error; err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/panel/api/server/dropDepletedSessions",
				strings.NewReader(`{"guid":"different-receiver","emails":["depleted@example.test"]}`))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			if w.Code != tc.code {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.code, w.Body)
			}
			if tc.code == http.StatusOK && !strings.Contains(w.Body.String(), "depletion cutoff receiver identity mismatch") {
				t.Fatalf("expected receiver identity validation, got %s", w.Body)
			}
		})
	}
}

func TestInboundSummaryTokenScopes(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)
	for _, tc := range []struct {
		scope string
		code  int
	}{
		{model.ApiScopeNodeAdmin, http.StatusOK},
		{model.ApiScopeNodeSync, http.StatusForbidden},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			token := "summary-" + tc.scope
			if err := database.GetDB().Create(&model.ApiToken{
				Name: tc.scope, Token: crypto.HashTokenSHA256(token), Scope: tc.scope, Enabled: true,
			}).Error; err != nil {
				t.Fatalf("seed token: %v", err)
			}
			req := httptest.NewRequest(http.MethodGet, "/panel/api/inbounds/summary", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, req)
			var body struct {
				Success bool
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil ||
				response.Code != tc.code || body.Success != (tc.code == http.StatusOK) {
				t.Fatalf("response = %d %s (decode error %v), want status %d", response.Code, response.Body, err, tc.code)
			}
		})
	}
}

// TestCheckAPIAuth_AcceptsVerifiedClientCert ensures verified mTLS authenticates
// as node-sync rather than bypassing scope checks as admin.
func TestCheckAPIAuth_AcceptsVerifiedClientCert(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)

	req := httptest.NewRequest(http.MethodGet, "/panel/api/server/status", nil)
	req.TLS = &tls.ConnectionState{
		VerifiedChains: [][]*x509.Certificate{{&x509.Certificate{}}},
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != `{"api_authed":true,"scope":"node-sync"}` {
		t.Fatalf("body = %s, want node-sync scope", got)
	}

	forbidden := httptest.NewRequest(http.MethodPost, "/panel/api/server/updatePanel", nil)
	forbidden.TLS = &tls.ConnectionState{
		VerifiedChains: [][]*x509.Certificate{{&x509.Certificate{}}},
	}
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, forbidden)
	if w.Code != http.StatusForbidden {
		t.Fatalf("updatePanel status = %d, want 403; body=%s", w.Code, w.Body.String())
	}

	for _, legacyScope := range []string{model.ApiScopeAdmin, model.ApiScopeMonitor, model.ApiScopeNodeSync} {
		plaintext := "mtls-" + legacyScope + "-token"
		if err := database.GetDB().Create(&model.ApiToken{
			Name:    "mtls-" + legacyScope,
			Token:   crypto.HashTokenSHA256(plaintext),
			Enabled: true,
			Scope:   legacyScope,
		}).Error; err != nil {
			t.Fatalf("seed %s token: %v", legacyScope, err)
		}
		legacy := httptest.NewRequest(http.MethodGet, "/panel/api/server/status", nil)
		legacy.Header.Set("Authorization", "Bearer "+plaintext)
		legacy.TLS = &tls.ConnectionState{
			VerifiedChains: [][]*x509.Certificate{{&x509.Certificate{}}},
		}
		w = httptest.NewRecorder()
		engine.ServeHTTP(w, legacy)
		if w.Code != http.StatusOK || w.Body.String() != `{"api_authed":true,"scope":"node-sync"}` {
			t.Fatalf("mTLS %s response = %d %s, want preserved node-sync scope", legacyScope, w.Code, w.Body.String())
		}
	}

	const plaintext = "mtls-node-admin-token"
	if err := database.GetDB().Create(&model.ApiToken{
		Name:    "mtls-node-admin",
		Token:   crypto.HashTokenSHA256(plaintext),
		Enabled: true,
		Scope:   model.ApiScopeNodeAdmin,
	}).Error; err != nil {
		t.Fatalf("seed node-admin token: %v", err)
	}
	allowed := httptest.NewRequest(http.MethodPost, "/panel/api/server/updatePanel", nil)
	allowed.Header.Set("Authorization", "Bearer "+plaintext)
	allowed.TLS = &tls.ConnectionState{
		VerifiedChains: [][]*x509.Certificate{{&x509.Certificate{}}},
	}
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, allowed)
	if w.Code != http.StatusOK || w.Body.String() != `{"reached":true}` {
		t.Fatalf("mTLS node-admin response = %d %s, want 200 update launch", w.Code, w.Body.String())
	}
}

func TestNodeSyncScopeUsesFullPathPatterns(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)
	cases := []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{"detach email parameter", http.MethodPost, "/panel/api/clients/alice@example.com/detach", http.StatusOK},
		{"reset inbound id parameter", http.MethodPost, "/panel/api/inbounds/42/resetTraffic", http.StatusOK},
		{"client IP by guid endpoint", http.MethodPost, "/panel/api/clients/clientIpsByGuid", http.StatusOK},
		{"inbound summary forbidden", http.MethodGet, "/panel/api/inbounds/summary", http.StatusForbidden},
		{"update panel forbidden", http.MethodPost, "/panel/api/server/updatePanel", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.TLS = &tls.ConnectionState{
				VerifiedChains: [][]*x509.Certificate{{&x509.Certificate{}}},
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

// TestCheckAPIAuth_EmptyVerifiedChainsFallsThrough asserts a TLS request with no
// verified client chain is NOT treated as authenticated (it falls through to the
// bearer/session paths) — so the cert branch can't accidentally authorize plain
// browser HTTPS.
func TestCheckAPIAuth_EmptyVerifiedChainsFallsThrough(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)

	req := httptest.NewRequest(http.MethodGet, "/panel/api/ping", nil)
	req.TLS = &tls.ConnectionState{} // handshake done, but no client cert verified
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (unauthenticated, no verified chain)", w.Code)
	}
}

// TestCheckAPIAuth_RejectsUnauthenticated characterizes the reject paths:
// no credential → 404 (masking); XHR or a presented (but invalid) Bearer → 401
// so script authors can tell auth failure from a wrong base path.
func TestCheckAPIAuth_RejectsUnauthenticated(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)

	cases := []struct {
		name   string
		xhr    bool
		bearer string // empty = omit Authorization header
		want   int
	}{
		{"xhr gets 401", true, "", http.StatusUnauthorized},
		{"non-xhr gets 404", false, "", http.StatusNotFound},
		{"invalid bearer gets 401", false, "definitely-not-a-token", http.StatusUnauthorized},
		{"invalid bearer xhr gets 401", true, "definitely-not-a-token", http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/panel/api/ping", nil)
			if c.xhr {
				req.Header.Set("X-Requested-With", "XMLHttpRequest")
			}
			if c.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+c.bearer)
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d", w.Code, c.want)
			}
		})
	}
}

// TestCheckAPIAuth_SessionLoginPasses characterizes the session path: a
// logged-in browser session (no bearer token) reaches the handler.
func TestCheckAPIAuth_SessionLoginPasses(t *testing.T) {
	engine, _ := newAPIAuthTestEngine(t)

	db := database.GetDB()
	var n int64
	if err := db.Model(&model.User{}).Count(&n).Error; err != nil {
		t.Fatalf("count users: %v", err)
	}
	if n == 0 {
		if err := db.Create(&model.User{Username: "sess", Password: "x"}).Error; err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}

	ts := httptest.NewServer(engine)
	defer ts.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	client := &http.Client{Jar: jar}

	loginResp, err := client.Get(ts.URL + "/test-login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200", loginResp.StatusCode)
	}

	pingResp, err := client.Get(ts.URL + "/panel/api/ping")
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	pingResp.Body.Close()
	if pingResp.StatusCode != http.StatusOK {
		t.Fatalf("session ping status = %d, want 200", pingResp.StatusCode)
	}
}
