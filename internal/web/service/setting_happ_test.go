package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
)

func TestHappLinkEnableReadsExplicitValues(t *testing.T) {
	initHappTestDB(t)
	s := &SettingService{}

	for _, want := range []bool{false, true} {
		settings, err := s.GetAllSetting()
		if err != nil {
			t.Fatal(err)
		}
		settings.HappLinkEnable = want
		if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
			t.Fatal(err)
		}
		gotDirect, err := s.GetHappLinkEnable()
		if err != nil || gotDirect != want {
			t.Fatalf("GetHappLinkEnable = %t, %v; want %t, nil", gotDirect, err, want)
		}
		if got := happLinkEnableFromDefaults(t, s); got != want {
			t.Fatalf("stored happLinkEnable = %t, want %t", got, want)
		}
	}
}

func happLinkEnableFromDefaults(t *testing.T, s *SettingService) bool {
	t.Helper()
	defaults, err := s.GetDefaultSettings("panel.example")
	if err != nil {
		t.Fatal(err)
	}
	values, ok := defaults.(map[string]any)
	if !ok {
		t.Fatalf("GetDefaultSettings type = %T, want map[string]any", defaults)
	}
	enabled, ok := values["happLinkEnable"].(bool)
	if !ok {
		t.Fatalf("happLinkEnable = %#v, want bool", values["happLinkEnable"])
	}
	return enabled
}

// New-Domain must stay a bare domain (never coerced into https://...) while
// New-Url and Fallback-Url preserve valid {{TOKEN}} placeholders through save.
func TestHappMigrationSettingsRoundTrip(t *testing.T) {
	initHappTestDB(t)
	s := &SettingService{}

	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubHappNewDomain = " New.Example.COM. "
	settings.SubHappNewUrl = "new.example.com/sub/{{SUB_ID}}"
	settings.SubHappFallbackUrl = "https://backup.example.com/sub/{{SUB_ID}}?user={{EMAIL}}"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting: %v", err)
	}

	gotDomain, err := s.GetSubHappNewDomain()
	if err != nil || gotDomain != "new.example.com" {
		t.Fatalf("GetSubHappNewDomain = %q, %v; want %q", gotDomain, err, "new.example.com")
	}
	gotNewUrl, err := s.GetSubHappNewUrl()
	if err != nil || gotNewUrl != "https://new.example.com/sub/{{SUB_ID}}" {
		t.Fatalf("GetSubHappNewUrl = %q, %v; want %q", gotNewUrl, err, "https://new.example.com/sub/{{SUB_ID}}")
	}
	gotFallbackUrl, err := s.GetSubHappFallbackUrl()
	if err != nil || gotFallbackUrl != "https://backup.example.com/sub/{{SUB_ID}}?user={{EMAIL}}" {
		t.Fatalf("GetSubHappFallbackUrl = %q, %v; want %q", gotFallbackUrl, err, "https://backup.example.com/sub/{{SUB_ID}}?user={{EMAIL}}")
	}
}

func TestValidateHappMigrationURLSettingsRejectsInvalidTemplates(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(*entity.AllSetting)
		wantError string
	}{
		{
			name:      "unknown token in New-Url",
			mutate:    func(s *entity.AllSetting) { s.SubHappNewUrl = "https://new.example.com/sub/{{INBOUND}}" },
			wantError: "Happ New-Url",
		},
		{
			name:      "single-brace token in New-Url",
			mutate:    func(s *entity.AllSetting) { s.SubHappNewUrl = "https://new.example.com/sub/{subId}" },
			wantError: "Happ New-Url",
		},
		{
			name:      "invalid scheme in Fallback-Url",
			mutate:    func(s *entity.AllSetting) { s.SubHappFallbackUrl = "ftp://backup.example.com/sub/{{SUB_ID}}" },
			wantError: "Happ Fallback-Url",
		},
		{
			name:      "control char in Fallback-Url",
			mutate:    func(s *entity.AllSetting) { s.SubHappFallbackUrl = "https://backup.example.com/sub\r\nX-Evil: 1" },
			wantError: "Happ Fallback-Url",
		},
		{
			name:      "bracketed non-IPv6 host in New-Url",
			mutate:    func(s *entity.AllSetting) { s.SubHappNewUrl = "https://[new.example.com]/sub/{{SUB_ID}}" },
			wantError: "Happ New-Url",
		},
		{
			name:      "malformed percent-encoding in Fallback-Url",
			mutate:    func(s *entity.AllSetting) { s.SubHappFallbackUrl = "https://backup.example.com/sub/{{SUB_ID}}?a=%ZZ" },
			wantError: "Happ Fallback-Url",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &entity.AllSetting{}
			tc.mutate(s)
			err := validateHappMigrationURLs(s, "", "")
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("validateHappMigrationURLs() err = %v, want substring %q", err, tc.wantError)
			}
		})
	}
}

