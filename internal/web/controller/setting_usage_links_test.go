package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const usageLinksKey = "subShowUsageOnAllLinks"

func usageLinksRow(t *testing.T) (string, bool) {
	t.Helper()
	var row model.Setting
	err := database.GetDB().Where("key = ?", usageLinksKey).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read %s row: %v", usageLinksKey, err)
	}
	return row.Value, true
}

func setUsageLinksRow(t *testing.T, value string) {
	t.Helper()
	db := database.GetDB()
	if err := db.Where("key = ?", usageLinksKey).Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if value != "<missing>" {
		if err := db.Create(&model.Setting{Key: usageLinksKey, Value: value}).Error; err != nil {
			t.Fatal(err)
		}
	}
	service.InvalidateSettingsCache()
}

// postFullSettings sends the panel's own full settings, as an older client would,
// with the usage field set to submitted: "omit", "null", "true" or "false".
func postFullSettings(t *testing.T, transport, submitted string) *httptest.ResponseRecorder {
	t.Helper()
	base, err := (&service.SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	delete(body, usageLinksKey)
	switch submitted {
	case "null":
		body[usageLinksKey] = nil
	case "true":
		body[usageLinksKey] = true
	case "false":
		body[usageLinksKey] = false
	}

	var req *http.Request
	if transport == "json" {
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req = httptest.NewRequest(http.MethodPost, "/panel/api/setting/update", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
	} else {
		form := url.Values{}
		for key, value := range body {
			if value != nil {
				form.Set(key, fmt.Sprint(value))
			}
		}
		req = httptest.NewRequest(http.MethodPost, "/panel/api/setting/update", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	NewSettingController(router.Group("/panel/api"))
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

func TestUpdateSettingUsageOnAllLinksBackwardCompatibility(t *testing.T) {
	cases := []struct {
		name       string
		initial    string
		submitted  string
		wantRow    string
		wantExists bool
		wantRender bool
		transports []string
	}{
		{"missing, omitted", "<missing>", "omit", "", false, false, []string{"json", "form"}},
		{"enabled, omitted", "true", "omit", "true", true, true, []string{"json", "form"}},
		{"disabled, omitted", "false", "omit", "false", true, false, []string{"json", "form"}},
		{"enabled, explicit false", "true", "false", "false", true, false, []string{"json", "form"}},
		{"disabled, explicit true", "false", "true", "true", true, true, []string{"json", "form"}},
		{"enabled, null", "true", "null", "true", true, true, []string{"json"}},
		{"missing, explicit true", "<missing>", "true", "true", true, true, []string{"json", "form"}},
	}
	for _, tc := range cases {
		for _, transport := range tc.transports {
			t.Run(tc.name+"/"+transport, func(t *testing.T) {
				t.Setenv("XUI_DB_FOLDER", t.TempDir())
				dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
				service.InvalidateSettingsCache()
				setUsageLinksRow(t, tc.initial)

				resp := postFullSettings(t, transport, tc.submitted)
				if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `"success":true`) {
					t.Fatalf("update failed: %d %s", resp.Code, resp.Body.String())
				}
				gotRow, exists := usageLinksRow(t)
				if exists != tc.wantExists || gotRow != tc.wantRow {
					t.Fatalf("stored row = %q (exists=%t), want %q (exists=%t)", gotRow, exists, tc.wantRow, tc.wantExists)
				}
				s := &service.SettingService{}
				if got := s.GetSubscriptionRenderSettings().ShowUsageOnAllLinks; got != tc.wantRender {
					t.Fatalf("render setting = %t, want %t", got, tc.wantRender)
				}
				all, err := s.GetAllSetting()
				if err != nil || all.SubShowUsageOnAllLinks == nil || *all.SubShowUsageOnAllLinks != tc.wantRender {
					t.Fatalf("GetAllSetting = %v, %v; want %t", all.SubShowUsageOnAllLinks, err, tc.wantRender)
				}
			})
		}
	}
}
