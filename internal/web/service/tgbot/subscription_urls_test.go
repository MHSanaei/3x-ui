package tgbot

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func setSubscriptionURLSetting(t *testing.T, key, value string) {
	t.Helper()
	db := database.GetDB()
	if err := db.Where("key = ?", key).Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("clear %s: %v", key, err)
	}
	if err := db.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
	service.InvalidateSettingKey(key)
}

func TestBuildSubscriptionURLsFormatsIPv6Authorities(t *testing.T) {
	origHostname := hostname
	t.Cleanup(func() { hostname = origHostname })

	tests := []struct {
		name                 string
		subDomain, webDomain string
		fallbackHost         string
		port, cert, key      string
		subURI, subJSONURI   string
		wantSub, wantJSON    string
	}{
		{
			name: "DNS sub domain", subDomain: "sub.example.com", port: "2096",
			wantSub: "http://sub.example.com:2096/sub/sub-owned", wantJSON: "http://sub.example.com:2096/json/sub-owned",
		},
		{
			name: "IPv4 sub domain", subDomain: "192.0.2.10", port: "2096",
			wantSub: "http://192.0.2.10:2096/sub/sub-owned", wantJSON: "http://192.0.2.10:2096/json/sub-owned",
		},
		{
			name: "bare IPv6 sub domain", subDomain: "2001:db8::1", port: "2096",
			wantSub: "http://[2001:db8::1]:2096/sub/sub-owned", wantJSON: "http://[2001:db8::1]:2096/json/sub-owned",
		},
		{
			name: "bracketed IPv6 sub domain", subDomain: "[2001:db8::1]", port: "2096",
			wantSub: "http://[2001:db8::1]:2096/sub/sub-owned", wantJSON: "http://[2001:db8::1]:2096/json/sub-owned",
		},
		{
			name: "IPv6 plain default port", subDomain: "2001:db8::1", port: "80",
			wantSub: "http://[2001:db8::1]/sub/sub-owned", wantJSON: "http://[2001:db8::1]/json/sub-owned",
		},
		{
			name: "IPv6 TLS default port", subDomain: "2001:db8::1", port: "443", cert: "/c.crt", key: "/k.key",
			wantSub: "https://[2001:db8::1]/sub/sub-owned", wantJSON: "https://[2001:db8::1]/json/sub-owned",
		},
		{
			name: "IPv4 default port", subDomain: "192.0.2.10", port: "80",
			wantSub: "http://192.0.2.10/sub/sub-owned", wantJSON: "http://192.0.2.10/json/sub-owned",
		},
		{
			name: "custom reverse-proxy URI wins over IPv6 domain", subDomain: "2001:db8::1", port: "2096",
			subURI: "https://proxy.example/base", subJSONURI: "https://proxy.example/json",
			wantSub: "https://proxy.example/base/sub-owned", wantJSON: "https://proxy.example/json/sub-owned",
		},
		{
			name: "Telegram web domain fallback", webDomain: "2001:db8::1", port: "2096", fallbackHost: "ignored.example",
			wantSub: "http://[2001:db8::1]:2096/sub/sub-owned", wantJSON: "http://[2001:db8::1]:2096/json/sub-owned",
		},
		{
			name: "Telegram hostname fallback", port: "2096", fallbackHost: "2001:db8::2",
			wantSub: "http://[2001:db8::2]:2096/sub/sub-owned", wantJSON: "http://[2001:db8::2]:2096/json/sub-owned",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tb, _ := newLinksCallbackTgbot(t, ownerMail)
			if tc.fallbackHost == "" {
				hostname = "panel-host.example"
			} else {
				hostname = tc.fallbackHost
			}
			for key, value := range map[string]string{
				"subDomain": tc.subDomain, "webDomain": tc.webDomain, "subPort": tc.port,
				"subCertFile": tc.cert, "subKeyFile": tc.key, "subURI": tc.subURI, "subJsonURI": tc.subJSONURI,
				"subPath": "/sub/", "subJsonPath": "/json/", "subJsonEnable": "true",
			} {
				setSubscriptionURLSetting(t, key, value)
			}
			subURL, jsonURL, err := tb.buildSubscriptionURLs(ownerMail)
			if err != nil {
				t.Fatalf("buildSubscriptionURLs: %v", err)
			}
			if subURL != tc.wantSub || jsonURL != tc.wantJSON {
				t.Fatalf("URLs = %q, %q; want %q, %q", subURL, jsonURL, tc.wantSub, tc.wantJSON)
			}
		})
	}
}

func TestBuildSubscriptionURLsEscapesSubId(t *testing.T) {
	tb, _ := newLinksCallbackTgbot(t, ownerMail)
	db := database.GetDB()
	if err := db.Model(&model.Inbound{}).Where("remark = ?", "in").
		Update("settings", `{"clients":[{"email":"`+ownerMail+`","tgId":4242,"subId":"vip#1"}]}`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", ownerMail).Update("sub_id", "vip#1").Error; err != nil {
		t.Fatal(err)
	}
	setSubscriptionURLSetting(t, "subURI", "https://proxy.example/base")
	setSubscriptionURLSetting(t, "subDomain", "sub.example.com")
	setSubscriptionURLSetting(t, "subPort", "2096")
	setSubscriptionURLSetting(t, "subJsonPath", "/json/")
	setSubscriptionURLSetting(t, "subJsonEnable", "true")

	subURL, jsonURL, err := tb.buildSubscriptionURLs(ownerMail)
	if err != nil {
		t.Fatal(err)
	}
	if subURL != "https://proxy.example/base/vip%231" || jsonURL != "http://sub.example.com:2096/json/vip%231" {
		t.Fatalf("URLs = %q, %q", subURL, jsonURL)
	}
}
