package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestPostgresAutoMaintenanceSettingRequiresAdminScope(t *testing.T) {
	engine, auth := newAPIAuthTestEngine(t)
	NewSettingController(engine.Group("/panel/api", auth.checkAPIAuth, auth.enforceTokenScope))
	settings := &service.SettingService{}
	base, err := settings.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	enabled, schedule := true, "04:30"
	base.PostgresAutoMaintenanceEnabled = &enabled
	base.PostgresAutoMaintenanceTime = &schedule
	payload, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
		t.Run(scope, func(t *testing.T) {
			plaintext := "scope-" + scope
			if err := database.GetDB().Create(&model.ApiToken{
				Name: scope, Token: crypto.HashTokenSHA256(plaintext), Enabled: true, Scope: scope,
			}).Error; err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/panel/api/setting/update", strings.NewReader(string(payload)))
			req.Header.Set("Authorization", "Bearer "+plaintext)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if scope != model.ApiScopeAdmin {
				want := `{"msg":"this API token is not permitted to access this endpoint","success":false}`
				if rec.Code != http.StatusForbidden || rec.Body.String() != want {
					t.Fatalf("response = %d %s, want forbidden %s", rec.Code, rec.Body.String(), want)
				}
				return
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("admin update = %d %s", rec.Code, rec.Body.String())
			}
			var result struct {
				Success bool `json:"success"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || !result.Success {
				t.Fatalf("admin update response = %s: %v", rec.Body.String(), err)
			}
			stored, err := settings.GetAllSetting()
			if err != nil {
				t.Fatal(err)
			}
			if stored.PostgresAutoMaintenanceEnabled == nil || !*stored.PostgresAutoMaintenanceEnabled ||
				stored.PostgresAutoMaintenanceTime == nil || *stored.PostgresAutoMaintenanceTime != "04:30" {
				t.Fatalf("stored maintenance settings = %+v", stored)
			}
		})
	}
}

func TestPostgresAutoMaintenanceOlderSettingsPayloadPreservesValues(t *testing.T) {
	engine, auth := newAPIAuthTestEngine(t)
	NewSettingController(engine.Group("/panel/api", auth.checkAPIAuth, auth.enforceTokenScope))
	if err := database.GetDB().Create(&model.ApiToken{
		Name: "admin", Token: crypto.HashTokenSHA256("admin"), Enabled: true, Scope: model.ApiScopeAdmin,
	}).Error; err != nil {
		t.Fatal(err)
	}
	settings := &service.SettingService{}
	if err := settings.UpdateAllSetting(func() *entity.AllSetting {
		s, err := settings.GetAllSetting()
		if err != nil {
			t.Fatal(err)
		}
		enabled, schedule := true, "22:15"
		s.PostgresAutoMaintenanceEnabled = &enabled
		s.PostgresAutoMaintenanceTime = &schedule
		return s
	}(), service.SecretClears{}); err != nil {
		t.Fatal(err)
	}
	body := fullSettingsPayload(t, settings)
	delete(body, pgmaintenance.EnabledSettingKey)
	delete(body, pgmaintenance.TimeSettingKey)
	body["pageSize"] = 77
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/setting/update", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer admin")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy update = %d %s", rec.Code, rec.Body.String())
	}
	var result struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || !result.Success {
		t.Fatalf("legacy update response = %s: %v", rec.Body.String(), err)
	}
	stored, err := settings.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if stored.PostgresAutoMaintenanceEnabled == nil || !*stored.PostgresAutoMaintenanceEnabled ||
		stored.PostgresAutoMaintenanceTime == nil || *stored.PostgresAutoMaintenanceTime != "22:15" || stored.PageSize != 77 {
		t.Fatalf("legacy update changed maintenance settings: %+v", stored)
	}
}
