package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"github.com/mhsanaei/3x-ui/v3/internal/sub"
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
	var response struct {
		Success bool `json:"success"`
	}
	if mode == "stale" {
		if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil || res.Code != http.StatusConflict || response.Success {
			t.Fatalf("stale epoch accepted: %d %s (decode: %v)", res.Code, res.Body, err)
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
		body := fullSettingsPayload(t, &settingService)
		mutate(body)
		return postSettingPayload(t, newSettingsTestRouter(), "json", body).Body.String()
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

func fullSettingsPayload(t *testing.T, settingService *service.SettingService) map[string]any {
	t.Helper()
	base, err := settingService.GetAllSetting()
	if err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	body := map[string]any{}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal settings payload: %v", err)
	}
	return body
}

func newSettingsTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	NewSettingController(router.Group("/panel/api"))
	return router
}

func postSettingPayload(t *testing.T, router *gin.Engine, transport string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	switch transport {
	case "json":
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		req = httptest.NewRequest(http.MethodPost, "/panel/api/setting/update", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
	case "form":
		form := url.Values{}
		for key, value := range body {
			if value == nil {
				continue
			}
			if s, ok := value.(string); ok {
				form.Set(key, s)
			} else {
				form.Set(key, fmt.Sprint(value))
			}
		}
		req = httptest.NewRequest(http.MethodPost, "/panel/api/setting/update", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	default:
		t.Fatalf("unknown transport %q", transport)
	}
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

func subPageRowValue(t *testing.T) (string, bool) {
	t.Helper()
	var row model.Setting
	err := database.GetDB().Where("key = ?", "subPageEnable").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read subPageEnable row: %v", err)
	}
	return row.Value, true
}

func setSubPageRowValue(t *testing.T, value string) {
	t.Helper()
	db := database.GetDB()
	if err := db.Where("key = ?", "subPageEnable").Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("delete subPageEnable row: %v", err)
	}
	if value != "<missing>" {
		if err := db.Create(&model.Setting{Key: "subPageEnable", Value: value}).Error; err != nil {
			t.Fatalf("create subPageEnable row: %v", err)
		}
	}
	service.InvalidateSettingsCache()
}

func seedSubPageRouterFixture(t *testing.T, subID string) {
	t.Helper()
	db := database.GetDB()
	rec := &model.ClientRecord{Email: "page-compat@example.com", SubID: subID, UUID: "page-compat-uuid", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed sub client: %v", err)
	}
	link := "vless://11111111-1111-1111-1111-111111111111@example.com:443?type=tcp&security=none#node"
	if err := db.Create(&model.ClientExternalLink{ClientId: rec.Id, Kind: model.ExternalLinkKindLink, Value: link, Remark: "Node", SortIndex: 1}).Error; err != nil {
		t.Fatalf("seed sub external link: %v", err)
	}
}

func assertSubPageRouter(t *testing.T, enabled bool, subID string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	controller := sub.NewSUBController(router.Group("/"),
		sub.WithSUBPageEnabled(enabled),
		sub.WithSUBJsonEnabled(true),
		sub.WithSUBClashEnabled(true),
		sub.WithSUBProfileMode(service.SubProfileModeBuiltin),
	)
	defer controller.Close()

	req := httptest.NewRequest(http.MethodGet, "/sub/"+subID+"?format=info", nil)
	req.Host = "sub.example.com"
	req.Header.Set("Accept", "text/html")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	if enabled {
		if resp.Code != http.StatusOK || !strings.Contains(resp.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("enabled info response = %d %q body=%s", resp.Code, resp.Header().Get("Content-Type"), resp.Body.String())
		}
		var info map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &info); err != nil || info["sId"] != subID {
			t.Fatalf("enabled info body = %s (err=%v)", resp.Body.String(), err)
		}
	} else if resp.Code != http.StatusNotFound || resp.Body.String() != "Not Found" {
		t.Fatalf("disabled info response = %d %q, want 404 Not Found", resp.Code, resp.Body.String())
	}

	rawReq := httptest.NewRequest(http.MethodGet, "/sub/"+subID, nil)
	rawReq.Host = "sub.example.com"
	rawResp := httptest.NewRecorder()
	router.ServeHTTP(rawResp, rawReq)
	if rawResp.Code != http.StatusOK {
		t.Fatalf("subscription body status = %d, body=%s", rawResp.Code, rawResp.Body.String())
	}
	profileHeader := rawResp.Header().Get("Profile-Web-Page-Url")
	if enabled != (profileHeader != "") {
		t.Fatalf("profile header with page enabled=%t = %q", enabled, profileHeader)
	}
}

