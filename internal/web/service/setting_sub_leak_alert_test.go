package service

import (
	"strings"
	"testing"
)

func TestSubLeakAlertSettingsDefaultsRoundtripAndOlderPayload(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	if on, err := s.GetSubLeakAlertEnable(); err != nil || on {
		t.Fatalf("default enable = %v, %v; want false", on, err)
	}
	if maxIPs, err := s.GetSubLeakAlertMaxIPs(); err != nil || maxIPs != 5 {
		t.Fatalf("default maxIPs = %d, %v; want 5", maxIPs, err)
	}
	if hours, err := s.GetSubLeakAlertWindowHours(); err != nil || hours != 24 {
		t.Fatalf("default windowHours = %d, %v; want 24", hours, err)
	}

	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubLeakAlertEnable = true
	settings.SubLeakAlertMaxIPs = 9
	settings.SubLeakAlertWindowHours = 48
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("save leak settings: %v", err)
	}
	reloaded, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.SubLeakAlertEnable || reloaded.SubLeakAlertMaxIPs != 9 || reloaded.SubLeakAlertWindowHours != 48 {
		t.Fatalf("reloaded leak settings = %v/%d/%d", reloaded.SubLeakAlertEnable, reloaded.SubLeakAlertMaxIPs, reloaded.SubLeakAlertWindowHours)
	}

	// Older settings payloads omit the new numeric fields; preserve stored values.
	reloaded.SubLeakAlertMaxIPs = 0
	reloaded.SubLeakAlertWindowHours = 0
	reloaded.PageSize = 51
	if err := s.UpdateAllSetting(reloaded, SecretClears{}); err != nil {
		t.Fatalf("older payload save: %v", err)
	}
	after, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if after.SubLeakAlertMaxIPs != 9 || after.SubLeakAlertWindowHours != 48 || after.PageSize != 51 {
		t.Fatalf("older payload changed stored settings: max=%d hours=%d page=%d", after.SubLeakAlertMaxIPs, after.SubLeakAlertWindowHours, after.PageSize)
	}
}

func TestSubLeakDetectedChannelSelectionDoesNotAutoEnableAlert(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.TgEnabledEvents = "login.attempt,sub.leak.detected"
	settings.SmtpEnabledEvents = "login.attempt,sub.leak.detected"
	settings.DiscordEnabledEvents = "login.attempt,sub.leak.detected"
	settings.WechatEnabledEvents = "login.attempt,sub.leak.detected"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("save channel event selections: %v", err)
	}
	after, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if after.TgEnabledEvents != "login.attempt,sub.leak.detected" ||
		after.SmtpEnabledEvents != "login.attempt,sub.leak.detected" ||
		after.DiscordEnabledEvents != "login.attempt,sub.leak.detected" ||
		after.WechatEnabledEvents != "login.attempt,sub.leak.detected" {
		t.Fatalf("channel selections did not roundtrip: %+v", after)
	}
	if after.SubLeakAlertEnable {
		t.Fatal("selecting the event channel auto-enabled leak detection")
	}

	// Older payloads without the new token remain valid and are not rewritten.
	after.WechatEnabledEvents = "login.attempt,cpu.high"
	if err := s.UpdateAllSetting(after, SecretClears{}); err != nil {
		t.Fatalf("older WeChat event selection rejected: %v", err)
	}
	after.WechatEnabledEvents = "login.attempt,unknown.event"
	if err := s.UpdateAllSetting(after, SecretClears{}); err == nil || !strings.Contains(err.Error(), "WeChat") {
		t.Fatalf("unknown WeChat event token was not rejected: %v", err)
	}
}
