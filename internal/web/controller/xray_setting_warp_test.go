package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestWarpIntervalReportsClockPersistenceFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	db := database.GetDB()
	for _, setting := range []*model.Setting{
		{Key: "warpUpdateInterval", Value: "0"},
		{Key: "warpLastUpdate", Value: "0"},
	} {
		if err := db.Create(setting).Error; err != nil {
			t.Fatalf("seed %s: %v", setting.Key, err)
		}
	}

	const callback = "test:fail_warp_clock_update"
	errInjected := errors.New("injected WARP clock persistence failure")
	if err := db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		setting, ok := tx.Statement.Model.(*model.Setting)
		if ok && setting.Key == "warpLastUpdate" {
			tx.AddError(errInjected)
		}
	}); err != nil {
		t.Fatalf("register update callback: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Update().Remove(callback); err != nil {
			t.Errorf("remove update callback: %v", err)
		}
	})

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewXraySettingController(engine.Group("/panel/api"))
	form := url.Values{"interval": {"7"}}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/xray/warp/interval", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("interval update reported success after clock persistence failure: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), errInjected.Error()) {
		t.Fatalf("response omitted clock persistence error: %s", w.Body.String())
	}
}

// enabled and prepend decide which subscription outbounds the core runs, so an edit
// must schedule a reload like the sibling handlers do.
func TestUpdateOutboundSubSchedulesXrayReload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	sub := &model.OutboundSubscription{Url: "https://provider.example/sub", TagPrefix: "p-", Enabled: true}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	a := NewXraySettingController(engine.Group("/panel/api"))
	a.XrayService.IsNeedRestartAndSetFalse()
	form := url.Values{"url": {"https://1.1.1.1/sub"}, "enabled": {"false"}}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/xray/outbound-subs/"+strconv.Itoa(sub.Id), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
	}
	if !a.XrayService.IsNeedRestartAndSetFalse() {
		t.Fatalf("disabling an outbound subscription did not schedule an Xray reload")
	}
}

// A refused save must leave nothing behind: the stored template would go live at the next restart.
func TestUpdateXraySettingStoresNothingWhenTheTestURLIsRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewXraySettingController(engine.Group("/panel/api"))
	settings := service.SettingService{}
	before, err := settings.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	form := url.Values{"xraySetting": {baseTemplate}, "outboundTestUrl": {"ftp://probe.example/204"}}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/xray/update", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"success":false`) {
		t.Fatalf("update = %s, want the test URL refused", rec.Body.String())
	}
	if after, err := settings.GetXrayConfigTemplate(); err != nil || after != before {
		t.Fatalf("the refused save stored the template (%v):\n%s", err, after)
	}
}

func TestVPNActionsRefuseAnUnknownAction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	engine := gin.New()
	NewXraySettingController(engine.Group("/panel/api"))
	for _, provider := range []string{"warp", "nord", "pia"} {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/panel/api/xray/"+provider+"/changeip", nil))
		if !strings.Contains(rec.Body.String(), `"success":false`) {
			t.Errorf("%s: %s, want the action refused", provider, rec.Body.String())
		}
	}
}

const baseTemplate = `{"log":{"loglevel":"warning"},"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService"]},"inbounds":[{"tag":"api","listen":"127.0.0.1","protocol":"dokodemo-door","settings":{"address":"127.0.0.1"}}],"outbounds":[{"tag":"direct","protocol":"freedom","settings":{}}],"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},"stats":{},"policy":{"levels":{"0":{"statsUserDownlink":true,"statsUserUplink":true}},"system":{"statsInboundDownlink":true,"statsInboundUplink":true}}}`

// The config is saved and only waits for its database, so the operator must not be told
// that the save failed; the download is held until the response has been read.
func TestUpdateXraySettingReportsAGeofileStillDownloadingAsSaved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	gin.SetMode(gin.TestMode)
	tmp := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", tmp)
	t.Setenv("XUI_BIN_FOLDER", tmp)
	t.Setenv("XRAY_LOCATION_ASSET", tmp)
	t.Setenv("xray.location.asset", tmp)
	dbtest.InitDB(t, filepath.Join(tmp, "x-ui.db"))

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	a := NewXraySettingController(engine.Group("/panel/api"))
	t.Cleanup(func() {
		_ = a.XrayService.StopXray()
		_ = a.XrayService.IsNeedRestartAndSetFalse()
	})
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("26.10.21", true)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "xrayTemplateConfig", Value: baseTemplate}).Error; err != nil {
		t.Fatal(err)
	}
	if err := a.XrayService.RestartXray(true); err != nil || !a.XrayService.IsXrayRunning() {
		t.Fatalf("seed running fake core: running=%v err=%v", a.XrayService.IsXrayRunning(), err)
	}

	const payload = "iran ranges"
	sum := sha256.Sum256([]byte(payload))
	hold := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/ir/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ir/releases/download/v1/geoip.dat", http.StatusFound)
	})
	mux.HandleFunc("/ir/releases/download/v1/geoip.dat", func(w http.ResponseWriter, _ *http.Request) {
		<-hold
		_, _ = w.Write([]byte(payload))
	})
	mux.HandleFunc("/ir/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "%s  geoip.dat\n", hex.EncodeToString(sum[:]))
	})
	upstream := httptest.NewServer(mux)
	t.Cleanup(upstream.Close)
	t.Cleanup(service.SetGeofileUpstreamForTest("geoip_IR.dat", upstream.URL+"/ir", "geoip.dat"))
	t.Cleanup(sync.OnceFunc(func() { close(hold) }))

	routed := strings.Replace(baseTemplate, `"rules":[`, `"rules":[{"type":"field","ip":["ext:geoip_IR.dat:ir"],"outboundTag":"direct"},`, 1)
	form := url.Values{"xraySetting": {routed}}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/xray/update", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	const want = `{"success":true,"msg":"pages.settings.toasts.geofileDownloading","obj":null}`
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != want {
		t.Fatalf("POST /panel/api/xray/update = %d %s, want %s", rec.Code, got, want)
	}
}

