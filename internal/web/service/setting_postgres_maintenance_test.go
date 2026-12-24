package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
)

func TestPostgresAutoMaintenanceSettingsDefaultsValidationAndPersistence(t *testing.T) {
	setupSettingTestDB(t)
	t.Setenv(pgmaintenance.StateDirEnv, t.TempDir())
	s := &SettingService{}

	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.PostgresAutoMaintenanceEnabled == nil || *settings.PostgresAutoMaintenanceEnabled ||
		settings.PostgresAutoMaintenanceTime == nil || *settings.PostgresAutoMaintenanceTime != pgmaintenance.DefaultTime {
		t.Fatalf("missing maintenance settings = enabled %v time %v, want false/03:00",
			settings.PostgresAutoMaintenanceEnabled, settings.PostgresAutoMaintenanceTime)
	}
	view, err := s.GetAllSettingView()
	if err != nil {
		t.Fatal(err)
	}
	if view.PostgresAutoMaintenanceStatus != pgmaintenance.StatusDisabled {
		t.Fatalf("default status = %q, want disabled", view.PostgresAutoMaintenanceStatus)
	}

	enabled, schedule := true, "23:59"
	settings.PostgresAutoMaintenanceEnabled = &enabled
	settings.PostgresAutoMaintenanceTime = &schedule
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("save valid maintenance settings: %v", err)
	}
	reloaded, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.PostgresAutoMaintenanceEnabled == nil || !*reloaded.PostgresAutoMaintenanceEnabled ||
		reloaded.PostgresAutoMaintenanceTime == nil || *reloaded.PostgresAutoMaintenanceTime != "23:59" {
		t.Fatalf("persisted maintenance settings = %+v", reloaded)
	}
	if enabledRaw, _ := s.getString(pgmaintenance.EnabledSettingKey); enabledRaw != "true" {
		t.Fatalf("stored enabled = %q, want true", enabledRaw)
	}

	for _, invalid := range []string{"24:00", "-1:00", "3:00", "03:60", "03:00;id", " 03:00", "03:00 ", "abc"} {
		t.Run("reject "+invalid, func(t *testing.T) {
			bad := invalid
			request := *reloaded
			request.PostgresAutoMaintenanceTime = &bad
			if err := s.UpdateAllSetting(&request, SecretClears{}); err == nil {
				t.Fatalf("accepted maintenance time %q", bad)
			}
			stored, err := s.GetAllSetting()
			if err != nil {
				t.Fatal(err)
			}
			if stored.PostgresAutoMaintenanceTime == nil || *stored.PostgresAutoMaintenanceTime != "23:59" {
				t.Fatalf("invalid save changed time to %v", stored.PostgresAutoMaintenanceTime)
			}
		})
	}

	// Older clients omit both fields; unrelated saves must preserve them.
	legacy := *reloaded
	legacy.PostgresAutoMaintenanceEnabled = nil
	legacy.PostgresAutoMaintenanceTime = nil
	legacy.PageSize = 50
	if err := s.UpdateAllSetting(&legacy, SecretClears{}); err != nil {
		t.Fatalf("legacy save: %v", err)
	}
	stored, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if stored.PostgresAutoMaintenanceEnabled == nil || !*stored.PostgresAutoMaintenanceEnabled ||
		stored.PostgresAutoMaintenanceTime == nil || *stored.PostgresAutoMaintenanceTime != "23:59" {
		t.Fatalf("legacy save changed maintenance settings: enabled=%v time=%v",
			stored.PostgresAutoMaintenanceEnabled, stored.PostgresAutoMaintenanceTime)
	}
	if stored.PageSize != 50 {
		t.Fatalf("legacy unrelated setting pageSize = %d, want 50", stored.PageSize)
	}

	if err := s.ResetSettings(); err != nil {
		t.Fatalf("ResetSettings: %v", err)
	}
	reset, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if reset.PostgresAutoMaintenanceEnabled == nil || *reset.PostgresAutoMaintenanceEnabled ||
		reset.PostgresAutoMaintenanceTime == nil || *reset.PostgresAutoMaintenanceTime != pgmaintenance.DefaultTime {
		t.Fatalf("reset maintenance settings = enabled %v time %v, want false/03:00",
			reset.PostgresAutoMaintenanceEnabled, reset.PostgresAutoMaintenanceTime)
	}
	var count int64
	if err := database.GetDB().Model(&model.Setting{}).Where("key = ?", pgmaintenance.EnabledSettingKey).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("reset left enabled setting rows: count=%d err=%v", count, err)
	}
}

func TestPostgresAutoMaintenanceFactoryDefaultsExposeSafeFields(t *testing.T) {
	setupSettingTestDB(t)
	defaults := (&SettingService{}).GetFactoryDefaults()
	if defaults[pgmaintenance.EnabledSettingKey] != "false" || defaults[pgmaintenance.TimeSettingKey] != pgmaintenance.DefaultTime {
		t.Fatalf("factory defaults = enabled %q time %q", defaults[pgmaintenance.EnabledSettingKey], defaults[pgmaintenance.TimeSettingKey])
	}
	settings, err := (&SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.PostgresAutoMaintenanceEnabled == nil || settings.PostgresAutoMaintenanceTime == nil {
		t.Fatal("default settings did not resolve maintenance pointers")
	}
}
