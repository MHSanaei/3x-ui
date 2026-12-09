package service

import "testing"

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

// New-Domain must stay a bare host/host:port (never coerced into https://...)
// while New-Url and Fallback-Url preserve {{TOKEN}} placeholders through save.
func TestHappMigrationSettingsRoundTrip(t *testing.T) {
	initHappTestDB(t)
	s := &SettingService{}

	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubHappNewDomain = " New.Example.COM:2096 "
	settings.SubHappNewUrl = "new.example.com/sub/{{SUB_ID}}"
	settings.SubHappFallbackUrl = "https://backup.example.com/sub/{{SUB_ID}}?user={{EMAIL}}"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting: %v", err)
	}

	gotDomain, err := s.GetSubHappNewDomain()
	if err != nil || gotDomain != "new.example.com:2096" {
		t.Fatalf("GetSubHappNewDomain = %q, %v; want %q", gotDomain, err, "new.example.com:2096")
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
