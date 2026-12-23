package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin/binding"

	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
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
	settings.SubLeakAlertEnable = new(true)
	settings.SubLeakAlertMaxIPs = 9
	settings.SubLeakAlertWindowHours = 48
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("save leak settings: %v", err)
	}
	reloaded, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.SubLeakAlertEnable == nil || !*reloaded.SubLeakAlertEnable || reloaded.SubLeakAlertMaxIPs != 9 || reloaded.SubLeakAlertWindowHours != 48 {
		t.Fatalf("reloaded leak settings = %v/%d/%d", reloaded.SubLeakAlertEnable, reloaded.SubLeakAlertMaxIPs, reloaded.SubLeakAlertWindowHours)
	}

	encoded, err := json.Marshal(reloaded)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "subLeakAlertEnable")
	delete(fields, "subLeakAlertMaxIPs")
	delete(fields, "subLeakAlertWindowHours")
	fields["pageSize"] = json.RawMessage("51")
	save := func() {
		t.Helper()
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		var decoded entity.AllSetting
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateAllSetting(&decoded, SecretClears{}); err != nil {
			t.Fatal(err)
		}
	}
	assertSettings := func(want bool) {
		t.Helper()
		after, err := s.GetAllSetting()
		if err != nil {
			t.Fatal(err)
		}
		if after.SubLeakAlertEnable == nil || *after.SubLeakAlertEnable != want ||
			after.SubLeakAlertMaxIPs != 9 || after.SubLeakAlertWindowHours != 48 || after.PageSize != 51 {
			t.Fatalf("save did not preserve leak settings and update page size, want enable=%t/max=9/hours=48/page=51", want)
		}
	}
	save()
	assertSettings(true)
	form := make(url.Values, len(fields))
	for key, raw := range fields {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			value = string(raw)
		}
		form.Set(key, value)
	}
	form.Set("pageSize", "52")
	request := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var legacyForm entity.AllSetting
	if err := binding.Form.Bind(request, &legacyForm); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAllSetting(&legacyForm, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	updated, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if updated.PageSize != 52 || updated.SubLeakAlertEnable == nil || !*updated.SubLeakAlertEnable ||
		updated.SubLeakAlertMaxIPs != 9 || updated.SubLeakAlertWindowHours != 48 {
		t.Fatal("legacy form did not retain leak settings and save page size")
	}
	fields["subLeakAlertEnable"] = json.RawMessage("false")
	save()
	assertSettings(false)
	fields["subLeakAlertEnable"] = json.RawMessage("true")
	save()
	assertSettings(true)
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
	if after.SubLeakAlertEnable != nil && *after.SubLeakAlertEnable {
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
