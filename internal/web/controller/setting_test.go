package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xlzd/gotp"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/discord"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func TestUpdateUserRefreshesLoginEpochAndRevokesOldSessions(t *testing.T) {
	testUpdateUserEpoch(t, "normal")
}

func TestUpdateUserDoesNotInheritConcurrentRevocationEpoch(t *testing.T) {
	testUpdateUserEpoch(t, "later-revocation")
}

func TestUpdateUserStaleEpochConflictLeavesCredentialsAndTwoFactorUnchanged(t *testing.T) {
	testUpdateUserEpoch(t, "stale")
}

// revokeAfterCredentialUpdate bumps the login epoch right behind the route's credential
// write, as a revocation landing before the handler mints its cookie would.
func revokeAfterCredentialUpdate(t *testing.T) {
	t.Helper()
	const hook = "test:revoke-after-credential-update"
	db := database.GetDB()
	fired := false
	err := db.Callback().Update().After("gorm:update").Register(hook, func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]any)
		if fired || tx.Error != nil || !ok || values["username"] != "updated-admin" {
			return
		}
		fired = true
		bump := tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE users SET login_epoch = login_epoch + 1")
		if bump.Error != nil {
			t.Errorf("revoke behind the credential update: %v", bump.Error)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Update().Remove(hook)
		if !fired {
			t.Error("the revocation never ran behind the credential update")
		}
	})
}

