package service

import (
	"errors"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func usageRow(t *testing.T) (string, bool) {
	t.Helper()
	var row model.Setting
	err := database.GetDB().Where("key = ?", subShowUsageOnAllLinksKey).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return row.Value, true
}

func usageSetting(t *testing.T, s *SettingService) bool {
	t.Helper()
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.SubShowUsageOnAllLinks == nil {
		t.Fatal("GetAllSetting returned a nil subShowUsageOnAllLinks")
	}
	return *settings.SubShowUsageOnAllLinks
}

// effective reads the setting every way a consumer can and fails if they disagree.
func effectiveUsage(t *testing.T, s *SettingService) bool {
	t.Helper()
	fromGetter, err := s.GetSubShowUsageOnAllLinks()
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.GetAllSettingView()
	if err != nil || view.SubShowUsageOnAllLinks == nil {
		t.Fatalf("GetAllSettingView: %v, %v", view, err)
	}
	fromAll := usageSetting(t, s)
	fromRender := s.GetSubscriptionRenderSettings().ShowUsageOnAllLinks
	if fromGetter != fromAll || fromAll != *view.SubShowUsageOnAllLinks || fromAll != fromRender {
		t.Fatalf("readers disagree: getter=%t all=%t view=%t render=%t", fromGetter, fromAll, *view.SubShowUsageOnAllLinks, fromRender)
	}
	return fromAll
}

func saveUsage(t *testing.T, s *SettingService, value *bool) {
	t.Helper()
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubShowUsageOnAllLinks = value
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
}

func TestSubShowUsageOnAllLinksDefaultsAndPersists(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	if effectiveUsage(t, s) {
		t.Fatal("a missing setting must read false")
	}
	if got := s.GetFactoryDefaults()[subShowUsageOnAllLinksKey]; got != "false" {
		t.Fatalf("factory default = %q, want false", got)
	}

	saveUsage(t, s, new(true))
	if !effectiveUsage(t, s) {
		t.Fatal("an explicit true was not persisted")
	}
	if v, ok := usageRow(t); !ok || v != "true" {
		t.Fatalf("stored value = %q, %t; want the string true", v, ok)
	}

	saveUsage(t, s, new(false))
	if effectiveUsage(t, s) {
		t.Fatal("an explicit false was not persisted")
	}
	if v, ok := usageRow(t); !ok || v != "false" {
		t.Fatalf("stored value = %q, %t; want the string false", v, ok)
	}
}

// An older settings payload omits the field, which binds as nil. It must neither
// turn an enabled setting off nor create a row for a setting that was never saved.
func TestSubShowUsageOnAllLinksOmittedValueIsNotWritten(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	saveUsage(t, s, nil)
	if _, ok := usageRow(t); ok {
		t.Fatal("omitting the field wrote a row")
	}
	if effectiveUsage(t, s) {
		t.Fatal("omitting the field on a fresh database must read false")
	}

	saveUsage(t, s, new(true))
	saveUsage(t, s, nil)
	if !effectiveUsage(t, s) {
		t.Fatal("omitting the field turned an enabled setting off")
	}
	if v, _ := usageRow(t); v != "true" {
		t.Fatalf("stored value after an omitted save = %q, want true", v)
	}

	saveUsage(t, s, new(false))
	saveUsage(t, s, nil)
	if effectiveUsage(t, s) {
		t.Fatal("omitting the field turned a disabled setting on")
	}
}

func TestSubShowUsageOnAllLinksEmptyRowReadsFalse(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}
	if err := database.GetDB().Create(&model.Setting{Key: subShowUsageOnAllLinksKey, Value: ""}).Error; err != nil {
		t.Fatal(err)
	}
	InvalidateSettingsCache()
	if effectiveUsage(t, s) {
		t.Fatal("an empty stored value must read false, not nil or true")
	}
}
