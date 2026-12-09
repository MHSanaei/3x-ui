package service

import (
	"strings"
	"testing"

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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &entity.AllSetting{}
			tc.mutate(s)
			err := validateSettingsURLs(s)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("validateSettingsURLs() err = %v, want substring %q", err, tc.wantError)
			}
		})
	}
}
