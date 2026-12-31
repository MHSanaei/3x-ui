package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
	body, _ := postLogoutCookie(t, engine, cookie, token)
	return body
}

// postLogoutCookie also returns the cookie a browser holds after the answer.
func postLogoutCookie(t *testing.T, engine *gin.Engine, cookie *http.Cookie, token string) (string, *http.Cookie) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", token)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout = %d: %s", rec.Code, rec.Body.String())
	}
	if next := findSessionCookie(rec); next != nil {
		cookie = next
	}
	return rec.Body.String(), cookie
}

func TestLogoutEndsEveryCopyOfItsOwnSessionOnly(t *testing.T) {
	engine := newLogoutTestEngine(t)
	before := time.Now()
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

	var ended model.RevokedSession
	if err := database.GetDB().Take(&ended).Error; err != nil {
		t.Fatal(err)
	}
	if left := ended.ExpiresAt - before.UnixMilli(); left < int64(30*24*time.Hour/time.Millisecond) {
		t.Errorf("the record is kept for %d ms, less than the 30 days the store accepts a cookie", left)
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

func TestLogoutDropsTheRecordsNoCopyCanUseAnyMore(t *testing.T) {
	engine := newLogoutTestEngine(t)
	now := time.Now()
	for id, expires := range map[string]time.Time{"expired": now.Add(-time.Minute), "running": now.Add(time.Minute)} {
		if err := database.GetDB().Create(&model.RevokedSession{Id: id, ExpiresAt: expires.UnixMilli()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	token, cookie := csrfTokenFor(t, engine, loginCookie(t, engine, "/test-login"))
	postLogout(t, engine, cookie, token)

	var kept []string
	if err := database.GetDB().Model(&model.RevokedSession{}).Where("id IN ?", []string{"expired", "running"}).Pluck("id", &kept).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(kept, []string{"running"}) {
		t.Fatalf("records kept = %v, want only the running one", kept)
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

// failTable makes every read or write of one table fail until the returned func restores it.
func failTable(t *testing.T, operation, table string) (restore func()) {
	t.Helper()
	const name = "fail_table"
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}
	callbacks := database.GetDB().Callback()
	register, remove := callbacks.Query().Before("gorm:query").Register, callbacks.Query().Remove
	if operation == "write" {
		register, remove = callbacks.Create().Before("gorm:create").Register, callbacks.Create().Remove
	}
	if err := register(name, fail); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := remove(name); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAFailedLogoutSaysSoAndCanBeRetried(t *testing.T) {
	for _, tc := range []struct{ name, operation, table string }{
		{"the user cannot be read", "read", "users"},
		{"the ended logins cannot be read", "read", "revoked_sessions"},
		{"the end cannot be recorded", "write", "revoked_sessions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := newLogoutTestEngine(t)
			copied := loginCookie(t, engine, "/test-login")
			token, cookie := csrfTokenFor(t, engine, copied)

			restore := failTable(t, tc.operation, tc.table)
			body, next := postLogoutCookie(t, engine, cookie, token)
			restore()
			if body != `{"success":false,"msg":"somethingWentWrong","obj":null}` {
				t.Fatalf("logout body = %s, want the failure", body)
			}

			if body, _ := postLogoutCookie(t, engine, next, token); body != `{"success":true}` {
				t.Fatalf("second logout body = %s", body)
			}
			if code := protectedStatus(t, engine, copied); code != http.StatusUnauthorized {
				t.Fatalf("copy after the second logout = %d, want 401", code)
			}
		})
	}
}

func TestAnEndedLoginStaysOutWhileItCannotBeChecked(t *testing.T) {
	engine := newLogoutTestEngine(t)
	copied := loginCookie(t, engine, "/test-login")
	token, cookie := csrfTokenFor(t, engine, copied)
	postLogout(t, engine, cookie, token)

	restore := failTable(t, "read", "revoked_sessions")
	status := protectedStatus(t, engine, copied)
	req := httptest.NewRequest(http.MethodGet, "/csrf-token", nil)
	req.AddCookie(copied)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	restore()

	if status != http.StatusUnauthorized {
		t.Errorf("ended login = %d while the check fails, want 401", status)
	}
	if signed := findSessionCookie(rec); signed != nil {
		t.Error("/csrf-token signed the ended login again while the check failed")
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