// Upgraded panels may already hold legacy Happ URL values that stricter rules now reject;
// saving unrelated settings must still succeed while editing the URL enforces validation.
func TestHappMigrationSettingsPreservesUnchangedLegacyURLs(t *testing.T) {
	initHappTestDB(t)
	db := database.GetDB()
	s := &SettingService{}

	legacyNew := "https://legacy.example.com/sub/{subId}"
	legacyFallback := "https://legacy.example.com/sub/my sub"
	for _, row := range []model.Setting{
		{Key: "subHappNewUrl", Value: legacyNew},
		{Key: "subHappFallbackUrl", Value: legacyFallback},
	} {
		if err := db.Where("key = ?", row.Key).Delete(&model.Setting{}).Error; err != nil {
			t.Fatalf("clear %s: %v", row.Key, err)
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed %s: %v", row.Key, err)
		}
	}
	InvalidateSettingsCache()

	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	beforeWarnCount := len(logger.GetLogs(10000, "WARNING"))
	settings.SubUpdates = 24
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("unrelated save blocked by unchanged legacy Happ URLs: %v", err)
	}
	afterWarns := logger.GetLogs(10000, "WARNING")
	for _, line := range afterWarns[:max(0, len(afterWarns)-beforeWarnCount)] {
		for _, secret := range []string{"legacy.example.com", "{subId}", "my sub"} {
			if strings.Contains(line, secret) {
				t.Fatalf("settings warning leaked legacy URL data %q: %s", secret, line)
			}
		}
	}

	settings.SubHappNewUrl = "https://[bad.example.com]/sub/{{SUB_ID}}"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err == nil || !strings.Contains(err.Error(), "Happ New-Url") {
		t.Fatalf("modified invalid SubHappNewUrl err = %v, want Happ New-Url error", err)
	}

	settings.SubHappNewUrl = "https://next.example.com/sub/{{SUB_ID}}"
	settings.SubHappFallbackUrl = ""
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("saving fixed Happ URLs failed: %v", err)
	}
}

// Unchanged valid legacy schemeless URLs regain baseline https:// normalization on
// unrelated saves, while Unicode IDN hosts stay readable without destructive rewrites.
func TestHappMigrationSettingsNormalizesUnchangedValidLegacyURLs(t *testing.T) {
	initHappTestDB(t)
	db := database.GetDB()
	s := &SettingService{}

	for _, row := range []model.Setting{
		{Key: "subHappNewUrl", Value: "legacy.example.com/sub/fixed"},
		{Key: "subHappFallbackUrl", Value: "https://пример.рф/sub/fixed"},
	} {
		if err := db.Where("key = ?", row.Key).Delete(&model.Setting{}).Error; err != nil {
			t.Fatalf("clear %s: %v", row.Key, err)
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed %s: %v", row.Key, err)
		}
	}
	InvalidateSettingsCache()

	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubUpdates = 18
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting: %v", err)
	}

	gotNew, err := s.GetSubHappNewUrl()
	if err != nil || gotNew != "https://legacy.example.com/sub/fixed" {
		t.Fatalf("GetSubHappNewUrl = %q, %v; want https://legacy.example.com/sub/fixed", gotNew, err)
	}
	gotFallback, err := s.GetSubHappFallbackUrl()
	if err != nil || gotFallback != "https://пример.рф/sub/fixed" {
		t.Fatalf("GetSubHappFallbackUrl = %q, %v; want https://пример.рф/sub/fixed", gotFallback, err)
	}
}
