package service

import "testing"

func TestSubPlaceholderSettingsDefaultsAndPersists(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.SubPlaceholderEnable {
		t.Fatal("expected default SubPlaceholderEnable false")
	}
	if settings.SubPlaceholderExpiredTemplate != DefaultSubPlaceholderExpiredTemplate {
		t.Fatalf("default expired template = %q", settings.SubPlaceholderExpiredTemplate)
	}
	if settings.SubPlaceholderDepletedTemplate != DefaultSubPlaceholderDepletedTemplate {
		t.Fatalf("default depleted template = %q", settings.SubPlaceholderDepletedTemplate)
	}
	if settings.SubPlaceholderDisabledTemplate != DefaultSubPlaceholderDisabledTemplate {
		t.Fatalf("default disabled template = %q", settings.SubPlaceholderDisabledTemplate)
	}

	settings.SubPlaceholderEnable = true
	settings.SubPlaceholderExpiredTemplate = "custom expired message"
	settings.SubPlaceholderDepletedTemplate = "custom depleted message"
	settings.SubPlaceholderDisabledTemplate = "custom disabled message"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}

	enabled, err := s.GetSubPlaceholderEnable()
	if err != nil || !enabled {
		t.Fatalf("GetSubPlaceholderEnable = %v, %v", enabled, err)
	}
	expired, err := s.GetSubPlaceholderExpiredTemplate()
	if err != nil || expired != "custom expired message" {
		t.Fatalf("GetSubPlaceholderExpiredTemplate = %q, %v", expired, err)
	}
	depleted, err := s.GetSubPlaceholderDepletedTemplate()
	if err != nil || depleted != "custom depleted message" {
		t.Fatalf("GetSubPlaceholderDepletedTemplate = %q, %v", depleted, err)
	}
	disabled, err := s.GetSubPlaceholderDisabledTemplate()
	if err != nil || disabled != "custom disabled message" {
		t.Fatalf("GetSubPlaceholderDisabledTemplate = %q, %v", disabled, err)
	}
}
