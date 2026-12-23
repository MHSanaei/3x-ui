package service

import (
	"errors"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func subPageSettingRow(t *testing.T) (string, bool) {
	t.Helper()
	var row model.Setting
	err := database.GetDB().Where("key = ?", subPageEnableKey).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read subPageEnable row: %v", err)
	}
	return row.Value, true
}

func setSubPageSettingRow(t *testing.T, value string) {
	t.Helper()
	db := database.GetDB()
	if err := db.Where("key = ?", subPageEnableKey).Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("delete subPageEnable row: %v", err)
	}
	if err := db.Create(&model.Setting{Key: subPageEnableKey, Value: value}).Error; err != nil {
		t.Fatalf("create subPageEnable row: %v", err)
	}
	InvalidateSettingsCache()
}

func TestSubPageEnableDefaultsOnAndPersists(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	if got := s.GetFactoryDefaults()[subPageEnableKey]; got != "true" {
		t.Fatalf("factory default subPageEnable = %q, want true", got)
	}

	// Missing DB key reads enabled without creating a row.
	if value, ok := subPageSettingRow(t); ok {
		t.Fatalf("unexpected seeded subPageEnable row = %q", value)
	}
	if got, err := s.GetSubPageEnable(); err != nil || !got {
		t.Fatalf("missing setting = %t, %v; want true, nil", got, err)
	}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.SubPageEnable == nil || !*settings.SubPageEnable {
		t.Fatalf("GetAllSetting for missing setting = %v, want pointer to true", settings.SubPageEnable)
	}
	view, err := s.GetAllSettingView()
	if err != nil {
		t.Fatal(err)
	}
	if view.SubPageEnable == nil || !*view.SubPageEnable {
		t.Fatalf("GetAllSettingView for missing setting = %v, want pointer to true", view.SubPageEnable)
	}
	if _, ok := subPageSettingRow(t); ok {
		t.Fatal("reading a missing subPageEnable created a database row")
	}

	// Omitting the optional field on a missing row preserves absence.
	settings.SubPageEnable = nil
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if value, ok := subPageSettingRow(t); ok {
		t.Fatalf("omitted subPageEnable wrote row %q", value)
	}

	// Explicit false persists.
	settings, err = s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	settings.SubPageEnable = &disabled
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if value, ok := subPageSettingRow(t); !ok || value != "false" {
		t.Fatalf("stored subPageEnable = %q (exists=%t), want false", value, ok)
	}
	if got, err := s.GetSubPageEnable(); err != nil || got {
		t.Fatalf("persisted setting = %t, %v; want false, nil", got, err)
	}
	view, err = s.GetAllSettingView()
	if err != nil {
		t.Fatal(err)
	}
	if view.SubPageEnable == nil || *view.SubPageEnable {
		t.Fatalf("view subPageEnable = %v, want pointer to false", view.SubPageEnable)
	}

	// Omitting the field preserves an explicitly stored false (or concurrent write).
	settings, err = s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubPageEnable = nil
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if value, ok := subPageSettingRow(t); !ok || value != "false" {
		t.Fatalf("omitted update overwrote stored value = %q (exists=%t), want false", value, ok)
	}
	setSubPageSettingRow(t, "true")
	settings, err = s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubPageEnable = nil
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if value, ok := subPageSettingRow(t); !ok || value != "true" {
		t.Fatalf("omitted update overwrote concurrent selection = %q (exists=%t), want true", value, ok)
	}

	// Explicit true re-enables a disabled page.
	setSubPageSettingRow(t, "false")
	settings, err = s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	settings.SubPageEnable = &enabled
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if value, ok := subPageSettingRow(t); !ok || value != "true" {
		t.Fatalf("stored subPageEnable = %q (exists=%t), want true", value, ok)
	}
	if got, err := s.GetSubPageEnable(); err != nil || !got {
		t.Fatalf("re-enabled setting = %t, %v; want true, nil", got, err)
	}

	// An empty stored value reads as enabled without rewriting the row.
	setSubPageSettingRow(t, "")
	if got, err := s.GetSubPageEnable(); err != nil || !got {
		t.Fatalf("empty stored setting = %t, %v; want true, nil", got, err)
	}
	settings, err = s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.SubPageEnable == nil || !*settings.SubPageEnable {
		t.Fatalf("GetAllSetting for empty stored value = %v, want pointer to true", settings.SubPageEnable)
	}
	view, err = s.GetAllSettingView()
	if err != nil {
		t.Fatal(err)
	}
	if view.SubPageEnable == nil || !*view.SubPageEnable {
		t.Fatalf("view for empty stored value = %v, want pointer to true", view.SubPageEnable)
	}
	if value, ok := subPageSettingRow(t); !ok || value != "" {
		t.Fatalf("reading empty stored value rewrote row = %q (exists=%t)", value, ok)
	}
}
