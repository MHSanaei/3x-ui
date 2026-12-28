package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasamesh"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

type meshControllerOwner struct {
	calls int
	fail  bool
	stop  bool
}

func (m *meshControllerOwner) Status(context.Context) (tsubasamesh.Status, error) {
	m.calls++
	return tsubasamesh.Status{SelfID: "0123456789abcdef"}, nil
}

func (m *meshControllerOwner) InviteRelay(context.Context) (tsubasamesh.Invitation, error) {
	m.calls++
	invite := tsubasamesh.Invitation{Pending: tsubasamesh.Pending{ID: "0123456789abcdef", Role: "relay"}, Line: "secret-fixture-invitation"}
	if m.fail {
		return invite, errors.New("backend-secret-error")
	}
	return invite, nil
}

func (m *meshControllerOwner) ShareTCP(_ context.Context, port int) (tsubasamesh.Invitation, error) {
	m.calls++
	if port != 8443 {
		return tsubasamesh.Invitation{}, errors.New("private allowlist secret")
	}
	return tsubasamesh.Invitation{Pending: tsubasamesh.Pending{ID: "0123456789abcdef", Role: "guest", SharedTCPPort: port}, Line: "secret-fixture-invitation"}, nil
}

func (m *meshControllerOwner) Revoke(context.Context, string) error { m.calls++; return nil }
func (m *meshControllerOwner) Stop(context.Context) error           { m.stop = true; return nil }

func TestTsubasaMeshControllerBoundary(t *testing.T) {
	engine, auth := newAPIAuthBareTestEngine(t)
	group := engine.Group("/panel/api/tsubasaMesh", auth.checkAPIAuth, auth.enforceTokenScope, middleware.CSRFMiddleware(getRemoteIp))
	owner := &meshControllerOwner{}
	mesh := service.NewTsubasaMeshService(owner)
	registerTsubasaMeshRoutes(group, mesh)
	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
		if err := database.GetDB().Create(&model.ApiToken{Name: scope, Token: crypto.HashTokenSHA256(scope), Enabled: true, Scope: scope}).Error; err != nil {
			t.Fatal(err)
		}
	}
	call := func(method, path, body, token string, headers map[string]string, mtls bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/panel/api/tsubasaMesh/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if mtls {
			req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}
	get := func(token string) *httptest.ResponseRecorder { return call("GET", "status", "", token, nil, false) }
	for _, scope := range []string{model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
		if w := get(scope); w.Code != http.StatusForbidden {
			t.Fatalf("restricted status %s: %d", scope, w.Code)
		}
		if w := call("POST", "inviteRelay", "{}", scope, nil, false); w.Code != http.StatusForbidden {
			t.Fatalf("restricted invite %s: %d", scope, w.Code)
		}
	}
	if w := get(""); w.Code != http.StatusNotFound {
		t.Fatalf("anonymous status: %d", w.Code)
	}
	if w := call("POST", "inviteRelay", "{}", model.ApiScopeAdmin, map[string]string{wirecodec.MasterPushHeader: "1"}, false); w.Code != http.StatusForbidden {
		t.Fatal("master push allowed")
	}
	if w := call("GET", "status", "", model.ApiScopeAdmin, nil, true); w.Code != http.StatusForbidden {
		t.Fatal("mTLS reached mesh")
	}
	if owner.calls != 0 {
		t.Fatal("unauthorized request reached owner")
	}
	must := func(w *httptest.ResponseRecorder, want bool) string {
		t.Helper()
		var msg struct {
			Success bool
			Obj     json.RawMessage
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &msg) != nil || msg.Success != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
		}
		return string(msg.Obj)
	}
	if body := must(get(model.ApiScopeAdmin), true); strings.Contains(body, "secret-") || !strings.Contains(body, "0123456789abcdef") {
		t.Fatal("redacted status invalid")
	}
	for _, body := range []string{"", "null", "[]", "{\"port\":8443,\"port\":8443}", "{\"Port\":8443}", "{\"port\":null}", "{\"port\":8443}{}", "{\"port\":0}", "{\"port\":1.5}", "{\"port\":8443,\"target\":\"example.invalid\"}", strings.Repeat(" ", 257) + "{\"port\":8443}"} {
		count := owner.calls
		must(call("POST", "shareTCP", body, model.ApiScopeAdmin, nil, false), false)
		if owner.calls != count {
			t.Fatal("invalid body reached owner")
		}
	}
	must(call("POST", "inviteRelay", "{\"target\":\"any\"}", model.ApiScopeAdmin, nil, false), false)
	must(call("POST", "revoke", "{\"nodeId\":\"bad\"}", model.ApiScopeAdmin, nil, false), false)
	if body := must(call("POST", "shareTCP", "{\"port\":8443}", model.ApiScopeAdmin, nil, false), true); !strings.Contains(body, "secret-fixture-invitation") {
		t.Fatal("explicit invitation missing")
	}
	w := call("POST", "shareTCP", "{\"port\":9999}", model.ApiScopeAdmin, nil, false)
	must(w, false)
	if strings.Contains(w.Body.String(), "private allowlist secret") {
		t.Fatal("backend error leaked")
	}
	owner.fail = true
	w = call("POST", "inviteRelay", "{}", model.ApiScopeAdmin, nil, false)
	must(w, false)
	if strings.Contains(w.Body.String(), "secret-fixture-invitation") || strings.Contains(w.Body.String(), "backend-secret-error") {
		t.Fatal("failed invitation leaked")
	}
	owner.fail = false
	must(call("POST", "inviteRelay", "{}", model.ApiScopeAdmin, nil, false), true)
	must(call("POST", "revoke", "{\"nodeId\":\"0123456789abcdef\"}", model.ApiScopeAdmin, nil, false), true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := mesh.Pause(ctx); err != nil || !owner.stop {
		t.Fatal("owner not stopped")
	}
	count := owner.calls
	must(get(model.ApiScopeAdmin), true)
	must(call("POST", "inviteRelay", "{}", model.ApiScopeAdmin, nil, false), false)
	if owner.calls != count {
		t.Fatal("paused operation reached owner")
	}
}

