package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func newLogoutTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	engine := gin.New()
	engine.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("logout-test-secret"))))
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
	})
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
	engine.GET("/test-login-before-ids", func(c *gin.Context) {
		s := sessions.Default(c)
		s.Set("LOGIN_USER", 1)
		s.Set("LOGIN_EPOCH", int64(0))
		if err := s.Save(); err != nil {
			c.Status(http.StatusInternalServerError)
		}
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

func loginCookie(t *testing.T, engine *gin.Engine, path string) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return requireSessionCookie(t, rec)
}

func postLogout(t *testing.T, engine *gin.Engine, cookie *http.Cookie, token string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", token)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout = %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestLogoutEndsEveryCopyOfItsOwnSessionOnly(t *testing.T) {
	engine := newLogoutTestEngine(t)
	copied := loginCookie(t, engine, "/test-login")
	other := loginCookie(t, engine, "/test-login")
	token, cookie := csrfTokenFor(t, engine, copied)
	for name, c := range map[string]*http.Cookie{"copy taken at login": copied, "current cookie": cookie, "other login": other} {
		if code := protectedStatus(t, engine, c); code != http.StatusOK {
			t.Fatalf("%s before logout = %d, want 200", name, code)
		}
	}

	if body := postLogout(t, engine, cookie, token); body != `{"success":true}` {
		t.Fatalf("logout body = %s", body)
	}

	if code := protectedStatus(t, engine, copied); code != http.StatusUnauthorized {
		t.Errorf("copy taken at login = %d after logout, want 401", code)
	}
	if code := protectedStatus(t, engine, cookie); code != http.StatusUnauthorized {
		t.Errorf("copy of the current cookie = %d after logout, want 401", code)
	}
	if code := protectedStatus(t, engine, other); code != http.StatusOK {
		t.Errorf("another login = %d after logout, want 200", code)
	}

	// The record is dropped once no copy can be valid, so asking for a token must not renew one.
	_, renewed := csrfTokenFor(t, engine, copied)
	if err := database.GetDB().Where("1 = 1").Delete(&model.RevokedSession{}).Error; err != nil {
		t.Fatal(err)
	}
	if code := protectedStatus(t, engine, renewed); code != http.StatusUnauthorized {
		t.Errorf("copy renewed through /csrf-token = %d, want 401", code)
	}
}

func TestLogoutOfALoginWithoutAnIDEndsItsCopies(t *testing.T) {
	engine := newLogoutTestEngine(t)
	copied := loginCookie(t, engine, "/test-login-before-ids")
	token, cookie := csrfTokenFor(t, engine, copied)
	if code := protectedStatus(t, engine, copied); code != http.StatusOK {
		t.Fatalf("login from before the update = %d, want 200", code)
	}
	postLogout(t, engine, cookie, token)
	if code := protectedStatus(t, engine, copied); code != http.StatusUnauthorized {
		t.Fatalf("copy after logout = %d, want 401", code)
	}
}

func TestLogoutReportsARevocationThatFailed(t *testing.T) {
	engine := newLogoutTestEngine(t)
	copied := loginCookie(t, engine, "/test-login")
	token, cookie := csrfTokenFor(t, engine, copied)
	err := database.GetDB().Callback().Create().Before("gorm:create").Register("refuse_revocation", func(tx *gorm.DB) {
		if tx.Statement.Table == "revoked_sessions" {
			_ = tx.AddError(errors.New("disk full"))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if body := postLogout(t, engine, cookie, token); body != `{"success":false,"msg":"somethingWentWrong","obj":null}` {
		t.Fatalf("logout body = %s, want the failure", body)
	}
}

func TestAnonymousLogoutDoesNotRevokeAdminSessions(t *testing.T) {
	engine := newLogoutTestEngine(t)
	adminCookie := loginCookie(t, engine, "/test-login")
	token, anonCookie := csrfTokenFor(t, engine, nil)
	postLogout(t, engine, anonCookie, token)

	if code := protectedStatus(t, engine, adminCookie); code != http.StatusOK {
		t.Fatalf("admin cookie after anonymous logout = %d, want 200", code)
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
