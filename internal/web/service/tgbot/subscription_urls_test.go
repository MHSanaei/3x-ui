package tgbot

import (
	"net/url"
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
			for _, pair := range [][2]string{{subURL, tc.wantSub}, {jsonURL, tc.wantJSON}} {
				got, err := url.Parse(pair[0])
				if err != nil {
					t.Fatalf("url.Parse(%q): %v", pair[0], err)
				}
				want, err := url.Parse(pair[1])
				if err != nil {
					t.Fatalf("url.Parse(%q): %v", pair[1], err)
				}
				if got.Scheme != want.Scheme || got.Hostname() != want.Hostname() || got.Port() != want.Port() || got.Path != want.Path {
					t.Fatalf("parsed %q = scheme=%q host=%q port=%q path=%q, want %q",
						pair[0], got.Scheme, got.Hostname(), got.Port(), got.Path, pair[1])
				}
			}
		})
	}
}
