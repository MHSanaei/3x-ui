package service

import (
	"net/url"
	"testing"
)

// BuildSubURIBase is the single source of truth for the scheme://host[:port]
// prefix shown both on the panel's Client Information page and on the
// subscription page. The cases pin scheme selection (sub TLS cert/key),
// Sub Domain preference, standard-port omission, and IPv6 bracketing.
func TestBuildSubURIBase(t *testing.T) {
	setupConflictDB(t)
	s := &SettingService{}

	set := func(subDomain, port, cert, key string) {
		if err := s.saveSetting("subDomain", subDomain); err != nil {
			t.Fatalf("set subDomain: %v", err)
		}
		if err := s.saveSetting("subPort", port); err != nil {
			t.Fatalf("set subPort: %v", err)
		}
		if err := s.saveSetting("subCertFile", cert); err != nil {
			t.Fatalf("set subCertFile: %v", err)
		}
		if err := s.saveSetting("subKeyFile", key); err != nil {
			t.Fatalf("set subKeyFile: %v", err)
		}
	}

	cases := []struct {
		name            string
		subDomain, port string
		cert, key       string
		host            string
		want            string
	}{
		{"no domain, plain, non-standard port", "", "2096", "", "", "panel.example.com", "http://panel.example.com:2096"},
		{"host carries a port — stripped, sub port applied", "", "2096", "", "", "panel.example.com:9999", "http://panel.example.com:2096"},
		{"sub domain preferred over host", "sub.cdn.com", "2096", "", "", "panel.example.com", "http://sub.cdn.com:2096"},
		{"tls + 443 omits the port", "sub.cdn.com", "443", "/c.crt", "/k.key", "panel.example.com", "https://sub.cdn.com"},
		{"plain + 80 omits the port", "", "80", "", "", "x.com", "http://x.com"},
		{"tls on a non-standard port keeps it", "", "2096", "/c.crt", "/k.key", "x.com", "https://x.com:2096"},
		{"ipv6 host is bracketed", "", "2096", "", "", "::1", "http://[::1]:2096"},
		{"bracketed ipv6 fallback host", "", "2096", "", "", "[2001:db8::1]:9999", "http://[2001:db8::1]:2096"},
		{"ipv4 sub domain with port", "192.0.2.10", "2096", "", "", "panel.example.com", "http://192.0.2.10:2096"},
		{"ipv4 sub domain default port", "192.0.2.10", "80", "", "", "panel.example.com", "http://192.0.2.10"},
		{"bare ipv6 sub domain with port", "2001:db8::1", "2096", "", "", "panel.example.com", "http://[2001:db8::1]:2096"},
		{"bracketed ipv6 sub domain with port", "[2001:db8::1]", "2096", "", "", "panel.example.com", "http://[2001:db8::1]:2096"},
		{"bare ipv6 sub domain default port", "2001:db8::1", "80", "", "", "panel.example.com", "http://[2001:db8::1]"},
		{"bare ipv6 sub domain tls default port", "2001:db8::1", "443", "/c.crt", "/k.key", "panel.example.com", "https://[2001:db8::1]"},
		{"bare ipv6 sub domain tls nondefault port", "2001:db8::1", "2096", "/c.crt", "/k.key", "panel.example.com", "https://[2001:db8::1]:2096"},
		{"bare ipv6 sub domain plain 443 keeps port", "2001:db8::1", "443", "", "", "panel.example.com", "http://[2001:db8::1]:443"},
		{"bare ipv6 sub domain tls 80 keeps port", "2001:db8::1", "80", "/c.crt", "/k.key", "panel.example.com", "https://[2001:db8::1]:80"},
		{"ipv4-mapped ipv6 sub domain", "::ffff:192.0.2.1", "2096", "", "", "panel.example.com", "http://[::ffff:192.0.2.1]:2096"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			set(c.subDomain, c.port, c.cert, c.key)
			got := s.BuildSubURIBase(c.host)
			if got != c.want {
				t.Fatalf("BuildSubURIBase(%q) = %q, want %q", c.host, got, c.want)
			}
			gotURL, err := url.Parse(got)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", got, err)
			}
			wantURL, err := url.Parse(c.want)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", c.want, err)
			}
			if gotURL.Scheme != wantURL.Scheme || gotURL.Hostname() != wantURL.Hostname() || gotURL.Port() != wantURL.Port() || gotURL.Path != wantURL.Path {
				t.Fatalf("parsed %q = scheme=%q host=%q port=%q path=%q, want %q", got, gotURL.Scheme, gotURL.Hostname(), gotURL.Port(), gotURL.Path, c.want)
			}
		})
	}
}
