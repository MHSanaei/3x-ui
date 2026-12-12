package common

import (
	"strings"
	"testing"
)

func TestEnsureURLScheme(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"whitespace only", "   ", ""},
		{"bare telegram handle", "t.me/xui_support", "https://t.me/xui_support"},
		{"bare domain with path", "example.com/help", "https://example.com/help"},
		{"already https", "https://t.me/xui_support", "https://t.me/xui_support"},
		{"already http", "http://example.com", "http://example.com"},
		{"telegram deep link", "tg://resolve?domain=xui_support", "tg://resolve?domain=xui_support"},
		{"mailto", "mailto:support@example.com", "mailto:support@example.com"},
		{"tel", "tel:+1234567890", "tel:+1234567890"},
		{"trims whitespace", "  t.me/xui_support  ", "https://t.me/xui_support"},
		{"capitalized mailto", "Mailto:support@example.com", "Mailto:support@example.com"},
		{"uppercase tel", "TEL:+1234567890", "TEL:+1234567890"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EnsureURLScheme(tt.in); got != tt.want {
				t.Errorf("EnsureURLScheme(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestParseRemoteRoutingURLKeepsInlineCompatibility(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantSource string
		wantRemote bool
		wantErr    bool
	}{
		{name: "deeplink stays inline", input: "happ://routing/onadd/abc"},
		{name: "plain HTTP stays inline", input: "http://example.com/rules"},
		{name: "multiline stays inline", input: "https://example.com/rules\nMATCH,PROXY"},
		{name: "HTTPS source", input: "  https://example.com/rules#ignored  ", wantSource: "https://example.com/rules", wantRemote: true},
		{name: "uppercase scheme", input: "HTTPS://example.com/rules", wantSource: "https://example.com/rules", wantRemote: true},
		{name: "credentials rejected", input: "https://user:pass@example.com/rules", wantRemote: true, wantErr: true},
		{name: "missing host rejected", input: "https:///rules", wantRemote: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, remote, err := ParseRemoteRoutingURL(tt.input)
			if got != tt.wantSource || remote != tt.wantRemote || (err != nil) != tt.wantErr {
				t.Fatalf("got=%q remote=%v err=%v", got, remote, err)
			}
		})
	}
}

