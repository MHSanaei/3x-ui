package service

import "testing"

func TestClientTrafficAlertRuleNeedsALimitAndAListeningNotifier(t *testing.T) {
	const event = "cpu.high, client.traffic.high"
	defaultRule := ClientTrafficAlertRule{LimitMB: 5000, Minutes: 30}
	for _, tc := range []struct {
		name     string
		settings map[string]string
		want     ClientTrafficAlertRule
		wantOn   bool
	}{
		{name: "no notifier selected the event", settings: map[string]string{"smtpEnable": "true", "tgBotEnable": "true"}},
		{name: "selected on a notifier that is off", settings: map[string]string{"smtpEnabledEvents": event, "tgEnabledEvents": event}},
		{name: "telegram listens", settings: map[string]string{"tgBotEnable": "true", "tgEnabledEvents": event}, want: defaultRule, wantOn: true},
		{name: "email listens", settings: map[string]string{"smtpEnable": "true", "smtpEnabledEvents": event}, want: defaultRule, wantOn: true},
		{name: "discord listens", settings: map[string]string{"discordBotEnable": "true", "discordEnabledEvents": event}, want: defaultRule, wantOn: true},
		{name: "wechat listens", settings: map[string]string{"wechatEnable": "true", "wechatEnabledEvents": event}, want: defaultRule, wantOn: true},
		{
			name:     "the operator's own limit",
			settings: map[string]string{"smtpEnable": "true", "smtpEnabledEvents": event, "clientTrafficAlertMB": "420", "clientTrafficAlertMinutes": "1"},
			want:     ClientTrafficAlertRule{LimitMB: 420, Minutes: 1},
			wantOn:   true,
		},
		{name: "limit set to zero", settings: map[string]string{"smtpEnable": "true", "smtpEnabledEvents": event, "clientTrafficAlertMB": "0"}},
		{name: "window set to zero", settings: map[string]string{"smtpEnable": "true", "smtpEnabledEvents": event, "clientTrafficAlertMinutes": "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupSettingTestDB(t)
			s := &SettingService{}
			for key, value := range tc.settings {
				if err := s.saveSetting(key, value); err != nil {
					t.Fatal(err)
				}
			}
			got, on := s.GetClientTrafficAlertRule()
			if got != tc.want || on != tc.wantOn {
				t.Fatalf("rule = %+v on=%t, want %+v on=%t", got, on, tc.want, tc.wantOn)
			}
		})
	}
}

func TestWechatSettingsAcceptClientAndNodeTrafficEvents(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	const events = "login.attempt,client.traffic.high,node.traffic.failed,node.traffic.recovered"
	settings.WechatEnabledEvents = events
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("saving the WeChat event selection failed: %v", err)
	}
	stored, err := s.GetWechatEnabledEvents()
	if err != nil || stored != events {
		t.Fatalf("stored WeChat events = %q, %v", stored, err)
	}
}