func testUpdateUserEpoch(t *testing.T, mode string) {
	t.Helper()
	engine, auth := newAPIAuthTestEngine(t)
	api := engine.Group("/panel/api", auth.checkAPIAuth, auth.enforceTokenScope, middleware.CSRFMiddleware(getRemoteIp))
	if mode == "stale" {
		api.Use(func(c *gin.Context) {
			// Retain the authenticated snapshot and interleave a revocation before the handler writes.
			session.SetAPIAuthUser(c, session.GetLoginUser(c))
			if err := auth.userService.BumpLoginEpoch(); err != nil {
				t.Fatal(err)
			}
		})
	}
	settings := NewSettingController(api)
	if mode == "later-revocation" {
		revokeAfterCredentialUpdate(t)
	}
	engine.GET("/test-csrf", func(c *gin.Context) {
		token, err := session.EnsureCSRFToken(c)
		if err != nil {
			t.Fatal(err)
		}
		c.String(http.StatusOK, token)
	})

	user, err := auth.userService.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auth.userService.UpdateUserWithEpoch(user.Id, user.LoginEpoch, "epoch-admin", "old-password"); err != nil {
		t.Fatal(err)
	}
	before, err := auth.userService.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	key := model.Passkey{UserID: before.Id, CredentialID: "test-epoch"}
	if err := database.GetDB().Create(&key).Error; err != nil {
		t.Fatal(err)
	}
	const secret = "JBSWY3DPEHPK3PXP"
	if err := settings.settingService.SetTwoFactorToken(secret); err != nil {
		t.Fatal(err)
	}
	if err := settings.settingService.SetTwoFactorEnable(true); err != nil {
		t.Fatal(err)
	}

	request := func(method, path, body string, login *http.Cookie, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		if login != nil {
			req.AddCookie(login)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	login := func() *http.Cookie {
		t.Helper()
		rec := request(http.MethodGet, "/test-login", "", nil, "")
		cookies := rec.Result().Cookies()
		if rec.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != "3x-ui" {
			t.Fatalf("login did not issue a session cookie: %d %s", rec.Code, rec.Body)
		}
		return cookies[0]
	}
	actor, stale := login(), login()
	for _, browser := range []*http.Cookie{actor, stale} {
		if rec := request(http.MethodGet, "/panel/api/ping", "", browser, ""); rec.Code != http.StatusOK {
			t.Fatalf("initial session was not authenticated: %d %s", rec.Code, rec.Body)
		}
	}
	csrf := request(http.MethodGet, "/test-csrf", "", actor, "")
	if csrf.Code != http.StatusOK || csrf.Body.Len() == 0 {
		t.Fatalf("failed to obtain CSRF token: %d %s", csrf.Code, csrf.Body)
	}
	if cookies := csrf.Result().Cookies(); len(cookies) > 0 {
		actor = cookies[0]
	}
	update := `{"oldUsername":"epoch-admin","oldPassword":"old-password","newUsername":"updated-admin","newPassword":"new-password","twoFactorCode":"` +
		gotp.NewDefaultTOTP(secret).AtTime(time.Now()) + `"}`
	res := request(http.MethodPost, "/panel/api/setting/updateUser", update, actor, csrf.Body.String())
	keys, err := auth.userService.Passkeys(before.Id)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Success bool `json:"success"`
	}
	if mode == "stale" {
		if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil || res.Code != http.StatusConflict || response.Success {
			t.Fatalf("stale epoch accepted: %d %s (decode: %v)", res.Code, res.Body, err)
		}
		if len(keys) != 1 || keys[0] != key {
			t.Fatal("stale update changed passkeys")
		}
		if cookies := res.Result().Cookies(); len(cookies) != 0 {
			t.Fatal("stale update minted a session cookie")
		}
		after, err := auth.userService.GetFirstUser()
		if err != nil {
			t.Fatal(err)
		}
		if after.LoginEpoch != before.LoginEpoch+1 || after.Username != before.Username || after.Password != before.Password {
			t.Fatalf("stale update changed credentials or incremented epoch: before=%d after=%d", before.LoginEpoch, after.LoginEpoch)
		}
		enabled, err := settings.settingService.GetTwoFactorEnable()
		if err != nil || !enabled {
			t.Fatalf("stale update disabled 2FA: %v (%v)", enabled, err)
		}
		token, err := settings.settingService.GetTwoFactorToken()
		if err != nil || token != secret {
			t.Fatalf("stale update changed the 2FA token: %v", err)
		}
		if rec := request(http.MethodGet, "/panel/api/ping", "", actor, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("stale session remained authenticated: %d", rec.Code)
		}
		return
	}
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil || res.Code != http.StatusOK || !response.Success {
		t.Fatalf("credential update failed: %d %s (decode: %v)", res.Code, res.Body, err)
	}
	if len(keys) != 0 {
		t.Fatal("credential update left passkeys active")
	}
	cookies := res.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "3x-ui" {
		t.Fatal("credential update did not issue a refreshed login cookie")
	}
	after, err := auth.userService.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	wantEpoch := before.LoginEpoch + 1
	wantStatus := http.StatusOK
	if mode == "later-revocation" {
		wantEpoch++
		wantStatus = http.StatusUnauthorized
	}
	if after.LoginEpoch != wantEpoch || after.Username != "updated-admin" || !crypto.CheckPasswordHash(after.Password, "new-password") {
		t.Fatalf("credential update did not persist the new epoch and credentials: epoch %d -> %d, username %q", before.LoginEpoch, after.LoginEpoch, after.Username)
	}
	if rec := request(http.MethodGet, "/panel/api/ping", "", cookies[0], ""); rec.Code != wantStatus {
		t.Errorf("refreshed login status = %d, want %d: %s", rec.Code, wantStatus, rec.Body)
	}
	if rec := request(http.MethodGet, "/panel/api/ping", "", stale, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("old session survived credential update: %d %s", rec.Code, rec.Body)
	}
	enabled, err := settings.settingService.GetTwoFactorEnable()
	if err != nil || enabled {
		t.Fatalf("successful credential update failed to disable 2FA: %v (%v)", enabled, err)
	}
	if token, err := settings.settingService.GetTwoFactorToken(); err != nil || token != "" {
		t.Fatalf("successful credential update failed to clear the 2FA token: %v", err)
	}
}

func TestValidateRegex(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	NewSettingController(router.Group("/panel/api"))

	tests := []struct {
		name    string
		body    string
		success bool
	}{
		{name: "Go RE2 inline flag", body: `{"regex":"(?m)^general-purpose$"}`, success: true},
		{name: "invalid expression", body: `{"regex":"["}`, success: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/panel/api/setting/validateRegex", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()

			router.ServeHTTP(resp, req)

			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
			}
			needle := `"success":true`
			if !tt.success {
				needle = `"success":false`
			}
			if !strings.Contains(resp.Body.String(), needle) {
				t.Fatalf("body = %s, want %s", resp.Body.String(), needle)
			}
		})
	}
}