func TestUpdateXraySettingLiftsActiveBuildCooldownImmediately(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tmp := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", tmp)
	t.Setenv("XUI_BIN_FOLDER", tmp)
	// Isolate asset env vars so ensureXrayAssetLocation cannot leak tmp into geodata tests.
	t.Setenv("XRAY_LOCATION_ASSET", tmp)
	t.Setenv("xray.location.asset", tmp)
	dbtest.InitDB(t, filepath.Join(tmp, "x-ui.db"))

	const updatedTemplate = `{"log":{"loglevel":"debug"},"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService"]},"inbounds":[{"tag":"api","listen":"127.0.0.1","protocol":"dokodemo-door","settings":{"address":"127.0.0.1"}}],"outbounds":[{"tag":"direct","protocol":"freedom","settings":{}}],"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},"stats":{},"policy":{"levels":{"0":{"statsUserDownlink":true,"statsUserUplink":true}},"system":{"statsInboundDownlink":true,"statsInboundUplink":true}}}`

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	a := NewXraySettingController(engine.Group("/panel/api"))
	t.Cleanup(func() {
		_ = a.XrayService.StopXray()
		_ = a.XrayService.IsNeedRestartAndSetFalse()
	})

	if runtime.GOOS != "windows" {
		binPath := xray.GetBinaryPath()
		if err := os.MkdirAll(filepath.Dir(binPath), 0o700); err != nil {
			t.Fatal(err)
		}
		script := testxray.CoreScript("26.10.21", true)
		if err := os.WriteFile(binPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.Setting{Key: "xrayTemplateConfig", Value: baseTemplate}).Error; err != nil {
			t.Fatal(err)
		}
		if err := a.XrayService.RestartXray(true); err != nil || !a.XrayService.IsXrayRunning() {
			t.Fatalf("seed running fake core: running=%v err=%v", a.XrayService.IsXrayRunning(), err)
		}
		if err := database.GetDB().Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").Update("value", "{ invalid json").Error; err != nil {
			t.Fatal(err)
		}
		service.InvalidateSettingKey("xrayTemplateConfig")
	} else if err := database.GetDB().Create(&model.Setting{Key: "xrayTemplateConfig", Value: "{ invalid json"}).Error; err != nil {
		t.Fatal(err)
	}
	a.XrayService.IsNeedRestartAndSetFalse()

	// Seed shared build cooldown with no pre-existing pending flags.
	if err := a.XrayService.RestartXrayFrom(false, service.XrayOriginWatchdog); err == nil || errors.Is(err, service.ErrXrayCandidateDeferred) {
		if runtime.GOOS == "windows" {
			if err := a.XrayService.RestartXray(true); err == nil || errors.Is(err, service.ErrXrayCandidateDeferred) {
				t.Fatalf("initial build failure = %v, want real error", err)
			}
		} else {
			t.Fatalf("initial build failure = %v, want real error", err)
		}
	}
	if _, preBuild := service.XrayPreBuildDeferral(a.XrayService.RestartXrayFrom(false, service.XrayOriginWatchdog)); !preBuild {
		t.Fatal("second attempt was not pre-build deferred")
	}

	form := url.Values{"xraySetting": {updatedTemplate}}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/xray/update", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("POST /panel/api/xray/update = %d %s", rec.Code, rec.Body.String())
	}

	if runtime.GOOS != "windows" {
		if !a.XrayService.IsXrayRunning() {
			t.Fatal("core stopped instead of applying saved template correction")
		}
		raw, err := os.ReadFile(xray.GetConfigPath())
		if err != nil {
			t.Fatalf("read applied xray config: %v", err)
		}
		if !strings.Contains(string(raw), `"debug"`) {
			t.Fatalf("saved template correction was not applied to running core: %s", string(raw))
		}
		return
	}
	if _, preBuild := service.XrayPreBuildDeferral(a.XrayService.RestartXrayFrom(false, service.XrayOriginWatchdog)); preBuild {
		t.Fatal("saving a valid xrayTemplateConfig did not lift active pre-build cooldown")
	}
}