func TestTsubasaMeshSessionCSRFAndDisabledRoutes(t *testing.T) {
	engine, auth := newAPIAuthBareTestEngine(t)
	engine.GET("/test-login", func(c *gin.Context) {
		u, err := auth.userService.GetFirstUser()
		if err != nil || session.SetLoginUser(c, u) != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		token, err := session.EnsureCSRFToken(c)
		if err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.String(http.StatusOK, token)
	})
	registerTsubasaMeshRoutes(engine.Group("/panel/api/tsubasaMesh", auth.checkAPIAuth, auth.enforceTokenScope, middleware.CSRFMiddleware(getRemoteIp)), service.NewTsubasaMeshService(nil))
	login := httptest.NewRecorder()
	engine.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/test-login", nil))
	if login.Code != http.StatusOK || len(login.Result().Cookies()) == 0 {
		t.Fatal("login fixture failed")
	}
	call := func(method, path string, csrf bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/panel/api/tsubasaMesh/"+path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		cookies := login.Result().Cookies()
		req.AddCookie(cookies[len(cookies)-1])
		if csrf {
			req.Header.Set(session.CSRFHeaderName, login.Body.String())
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}
	if w := call("GET", "status", false); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "\"available\":false") {
		t.Fatal("disabled status not redacted")
	}
	if w := call("POST", "inviteRelay", false); w.Code != http.StatusForbidden {
		t.Fatalf("session mutation without CSRF: %d", w.Code)
	}
	if w := call("POST", "inviteRelay", true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "\"success\":false") {
		t.Fatalf("disabled owner accepted invite: %d", w.Code)
	}
	for _, path := range []string{"start", "enable", "execute", "profile"} {
		if w := call("POST", path, true); w.Code != http.StatusNotFound {
			t.Fatal("unsafe mesh route exists")
		}
	}
}