func TestAPITokenMutationRoutesEnforceExpectedScope(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	row := &model.ApiToken{Name: "route-scope", Token: crypto.HashTokenSHA256("token"), Enabled: true, Scope: model.ApiScopeNodeSync}
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatalf("seed token: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	NewSettingController(router.Group("/panel/api"))
	for _, path := range []string{
		"/panel/api/setting/apiTokens/delete/" + strconv.Itoa(row.Id),
		"/panel/api/setting/apiTokens/setEnabled/" + strconv.Itoa(row.Id),
	} {
		body := `{"expectedScope":"admin","enabled":false}`
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if !strings.Contains(resp.Body.String(), `"success":false`) {
			t.Fatalf("%s accepted wrong expected scope: %s", path, resp.Body.String())
		}
	}
	var stored model.ApiToken
	if err := database.GetDB().First(&stored, row.Id).Error; err != nil {
		t.Fatalf("token was deleted by wrong scope: %v", err)
	}
	if !stored.Enabled {
		t.Fatal("token was disabled by wrong scope")
	}
}

// GHSA-xqqw-jqqv-99h6: a save that keeps 2FA enabled must not be able to
// rebind the authenticator without presenting a current code.
func TestUpdateSettingRequiresCodeToReplaceTwoFactorToken(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))

	settingService := service.SettingService{}
	if err := settingService.SetTwoFactorToken("ORIGINALSECRET234567"); err != nil {
		t.Fatalf("seed token: %v", err)
	}
	if err := settingService.SetTwoFactorEnable(true); err != nil {
		t.Fatalf("seed enable: %v", err)
	}

	post := func(t *testing.T, mutate func(map[string]any)) string {
		t.Helper()
		base, err := settingService.GetAllSetting()
		if err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		raw, err := json.Marshal(base)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		body := map[string]any{}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		mutate(body)
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}

		gin.SetMode(gin.TestMode)
		router := gin.New()
		NewSettingController(router.Group("/panel/api"))
		req := httptest.NewRequest(http.MethodPost, "/panel/api/setting/update", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp.Body.String()
	}

	t.Run("rebind without code is rejected", func(t *testing.T) {
		got := post(t, func(body map[string]any) {
			body["twoFactorEnable"] = true
			body["twoFactorToken"] = "ATTACKERSECRET567890"
		})
		if !strings.Contains(got, `"success":false`) {
			t.Fatalf("rebind without a 2FA code was accepted: %s", got)
		}
		stored, err := settingService.GetTwoFactorToken()
		if err != nil {
			t.Fatalf("GetTwoFactorToken: %v", err)
		}
		if stored != "ORIGINALSECRET234567" {
			t.Fatalf("stored 2FA secret = %q, want it unchanged", stored)
		}
	})

	t.Run("ordinary save with redacted token still succeeds", func(t *testing.T) {
		got := post(t, func(body map[string]any) {
			body["twoFactorEnable"] = true
			body["twoFactorToken"] = ""
		})
		if !strings.Contains(got, `"success":true`) {
			t.Fatalf("normal settings save was rejected: %s", got)
		}
		stored, err := settingService.GetTwoFactorToken()
		if err != nil {
			t.Fatalf("GetTwoFactorToken: %v", err)
		}
		if stored != "ORIGINALSECRET234567" {
			t.Fatalf("stored 2FA secret = %q, want it preserved", stored)
		}
	})
}

func TestTestDiscordEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. Service not initialized
	SetDiscordService(nil)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewSettingController(router.Group("/panel/api"))

	req := httptest.NewRequest(http.MethodPost, "/panel/api/setting/testDiscord", nil)
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if !strings.Contains(resp.Body.String(), `"success":false`) || !strings.Contains(resp.Body.String(), "pages.settings.discordNotInitialized") {
		t.Fatalf("expected uninitialized error, got %s", resp.Body.String())
	}

	// Setup DB
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	t.Cleanup(func() { SetDiscordService(nil) })

	settingService := service.SettingService{}
	svc := discord.NewDiscordService(settingService)
	SetDiscordService(svc)

	// 2. Discord bot disabled
	_ = settingService.SetDiscordBotEnable(false)
	req = httptest.NewRequest(http.MethodPost, "/panel/api/setting/testDiscord", nil)
	resp = httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if !strings.Contains(resp.Body.String(), `"success":false`) || !strings.Contains(resp.Body.String(), "pages.settings.discordBotNotEnabled") {
		t.Fatalf("expected disabled error, got %s", resp.Body.String())
	}

	// 3. Discord bot enabled but missing config
	_ = settingService.SetDiscordBotEnable(true)
	req = httptest.NewRequest(http.MethodPost, "/panel/api/setting/testDiscord", nil)
	resp = httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if !strings.Contains(resp.Body.String(), `"success":false`) || !strings.Contains(resp.Body.String(), "pages.settings.discordTestFailed") {
		t.Fatalf("expected send failure error, got %s", resp.Body.String())
	}

	// 4. Discord bot enabled with working server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id": "msg-1"}`))
	}))
	defer server.Close()

	_ = settingService.SetDiscordBotToken("test-bot-token")
	_ = settingService.SetDiscordChannelId("123456789")
	svc.SetBaseURL(server.URL)
	svc.SetHTTPClient(server.Client())

	req = httptest.NewRequest(http.MethodPost, "/panel/api/setting/testDiscord", nil)
	resp = httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if !strings.Contains(resp.Body.String(), `"success":true`) || !strings.Contains(resp.Body.String(), "pages.settings.discordTestSuccess") {
		t.Fatalf("expected success, got %s", resp.Body.String())
	}
}
