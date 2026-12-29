package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/xlzd/gotp"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func TestPasskeyRelyingParty(t *testing.T) {
	for _, tc := range []struct{ host, header, want string }{
		{"localhost:34256", "null", "http://localhost:34256"},
		{"panel.example.org:8443", "https://panel.example.org:8443", "https://panel.example.org:8443"},
		{"panel.example.org", "https://unrelated.example.org", ""},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/", nil)
		c.Request.Header.Set("Origin", tc.header)
		w, origin := relyingParty(c)
		if origin != tc.want {
			t.Fatalf("host %s got %q want %q", tc.host, origin, tc.want)
		}
		if w != nil {
			_, _, err := w.BeginDiscoverableLogin(webauthn.WithUserVerification("required"))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestPasskeyEnrollmentRequiresCurrentPasswordAndTOTP(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	router := gin.New()
	router.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("disposable-passkey-test-cookie"))))
	router.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	a := NewIndexController(router.Group("/"))
	const password = "enrollment test password"
	const secret = "JBSWY3DPEHPK3PXP"
	if err := a.userService.UpdateFirstUser("primary", password); err != nil {
		t.Fatal(err)
	}
	if err := a.settingService.SetTwoFactorToken(secret); err != nil {
		t.Fatal(err)
	}
	if err := a.settingService.SetTwoFactorEnable(true); err != nil {
		t.Fatal(err)
	}
	u, err := a.userService.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	var csrf string
	router.GET("/fixture", func(c *gin.Context) {
		if err := session.SetLoginUser(c, u); err != nil {
			t.Fatal(err)
		}
		csrf, err = session.EnsureCSRFToken(c)
		if err != nil {
			t.Fatal(err)
		}
	})
	fixture := httptest.NewRecorder()
	router.ServeHTTP(fixture, httptest.NewRequest(http.MethodGet, "/fixture", nil))
	cookies := fixture.Result().Cookies()
	for _, tc := range []struct {
		password       string
		withCode, want bool
	}{
		{"wrong", true, false}, {password, false, false}, {password, true, true},
	} {
		form := url.Values{"password": {tc.password}, "name": {"Work laptop"}}
		if tc.withCode {
			form.Set("twoFactorCode", gotp.NewDefaultTOTP(secret).AtTime(time.Now()))
		}
		req := httptest.NewRequest(http.MethodPost, "https://panel.example.org/passkeys/register", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set(session.CSRFHeaderName, csrf)
		req.AddCookie(cookies[len(cookies)-1])
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var result struct {
			Success bool
			Obj     struct{ Challenge string }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Success != tc.want || (result.Obj.Challenge != "") != tc.want {
			t.Fatalf("expected challenge=%t, got success=%t", tc.want, result.Success)
		}
	}
}

func TestPasskeyBeginLoginRateLimitedPerIP(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	previous := passkeyBeginLimiter
	passkeyBeginLimiter = newLoginLimiter(20, time.Minute, time.Minute)
	t.Cleanup(func() { passkeyBeginLimiter = previous })
	router := gin.New()
	router.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("disposable-passkey-test-cookie"))))
	router.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewIndexController(router.Group("/"))
	var csrf string
	router.GET("/fixture", func(c *gin.Context) {
		var err error
		csrf, err = session.EnsureCSRFToken(c)
		if err != nil {
			t.Fatal(err)
		}
	})
	fixture := httptest.NewRecorder()
	router.ServeHTTP(fixture, httptest.NewRequest(http.MethodGet, "https://panel.example.org/fixture", nil))
	cookies := fixture.Result().Cookies()
	for i := 0; i < 21; i++ {
		req := httptest.NewRequest(http.MethodPost, "https://panel.example.org/passkeys/login", nil)
		req.Header.Set(session.CSRFHeaderName, csrf)
		req.AddCookie(cookies[len(cookies)-1])
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var result struct {
			Success bool
			Obj     struct{ Challenge string }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		want := i < 20
		if result.Success != want || (result.Obj.Challenge != "") != want {
			t.Fatalf("request %d: success=%t challenge=%q, want success=%t", i+1, result.Success, result.Obj.Challenge, want)
		}
	}
}

func TestPasskeyRegisterBindsJSONTwoFactorCode(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	router := gin.New()
	router.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("disposable-passkey-test-cookie"))))
	router.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	a := NewIndexController(router.Group("/"))
	const password = "enrollment test password"
	const secret = "JBSWY3DPEHPK3PXP"
	if err := a.userService.UpdateFirstUser("primary", password); err != nil {
		t.Fatal(err)
	}
	if err := a.settingService.SetTwoFactorToken(secret); err != nil {
		t.Fatal(err)
	}
	if err := a.settingService.SetTwoFactorEnable(true); err != nil {
		t.Fatal(err)
	}
	u, err := a.userService.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	var csrf string
	router.GET("/fixture", func(c *gin.Context) {
		if err := session.SetLoginUser(c, u); err != nil {
			t.Fatal(err)
		}
		csrf, err = session.EnsureCSRFToken(c)
		if err != nil {
			t.Fatal(err)
		}
	})
	fixture := httptest.NewRecorder()
	router.ServeHTTP(fixture, httptest.NewRequest(http.MethodGet, "/fixture", nil))
	cookies := fixture.Result().Cookies()
	body, err := json.Marshal(map[string]string{
		"name":          "Work laptop",
		"password":      password,
		"twoFactorCode": gotp.NewDefaultTOTP(secret).AtTime(time.Now()),
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "https://panel.example.org/passkeys/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(session.CSRFHeaderName, csrf)
	req.AddCookie(cookies[len(cookies)-1])
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var result struct {
		Success bool
		Obj     struct{ Challenge string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Success || result.Obj.Challenge == "" {
		t.Fatalf("json register failed: success=%t challenge=%q body=%s", result.Success, result.Obj.Challenge, rec.Body.String())
	}
}