func TestUpdateSettingSubPageEnableBackwardCompatibility(t *testing.T) {
	const subID = "page-compat"
	seed := func(t *testing.T) *service.SettingService {
		t.Helper()
		t.Setenv("XUI_DB_FOLDER", t.TempDir())
		dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
		service.InvalidateSettingsCache()
		seedSubPageRouterFixture(t, subID)
		if err := database.GetDB().Create(&model.Setting{Key: "subProfileMode", Value: service.SubProfileModeBuiltin}).Error; err != nil {
			t.Fatalf("seed subProfileMode: %v", err)
		}
		service.InvalidateSettingsCache()
		return &service.SettingService{}
	}

	type testCase struct {
		name          string
		initial       string
		submitted     string
		wantValue     string
		wantExists    bool
		wantEnabled   bool
		transports    []string
		checkRowValue bool
	}
	cases := []testCase{
		{"missing omitted", "<missing>", "omit", "", false, true, []string{"json", "form"}, false},
		{"enabled false", "true", "false", "false", true, false, []string{"json", "form"}, true},
		{"disabled omitted", "false", "omit", "false", true, false, []string{"json", "form"}, true},
		{"disabled true", "false", "true", "true", true, true, []string{"json", "form"}, true},
		{"enabled omitted", "true", "omit", "true", true, true, []string{"json", "form"}, true},
		{"disabled null", "false", "null", "false", true, false, []string{"json"}, true},
	}
	for _, tc := range cases {
		for _, transport := range tc.transports {
			t.Run(tc.name+"/"+transport, func(t *testing.T) {
				s := seed(t)
				setSubPageRowValue(t, tc.initial)
				payload := fullSettingsPayload(t, s)
				delete(payload, "subPageEnable")
				switch tc.submitted {
				case "omit":
				case "null":
					payload["subPageEnable"] = nil
				case "true":
					payload["subPageEnable"] = true
				case "false":
					payload["subPageEnable"] = false
				}
				resp := postSettingPayload(t, newSettingsTestRouter(), transport, payload)
				if resp.Code != http.StatusOK {
					t.Fatalf("update status = %d body=%s", resp.Code, resp.Body.String())
				}
				var result struct {
					Success bool `json:"success"`
				}
				if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || !result.Success {
					t.Fatalf("update response = %s (err=%v)", resp.Body.String(), err)
				}
				value, exists := subPageRowValue(t)
				if exists != tc.wantExists || (tc.checkRowValue && value != tc.wantValue) {
					t.Fatalf("stored row = %q (exists=%t), want %q (exists=%t)", value, exists, tc.wantValue, tc.wantExists)
				}
				if got, err := s.GetSubPageEnable(); err != nil || got != tc.wantEnabled {
					t.Fatalf("GetSubPageEnable = %t, %v; want %t", got, err, tc.wantEnabled)
				}
				view, err := s.GetAllSettingView()
				if err != nil {
					t.Fatal(err)
				}
				viewRaw, err := json.Marshal(view)
				if err != nil {
					t.Fatal(err)
				}
				var viewMap map[string]any
				if err := json.Unmarshal(viewRaw, &viewMap); err != nil {
					t.Fatal(err)
				}
				viewEnabled, ok := viewMap["subPageEnable"].(bool)
				if !ok || viewEnabled != tc.wantEnabled {
					t.Fatalf("GetAllSettingView subPageEnable = %#v, want boolean %t", viewMap["subPageEnable"], tc.wantEnabled)
				}
				if view.SubProfileMode != service.SubProfileModeBuiltin {
					t.Fatalf("stored profile selection changed to %q", view.SubProfileMode)
				}
				var storedProfile model.Setting
				if err := database.GetDB().Where("key = ?", "subProfileMode").First(&storedProfile).Error; err != nil || storedProfile.Value != service.SubProfileModeBuiltin {
					t.Fatalf("stored subProfileMode row = %q (%v), want builtin", storedProfile.Value, err)
				}
				// Settings read view over HTTP must return a real boolean.
				readRouter := newSettingsTestRouter()
				readReq := httptest.NewRequest(http.MethodPost, "/panel/api/setting/all", nil)
				readReq.Header.Set("Content-Type", "application/json")
				readResp := httptest.NewRecorder()
				readRouter.ServeHTTP(readResp, readReq)
				if readResp.Code != http.StatusOK {
					t.Fatalf("settings read route = %d body=%s", readResp.Code, readResp.Body.String())
				}
				var all struct {
					Success bool           `json:"success"`
					Obj     map[string]any `json:"obj"`
				}
				if err := json.Unmarshal(readResp.Body.Bytes(), &all); err != nil || !all.Success {
					t.Fatalf("settings read response = %s (err=%v)", readResp.Body.String(), err)
				}
				gotBool, ok := all.Obj["subPageEnable"].(bool)
				if !ok || gotBool != tc.wantEnabled {
					t.Fatalf("settings read subPageEnable = %#v, want boolean %t", all.Obj["subPageEnable"], tc.wantEnabled)
				}
				assertSubPageRouter(t, tc.wantEnabled, subID)
			})
		}
	}

	t.Run("empty stored value read", func(t *testing.T) {
		s := seed(t)
		setSubPageRowValue(t, "")
		if got, err := s.GetSubPageEnable(); err != nil || !got {
			t.Fatalf("GetSubPageEnable for empty stored value = %t, %v; want true", got, err)
		}
		view, err := s.GetAllSettingView()
		if err != nil {
			t.Fatal(err)
		}
		viewRaw, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		var viewMap map[string]any
		if err := json.Unmarshal(viewRaw, &viewMap); err != nil {
			t.Fatal(err)
		}
		if got, ok := viewMap["subPageEnable"].(bool); !ok || !got {
			t.Fatalf("view for empty stored value = %#v, want boolean true", viewMap["subPageEnable"])
		}
		router := newSettingsTestRouter()
		req := httptest.NewRequest(http.MethodPost, "/panel/api/setting/all", nil)
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("settings read status = %d body=%s", resp.Code, resp.Body.String())
		}
		var all struct {
			Success bool           `json:"success"`
			Obj     map[string]any `json:"obj"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &all); err != nil || !all.Success {
			t.Fatalf("settings read response = %s (err=%v)", resp.Body.String(), err)
		}
		if got, ok := all.Obj["subPageEnable"].(bool); !ok || !got {
			t.Fatalf("settings read subPageEnable = %#v, want true", all.Obj["subPageEnable"])
		}
		if value, ok := subPageRowValue(t); !ok || value != "" {
			t.Fatalf("empty stored row rewritten to %q (exists=%t)", value, ok)
		}
		assertSubPageRouter(t, true, subID)
	})
}

// #7626: API clients written before subHappCustomHeaders existed must not erase it.
func TestUpdateSettingKeepsOmittedHappCustomHeaders(t *testing.T) {
	const stored = "subscriptions-collapse: 0"
	for _, tc := range []struct {
		name   string
		submit func(payload map[string]any)
		want   string
	}{
		{"omitted", func(p map[string]any) { delete(p, "subHappCustomHeaders") }, stored},
		{"cleared", func(p map[string]any) { p["subHappCustomHeaders"] = "" }, ""},
		{"replaced", func(p map[string]any) { p["subHappCustomHeaders"] = "ping-result: icon" }, "ping-result: icon"},
	} {
		for _, transport := range []string{"json", "form"} {
			t.Run(tc.name+"/"+transport, func(t *testing.T) {
				t.Setenv("XUI_DB_FOLDER", t.TempDir())
				dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
				if err := database.GetDB().Create(&model.Setting{Key: "subHappCustomHeaders", Value: stored}).Error; err != nil {
					t.Fatal(err)
				}
				service.InvalidateSettingsCache()
				s := &service.SettingService{}
				payload := fullSettingsPayload(t, s)
				if got := payload["subHappCustomHeaders"]; got != stored {
					t.Fatalf("settings view returns %#v, want %q", got, stored)
				}
				tc.submit(payload)
				resp := postSettingPayload(t, newSettingsTestRouter(), transport, payload)
				if !strings.Contains(resp.Body.String(), `"success":true`) {
					t.Fatalf("update failed: %s", resp.Body.String())
				}
				if got, err := s.GetSubHappCustomHeaders(); err != nil || got != tc.want {
					t.Fatalf("stored headers = %q, %v; want %q", got, err, tc.want)
				}
			})
		}
	}
}

// #7626: a release that reserves another name must not turn a stored line into a block on every save.
func TestUpdateSettingIgnoresUnchangedInvalidHappCustomHeaders(t *testing.T) {
	const stored = "ping-result: icon\nTun-Mode: gvisor"
	for _, tc := range []struct {
		name      string
		submitted string
		wantOK    bool
	}{
		{"unchanged", stored, true},
		{"edited but still invalid", stored + "\nmux-enable: 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XUI_DB_FOLDER", t.TempDir())
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			if err := database.GetDB().Create(&model.Setting{Key: "subHappCustomHeaders", Value: stored}).Error; err != nil {
				t.Fatal(err)
			}
			service.InvalidateSettingsCache()
			s := &service.SettingService{}
			payload := fullSettingsPayload(t, s)
			payload["subHappCustomHeaders"] = tc.submitted
			payload["subTitle"] = "Unrelated edit"
			resp := postSettingPayload(t, newSettingsTestRouter(), "json", payload)
			if ok := strings.Contains(resp.Body.String(), `"success":true`); ok != tc.wantOK {
				t.Fatalf("save succeeded = %t, want %t; body=%s", ok, tc.wantOK, resp.Body.String())
			}
			wantTitle := ""
			if tc.wantOK {
				wantTitle = "Unrelated edit"
			}
			if got, err := s.GetSubTitle(); err != nil || got != wantTitle {
				t.Errorf("subTitle = %q, %v; want %q", got, err, wantTitle)
			}
			if got, err := s.GetSubHappCustomHeaders(); err != nil || got != stored {
				t.Errorf("stored headers = %q, %v; want %q", got, err, stored)
			}
		})
	}
}
