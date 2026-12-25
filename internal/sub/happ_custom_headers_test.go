package sub

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/happheader"
)

// #7626: the stored value bypassed the form here, so its bad lines must be dropped on load.
func TestHappCustomHeadersFromSavedSettings(t *testing.T) {
	const profile = "happ://routing/onadd/panel-profile"
	oldFS, oldMode := distFS, gin.Mode()
	oldWriter, oldErrorWriter := gin.DefaultWriter, gin.DefaultErrorWriter
	SetDistFS(testDistFS)
	t.Cleanup(func() {
		SetDistFS(oldFS)
		gin.SetMode(oldMode)
		gin.DefaultWriter, gin.DefaultErrorWriter = oldWriter, oldErrorWriter
	})

	for _, tc := range []struct {
		name, autoDetect, userAgent, want string
	}{
		{"Happ", "true", "Happ/4.9 (Android)", "https://example.com/a"},
		{"INCY", "true", "INCY/3.0/ios", ""},
		{"v2rayN", "true", "v2rayN/7.0", ""},
		{"Happ without auto-detection", "false", "Happ/4.9 (Android)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initSubDB(t)
			seedInfoEndpointSub(t, "custom-sub", "custom@example.com")
			for key, value := range map[string]string{
				"subPath":              "/sub/",
				"subJsonPath":          "/json/",
				"subClashPath":         "/clash/",
				"subJsonEnable":        "true",
				"subClashEnable":       "true",
				"subRoutingRules":      profile,
				"subHappAutoDetect":    tc.autoDetect,
				"subHappCustomHeaders": "Routing: hijacked\nno colon here\ncheck-url-via-proxy: https://example.com/a",
			} {
				if err := database.GetDB().Where("key = ?", key).Delete(&model.Setting{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := database.GetDB().Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
					t.Fatal(err)
				}
			}
			router, err := (&Server{}).initRouter()
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/sub/custom-sub", "/json/custom-sub", "/clash/custom-sub"} {
				req := httptest.NewRequest(http.MethodGet, "https://sub.example.com"+path, nil)
				req.Header.Set("User-Agent", tc.userAgent)
				resp := httptest.NewRecorder()
				router.ServeHTTP(resp, req)
				if resp.Code != http.StatusOK {
					t.Fatalf("%s: status = %d; body=%s", path, resp.Code, resp.Body.String())
				}
				if got := resp.Header().Get("Check-Url-Via-Proxy"); got != tc.want {
					t.Errorf("%s: Check-Url-Via-Proxy = %q, want %q", path, got, tc.want)
				}
				if got := resp.Header().Get("Routing"); got == "hijacked" {
					t.Errorf("%s: a custom header replaced the panel's Routing", path)
				}
				if got := resp.Header().Get("Routing"); tc.name == "Happ" && got != profile {
					t.Errorf("%s: Routing = %q, want %q", path, got, profile)
				}
			}
		})
	}
}

// Fails when a Happ setting sends a header the custom field (#7626) still accepts.
func TestHappPanelHeadersAreReserved(t *testing.T) {
	gin.SetMode(gin.TestMode)
	send := func(cfg HappConfig) http.Header {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/sub/test", nil)
		ctx.Request.Header.Set("User-Agent", "Happ/4.9 (Android)")
		(&SUBController{happConfig: cfg}).ApplyCommonHeaders(ctx, "total=0", "12", "Title",
			"https://example.com/support", "https://example.com/profile", "News", true, "happ://routing/off", true)
		return recorder.Header()
	}

	full := HappConfig{}
	fields := reflect.ValueOf(&full).Elem()
	for i := range fields.NumField() {
		field, name := fields.Field(i), fields.Type().Field(i).Name
		switch {
		case name == "CustomHeaders":
		case field.Kind() == reflect.Bool:
			field.SetBool(true)
		case field.Kind() == reflect.String:
			field.SetString("x")
		default:
			t.Fatalf("HappConfig.%s has kind %s: teach this test to fill it", name, field.Kind())
		}
	}
	sent := send(full)

	// A setting that ignores its filler value would leave its header unchecked below.
	for i := range fields.NumField() {
		name := fields.Type().Field(i).Name
		if name == "CustomHeaders" {
			continue
		}
		without := full
		reflect.ValueOf(&without).Elem().Field(i).SetZero()
		if reflect.DeepEqual(send(without), sent) {
			t.Errorf("HappConfig.%s changes no header: give it a value this test can observe", name)
		}
	}
	for name := range sent {
		if !happheader.IsReserved(name) {
			t.Errorf("the panel sends %s, but a custom header may override it: add it to the reserved list in internal/util/happheader", name)
		}
	}
}