func TestNormalizeHappNewDomain(t *testing.T) {
	longLabel := strings.Repeat("a", 64) + ".example.com"
	tooLongDomain := strings.Repeat("a.", 127) + "com"

	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"empty", "", "", false},
		{"spaces only", "   ", "", false},
		{"lowercase and trim root dot", " New.Example.COM. ", "new.example.com", false},
		{"subdomain with hyphens", "sub-1.my-domain.co.uk", "sub-1.my-domain.co.uk", false},
		{"punycode domain", "xn--bcher-kva.xn--p1ai", "xn--bcher-kva.xn--p1ai", false},
		{"IPv4 address", "203.0.113.10", "203.0.113.10", false},
		{"scheme rejected", "https://new.example.com", "", true},
		{"port rejected", "new.example.com:2096", "", true},
		{"IPv4 with port rejected", "203.0.113.10:2096", "", true},
		{"IPv4 with trailing dot rejected", "203.0.113.10.", "", true},
		{"bare IPv6 rejected", "2001:db8::1", "", true},
		{"bracketed IPv6 rejected", "[2001:db8::1]", "", true},
		{"path rejected", "new.example.com/sub", "", true},
		{"query rejected", "new.example.com?a=1", "", true},
		{"fragment rejected", "new.example.com#frag", "", true},
		{"userinfo rejected", "user@new.example.com", "", true},
		{"empty interior label rejected", "new..example.com", "", true},
		{"double trailing dot rejected", "new.example.com..", "", true},
		{"leading dot rejected", ".example.com", "", true},
		{"leading hyphen rejected", "-bad.example.com", "", true},
		{"trailing hyphen rejected", "bad-.example.com", "", true},
		{"underscore rejected", "bad_host.example.com", "", true},
		{"single label rejected", "localhost", "", true},
		{"numeric TLD rejected", "new.example.123", "", true},
		{"invalid IPv4 rejected", "999.999.999.999", "", true},
		{"one-char TLD rejected", "example.a", "", true},
		{"root dot only rejected", ".", "", true},
		{"label over 63 chars rejected", longLabel, "", true},
		{"domain over 253 chars rejected", tooLongDomain, "", true},
		{"inner space rejected", "new example.com", "", true},
		{"CRLF rejected", "new.example.com\r\nX-Evil: 1", "", true},
		{"tab rejected", "new.example.com\t", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeHappNewDomain(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeHappNewDomain(%q) = %q, nil; want error", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeHappNewDomain(%q): unexpected error %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeHappNewDomain(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestValidateHappMigrationURL(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"empty", "", "", false},
		{"spaces only", "   ", "", false},
		{"valid https with path and query", " https://new.example.com:2096/sub/abc?a=1#frag ", "https://new.example.com:2096/sub/abc?a=1#frag", false},
		{"valid percent-encoding in path query fragment", "https://new.example.com/sub/a%20b?x=%2B&y=%40#frag%23", "https://new.example.com/sub/a%20b?x=%2B&y=%40#frag%23", false},
		{"valid http IPv6", "http://[2001:db8::1]:8080/sub/abc", "http://[2001:db8::1]:8080/sub/abc", false},
		{"valid https bracketed IPv6 with port", "https://[2001:db8::1]:443/sub", "https://[2001:db8::1]:443/sub", false},
		{"valid https bracketed IPv6 without port", "https://[2001:db8::1]/sub/abc", "https://[2001:db8::1]/sub/abc", false},
		{"valid localhost", "http://localhost:2096/sub/abc", "http://localhost:2096/sub/abc", false},
		{"unbracketed IPv6 with port rejected", "https://2001:db8::1:443/sub", "", true},
		{"unbracketed loopback IPv6 with port rejected", "https://::1:443/sub", "", true},
		{"unbracketed IPv6 without port rejected", "https://2001:db8::1/sub", "", true},
		{"bracketed domain rejected", "https://[example.com]/sub/abc", "", true},
		{"bracketed IPv4 rejected", "https://[1.2.3.4]/sub/abc", "", true},
		{"bracketed IPv4 with port rejected", "https://[1.2.3.4]:2096/sub/abc", "", true},
		{"bracketed localhost rejected", "https://[localhost]/sub/abc", "", true},
		{"malformed percent in path rejected", "https://new.example.com/sub/%ZZ", "", true},
		{"malformed percent in query rejected", "https://new.example.com/sub/abc?a=%ZZ", "", true},
		{"truncated percent in query rejected", "https://new.example.com/sub/abc?a=%2", "", true},
		{"dangling percent in query rejected", "https://new.example.com/sub/abc?a=100%", "", true},
		{"malformed percent in fragment rejected", "https://new.example.com/sub/abc#%ZZ", "", true},
		{"unresolved double braces rejected", "https://new.example.com/sub/{{UNKNOWN}}", "", true},
		{"unresolved single braces rejected", "https://new.example.com/sub/{subId}", "", true},
		{"stray brace rejected", "https://new.example.com/sub/abc}", "", true},
		{"ftp scheme rejected", "ftp://new.example.com/sub/abc", "", true},
		{"javascript scheme rejected", "javascript:alert(1)", "", true},
		{"opaque https rejected", "https:new.example.com/sub/abc", "", true},
		{"missing host rejected", "https:///sub/abc", "", true},
		{"empty trailing colon port rejected", "https://new.example.com:/sub/abc", "", true},
		{"port zero rejected", "https://new.example.com:0/sub/abc", "", true},
		{"port over 65535 rejected", "https://new.example.com:65536/sub/abc", "", true},
		{"leading-zero port rejected", "https://new.example.com:0443/sub/abc", "", true},
		{"credentials rejected", "https://user:pass@new.example.com/sub/abc", "", true},
		{"invalid host label rejected", "https://bad..example.com/sub/abc", "", true},
		{"inner space rejected", "https://new.example.com/my sub/abc", "", true},
		{"CRLF rejected", "https://new.example.com/sub/abc\r\nX-Evil: 1", "", true},
		{"NUL byte rejected", "https://new.example.com/sub/abc\x00", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateHappMigrationURL(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateHappMigrationURL(%q) = %q, nil; want error", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateHappMigrationURL(%q): unexpected error %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ValidateHappMigrationURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestValidateHappMigrationURLTemplate(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"empty", "", "", false},
		{"bare domain with token gets https", "new.example.com/sub/{{SUB_ID}}", "https://new.example.com/sub/{{SUB_ID}}", false},
		{"all allowed metadata tokens", "https://new.example.com:2096/sub/{{SUB_ID}}?e={{EMAIL}}&i={{ID}}&s={{SHORT_ID}}&t={{TELEGRAM_ID}}", "https://new.example.com:2096/sub/{{SUB_ID}}?e={{EMAIL}}&i={{ID}}&s={{SHORT_ID}}&t={{TELEGRAM_ID}}", false},
		{"valid bracketed IPv6 template with port", "https://[2001:db8::1]:443/sub/{{SUB_ID}}", "https://[2001:db8::1]:443/sub/{{SUB_ID}}", false},
		{"unbracketed IPv6 template with port rejected", "https://2001:db8::1:443/sub/{{SUB_ID}}", "", true},
		{"schemeless unbracketed IPv6 template with port rejected", "2001:db8::1:443/sub/{{SUB_ID}}", "", true},
		{"unknown token rejected", "https://new.example.com/sub/{{INBOUND}}", "", true},
		{"typo token rejected", "https://new.example.com/sub/{{SUBID}}", "", true},
		{"single-brace placeholder rejected", "https://new.example.com/sub/{subId}", "", true},
		{"unclosed brace rejected", "https://new.example.com/sub/{{SUB_ID", "", true},
		{"token as entire host rejected", "https://{{SUB_ID}}/sub", "", true},
		{"bracketed non-IPv6 host rejected", "https://[new.example.com]/sub/{{SUB_ID}}", "", true},
		{"malformed percent before token rejected", "https://new.example.com/sub/%{{SUB_ID}}", "", true},
		{"malformed percent in query rejected", "https://new.example.com/sub/{{SUB_ID}}?a=%ZZ", "", true},
		{"ftp scheme rejected", "ftp://new.example.com/sub/{{SUB_ID}}", "", true},
		{"credentials rejected", "https://u:p@new.example.com/sub/{{SUB_ID}}", "", true},
		{"control char rejected", "https://new.example.com/sub/{{SUB_ID}}\n", "", true},
		{"space rejected", "https://new.example.com/my sub/{{SUB_ID}}", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateHappMigrationURLTemplate(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateHappMigrationURLTemplate(%q) = %q, nil; want error", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateHappMigrationURLTemplate(%q): unexpected error %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ValidateHappMigrationURLTemplate(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
