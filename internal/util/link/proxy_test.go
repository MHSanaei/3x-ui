package link

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestParseProxyLinkSchemes(t *testing.T) {
	for _, tc := range []struct {
		scheme, protocol, targetStrategy string
		defaultPort                      int
	}{
		{"socks5", "socks", "ForceIP", 1080},
		{"socks5h", "socks", "AsIs", 1080},
		{"http", "http", "", 80},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			res, err := ParseProxyLink(tc.scheme + "://a%40b:p%3A%23%2F%2520+%E2%9C%93@[2001:db8::1]:8080#My%20proxy")
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			want := Outbound{
				"protocol": tc.protocol,
				"tag":      "My proxy",
				"settings": map[string]any{"servers": []any{map[string]any{
					"address": "2001:db8::1",
					"port":    8080,
					"users":   []any{map[string]any{"user": "a@b", "pass": "p:#/%20+✓"}},
				}}},
			}
			if tc.targetStrategy != "" {
				want["targetStrategy"] = tc.targetStrategy
			}
			if !reflect.DeepEqual(res.Outbound, want) {
				t.Fatalf("outbound = %#v, want %#v", res.Outbound, want)
			}

			anonymous, err := ParseProxyLink(" " + tc.scheme + "://localhost/ ")
			if err != nil {
				t.Fatalf("parse anonymous: %v", err)
			}
			servers := anonymous.Outbound["settings"].(map[string]any)["servers"]
			wantServers := []any{map[string]any{"address": "localhost", "port": tc.defaultPort, "users": []any{}}}
			if !reflect.DeepEqual(servers, wantServers) || anonymous.Outbound["tag"] != "" {
				t.Fatalf("anonymous = %#v", anonymous.Outbound)
			}
			if got, _ := anonymous.Outbound["targetStrategy"].(string); got != tc.targetStrategy {
				t.Fatalf("targetStrategy = %q, want %q", got, tc.targetStrategy)
			}
		})
	}
}

func TestParseProxyLinkKeepsExplicitDefaultPort(t *testing.T) {
	res, err := ParseProxyLink("HTTP://proxy.example.com:80")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := map[string]any{"servers": []any{map[string]any{"address": "proxy.example.com", "port": 80, "users": []any{}}}}
	if !reflect.DeepEqual(res.Outbound["settings"], want) {
		t.Fatalf("settings = %#v", res.Outbound["settings"])
	}
}

// Raw characters net/url refuses in userinfo are still read: the credentials are unescaped on their own.
func TestParseProxyLinkReadsRawCredentials(t *testing.T) {
	res, err := ParseProxyLink("socks5://a|b:p{✓}\"@host")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	servers := res.Outbound["settings"].(map[string]any)["servers"].([]any)
	want := []any{map[string]any{"user": "a|b", "pass": "p{✓}\""}}
	if got := servers[0].(map[string]any)["users"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("users = %#v, want %#v", got, want)
	}
}

func TestParseProxyLinkRefusesMalformedInput(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want error
	}{
		{"socks5://", errProxyLink},
		{"socks5://host/path", errProxyLink},
		{"socks5://host:NaN", errProxyLink},
		{"http://host/sub?id=1", errProxyLink},
		{"http://host/sub/..", errProxyLink},
		{"http:///host", errProxyLink},
		{"http://host?key=value", errProxyLink},
		{`http://host\path`, errProxyLink},
		{"socks5://:1080", errProxyHost},
		{"socks5://a%2Fb", errProxyLink},
		{"socks5://[fe80::1%25eth0]:1080", errProxyHost},
		{"socks5://under_score.example.com", errProxyHost},
		{"socks5://host:0", errProxyPort},
		{"socks5://host:65536", errProxyPort},
		{"socks5h://host:", errProxyPort},
		{"socks5h://host:0", errProxyPort},
		{"socks5://user@host", errProxyCredentials},
		{"socks5://:pass@host", errProxyCredentials},
		{"socks5://a:%xx@host", errProxyCredentials},
		{"socks5://a:%FF@host", errProxyCredentials},
		{"socks5h://a:@host", errProxyCredentials},
		{"http://user@host", errProxyCredentials},
		{"http://:@host", errProxyCredentials},
		{"http://a:%xx@host", errProxyCredentials},
	} {
		if res, err := ParseOutboundImport(tc.raw); !errors.Is(err, tc.want) {
			t.Errorf("%q: err = %v, want %v (outbound %#v)", tc.raw, err, tc.want, res)
		}
	}
	// Other schemes fall through to ParseLink, which refuses them too.
	for _, raw := range []string{"https://host:443", "socks4://host:1080", "socks4a://host:1080"} {
		if res, err := ParseOutboundImport(raw); err == nil {
			t.Errorf("%q parsed as %#v", raw, res.Outbound)
		}
	}
}

func TestParseProxyLinkErrorsDoNotQuoteCredentials(t *testing.T) {
	for _, raw := range []string{
		"socks5://alice:s3cret-pass@host:0",
		"socks5://alice:s3cret-pass@host/path",
		"http://alice:s3cret-pass@bad_host",
		"http://alice:s3cret-pass%zz@host",
	} {
		_, err := ParseProxyLink(raw)
		if err == nil {
			t.Fatalf("%q parsed", raw)
		}
		if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "alice") {
			t.Fatalf("error quotes the credentials: %v", err)
		}
	}
}

// Client external links and subscriptions go through ParseLink, which keeps refusing proxy URLs.
func TestParseLinkRefusesProxyURLs(t *testing.T) {
	for _, raw := range []string{"socks5://host:1080", "socks5h://host:1080", "http://host:8080"} {
		if res, err := ParseLink(raw); err == nil {
			t.Errorf("%q parsed as %#v", raw, res.Outbound)
		}
		if _, err := ParseOutboundImport(raw); err != nil {
			t.Errorf("%q not imported: %v", raw, err)
		}
	}
}
