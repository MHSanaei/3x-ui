package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func newLogoutTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	engine := gin.New()
	engine.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("logout-epoch-test-secret"))))
	NewIndexController(engine.Group("/"))
	engine.GET("/test-login", func(c *gin.Context) {
		user, err := (&panel.UserService{}).GetFirstUser()
		if err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		if err := session.SetLoginUser(c, user); err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusOK)
	})
	engine.GET("/test-protected", func(c *gin.Context) {
		if session.IsLogin(c) {
			c.Status(http.StatusOK)
			return
		}
		c.Status(http.StatusUnauthorized)
	})
	return engine
}

func findSessionCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == "3x-ui" {
			return c
		}
	}
	return nil
}

func requireSessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	cookie := findSessionCookie(rec)
	if cookie == nil {
		t.Fatalf("response set no 3x-ui cookie; headers=%v", rec.Header())
	}
	return cookie
}

func csrfTokenFor(t *testing.T, engine *gin.Engine, cookie *http.Cookie) (string, *http.Cookie) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/csrf-token", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /csrf-token = %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Obj string `json:"obj"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload.Obj == "" {
		t.Fatalf("csrf-token body = %q: %v", rec.Body.String(), err)
	}
	if next := findSessionCookie(rec); next != nil {
		cookie = next
	}
	return payload.Obj, cookie
}

func TestLogoutRevokesCopiedSessionCookie(t *testing.T) {
	engine := newLogoutTestEngine(t)
	svc := &panel.UserService{}
	before, err := svc.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test-login", nil))
	cookie := requireSessionCookie(t, rec)
	token, cookie := csrfTokenFor(t, engine, cookie)

	stolen := *cookie
	if code := protectedStatus(t, engine, &stolen); code != http.StatusOK {
		t.Fatalf("pre-logout cookie = %d, want 200", code)
	}

	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", token)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout = %d: %s", rec.Code, rec.Body.String())
	}

	if code := protectedStatus(t, engine, &stolen); code != http.StatusUnauthorized {
		t.Fatalf("copied pre-logout cookie after logout = %d, want 401", code)
	}
	after, err := svc.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	if after.LoginEpoch != before.LoginEpoch+1 {
		t.Fatalf("login epoch after logout = %d, want %d", after.LoginEpoch, before.LoginEpoch+1)
	}
}

func TestAnonymousLogoutDoesNotRevokeAdminSessions(t *testing.T) {
	engine := newLogoutTestEngine(t)
	svc := &panel.UserService{}
	before, err := svc.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test-login", nil))
	adminCookie := requireSessionCookie(t, rec)

	token, anonCookie := csrfTokenFor(t, engine, nil)
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(anonCookie)
	req.Header.Set("X-CSRF-Token", token)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous logout = %d: %s", rec.Code, rec.Body.String())
	}

	if code := protectedStatus(t, engine, adminCookie); code != http.StatusOK {
		t.Fatalf("admin cookie after anonymous logout = %d, want 200", code)
	}
	after, err := svc.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	if after.LoginEpoch != before.LoginEpoch {
		t.Fatalf("anonymous logout changed login epoch %d -> %d", before.LoginEpoch, after.LoginEpoch)
	}
}

func protectedStatus(t *testing.T, engine *gin.Engine, cookie *http.Cookie) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/test-protected", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec.Code
}
