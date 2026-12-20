package common

import (
	"strings"
	"testing"
)

func TestIsSubMetadataPlaceholderToken(t *testing.T) {
	allowed := []string{"EMAIL", "ID", "SHORT_ID", "SUB_ID", "TELEGRAM_ID"}
	for _, tok := range allowed {
		if !IsSubMetadataPlaceholderToken(tok) {
			t.Errorf("IsSubMetadataPlaceholderToken(%q) = false, want true", tok)
		}
	}
	disallowed := []string{"", "email", "INBOUND", "SUBID", "HOST", "TRAFFIC_LEFT"}
	for _, tok := range disallowed {
		if IsSubMetadataPlaceholderToken(tok) {
			t.Errorf("IsSubMetadataPlaceholderToken(%q) = true, want false", tok)
		}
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
		{"unicode IDN normalized to punycode", "пример.рф", "xn--e1afmkfd.xn--p1ai", false},
		{"unicode IDN NFD normalized", "bu\u0308cher.example.com", "xn--bcher-kva.example.com", false},
		{"valid hex-prefixed subdomain with public TLD", "0x1.example.com", "0x1.example.com", false},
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
		{"single-label internal host rejected", "sub-internal", "", true},
		{"numeric TLD rejected", "new.example.123", "", true},
		{"invalid IPv4 rejected", "999.999.999.999", "", true},
		{"shorthand IPv4 rejected", "127.1", "", true},
		{"WHATWG hex IPv4 two labels rejected", "0x7f.0x1", "", true},
		{"WHATWG hex IPv4 four labels rejected", "127.0.0.0x1", "", true},
		{"WHATWG bare 0x TLD rejected", "127.0.0.0x", "", true},
		{"WHATWG hex-ending domain rejected", "example.0x1", "", true},
		{"WHATWG 0x-ending domain rejected", "example.0x", "", true},
		{"WHATWG single-label 0x rejected", "0x", "", true},
		{"WHATWG fullwidth hex IPv4 rejected", "０ｘ７ｆ．０ｘ１", "", true},
		{"one-char TLD rejected", "example.a", "", true},
		{"root dot only rejected", ".", "", true},
		{"invalid punycode rejected", "xn--invalid---.example.com", "", true},
		{"backslash rejected", `new\example.com`, "", true},
		{"percent rejected", "new%2eexample.com", "", true},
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
		name       string
		in         string
		want       string
		wantErr    bool
		wantReason string
	}{
		{"empty", "", "", false, ""},
		{"spaces only", "   ", "", false, ""},
		{"valid https with path and query", " https://new.example.com:2096/sub/abc?a=1#frag ", "https://new.example.com:2096/sub/abc?a=1#frag", false, ""},
		{"valid percent-encoding in path query fragment without double encoding", "https://new.example.com/sub/a%20b?x=%2B&y=%40#frag%23", "https://new.example.com/sub/a%20b?x=%2B&y=%40#frag%23", false, ""},
		{"valid single trailing dot preserved", "https://New.Example.COM./sub/abc", "https://new.example.com./sub/abc", false, ""},
		{"valid absolute single-label DNS trailing dot preserved", "https://router./sub/abc", "https://router./sub/abc", false, ""},
		{"valid absolute single-label DNS trailing dot with port", "https://router.:8443/sub/abc", "https://router.:8443/sub/abc", false, ""},
		{"valid unicode IDN trailing dot preserved as punycode", "https://пример.рф./sub/abc", "https://xn--e1afmkfd.xn--p1ai./sub/abc", false, ""},
		{"valid single-label internal DNS hostname", "https://sub-internal/sub/abc", "https://sub-internal/sub/abc", false, ""},
		{"valid single-label non-hex 0x hostname", "https://0xnode/sub/abc", "https://0xnode/sub/abc", false, ""},
		{"valid hex-prefixed subdomain with normal TLD", "https://0x1.example.com/sub/abc", "https://0x1.example.com/sub/abc", false, ""},
		{"valid leading-zero decimal port normalized", "https://new.example.com:0443/sub/abc", "https://new.example.com:443/sub/abc", false, ""},
		{"valid leading-zero IPv6 port normalized", "https://[2001:db8::1]:08443/sub/abc", "https://[2001:db8::1]:8443/sub/abc", false, ""},
		{"valid single-label internal DNS with port", "http://vpn-01:8080/sub/abc", "http://vpn-01:8080/sub/abc", false, ""},
		{"valid multi-label internal DNS", "https://sub.internal/sub/abc", "https://sub.internal/sub/abc", false, ""},
		{"valid unicode IDN normalized to punycode", "https://пример.рф/sub/abc?a=1", "https://xn--e1afmkfd.xn--p1ai/sub/abc?a=1", false, ""},
		{"valid unicode IDN NFD normalized", "https://bu\u0308cher.example.com:8443/sub/abc", "https://xn--bcher-kva.example.com:8443/sub/abc", false, ""},
		{"valid unicode IDN with ideographic dot", "https://пример。рф/sub/abc", "https://xn--e1afmkfd.xn--p1ai/sub/abc", false, ""},
		{"valid single-label unicode IDN", "https://пример/sub/abc", "https://xn--e1afmkfd/sub/abc", false, ""},
		{"valid punycode host", "https://xn--e1afmkfd.xn--p1ai/sub/abc", "https://xn--e1afmkfd.xn--p1ai/sub/abc", false, ""},
		{"valid non-ASCII path escaped without touching ASCII", "https://пример.рф/подписка/a%20b?k=1", "https://xn--e1afmkfd.xn--p1ai/%D0%BF%D0%BE%D0%B4%D0%BF%D0%B8%D1%81%D0%BA%D0%B0/a%20b?k=1", false, ""},
		{"valid IPv4 with port", "https://203.0.113.10:2096/sub/abc", "https://203.0.113.10:2096/sub/abc", false, ""},
		{"valid http IPv6", "http://[2001:db8::1]:8080/sub/abc", "http://[2001:db8::1]:8080/sub/abc", false, ""},
		{"valid https bracketed IPv6 with port", "https://[2001:db8::1]:443/sub", "https://[2001:db8::1]:443/sub", false, ""},
		{"valid https bracketed IPv6 without port", "https://[2001:db8::1]/sub/abc", "https://[2001:db8::1]/sub/abc", false, ""},
		{"valid localhost", "http://localhost:2096/sub/abc", "http://localhost:2096/sub/abc", false, ""},
		{"unbracketed IPv6 with port rejected", "https://2001:db8::1:443/sub", "", true, "invalid_host"},
		{"unbracketed loopback IPv6 with port rejected", "https://::1:443/sub", "", true, "invalid_host"},
		{"unbracketed IPv6 without port rejected", "https://2001:db8::1/sub", "", true, "invalid_host"},
		{"IPv6 zone ID rejected", "https://[fe80::1%25eth0]/sub", "", true, "invalid_host"},
		{"bracketed domain rejected", "https://[example.com]/sub/abc", "", true, "invalid_host"},
		{"bracketed IPv4 rejected", "https://[1.2.3.4]/sub/abc", "", true, "invalid_host"},
		{"bracketed IPv4 with port rejected", "https://[1.2.3.4]:2096/sub/abc", "", true, "invalid_host"},
		{"bracketed localhost rejected", "https://[localhost]/sub/abc", "", true, "invalid_host"},
		{"percent-encoded host rejected", "https://example%2ecom/sub/abc", "", true, "invalid_host"},
		{"backslash in authority rejected", `https://evil.com\@good.com/sub`, "", true, "invalid_url"},
		{"backslash in path rejected", `https://good.com/sub\abc`, "", true, "invalid_url"},
		{"double trailing dot rejected", "https://example.com../sub", "", true, "invalid_host"},
		{"IPv4 trailing dot rejected", "https://203.0.113.10./sub", "", true, "invalid_host"},
		{"all-numeric single label rejected", "https://2130706433/sub", "", true, "invalid_host"},
		{"shorthand IPv4 rejected", "https://127.1/sub", "", true, "invalid_host"},
		{"octal IPv4 rejected", "https://0177.0.0.1/sub", "", true, "invalid_host"},
		{"hex IPv4 differential rejected", "https://0x7f000001/sub", "", true, "invalid_host"},
		{"WHATWG bare 0x rejected", "https://0x/sub", "", true, "invalid_host"},
		{"WHATWG bare 0x trailing dot rejected", "https://0x./sub", "", true, "invalid_host"},
		{"WHATWG hex IPv4 two labels rejected", "https://0x7f.0x1/sub", "", true, "invalid_host"},
		{"WHATWG hex IPv4 trailing dot rejected", "https://0x7f.0x1./sub", "", true, "invalid_host"},
		{"WHATWG mixed decimal-hex IPv4 rejected", "https://127.0.0.0x1/sub", "", true, "invalid_host"},
		{"WHATWG trailing empty 0x rejected", "https://127.0.0.0x/sub", "", true, "invalid_host"},
		{"WHATWG domain ending in 0x1 rejected", "https://example.0x1/sub", "", true, "invalid_host"},
		{"WHATWG domain ending in 0x rejected", "https://example.0x/sub", "", true, "invalid_host"},
		{"WHATWG fullwidth hex IPv4 rejected", "https://０ｘ７ｆ．０ｘ１/sub", "", true, "invalid_host"},
		{"root dot only rejected", "https://./sub", "", true, "invalid_host"},
		{"invalid punycode rejected", "https://xn--invalid---.example.com/sub", "", true, "invalid_host"},
		{"underscore host rejected", "https://bad_host.example.com/sub", "", true, "invalid_host"},
		{"malformed percent in path rejected", "https://new.example.com/sub/%ZZ", "", true, "malformed_percent_encoding"},
		{"malformed percent in query rejected", "https://new.example.com/sub/abc?a=%ZZ", "", true, "malformed_percent_encoding"},
		{"truncated percent in query rejected", "https://new.example.com/sub/abc?a=%2", "", true, "malformed_percent_encoding"},
		{"dangling percent in query rejected", "https://new.example.com/sub/abc?a=100%", "", true, "malformed_percent_encoding"},
		{"malformed percent in fragment rejected", "https://new.example.com/sub/abc#%ZZ", "", true, "malformed_percent_encoding"},
		{"unresolved double braces rejected", "https://new.example.com/sub/{{UNKNOWN}}", "", true, "invalid_braces"},
		{"unresolved single braces rejected", "https://new.example.com/sub/{subId}", "", true, "invalid_braces"},
		{"stray brace rejected", "https://new.example.com/sub/abc}", "", true, "invalid_braces"},
		{"schemeless rejected by final validator", "new.example.com/sub/abc", "", true, "invalid_scheme"},
		{"ftp scheme rejected", "ftp://new.example.com/sub/abc", "", true, "invalid_scheme"},
		{"javascript scheme rejected", "javascript:alert(1)", "", true, "invalid_scheme"},
		{"opaque https rejected", "https:new.example.com/sub/abc", "", true, "invalid_scheme"},
		{"missing host rejected", "https:///sub/abc", "", true, "invalid_host"},
		{"empty trailing colon port rejected", "https://new.example.com:/sub/abc", "", true, "invalid_port"},
		{"port zero rejected", "https://new.example.com:0/sub/abc", "", true, "invalid_port"},
		{"port double zero rejected", "https://new.example.com:00/sub/abc", "", true, "invalid_port"},
		{"port over 65535 rejected", "https://new.example.com:65536/sub/abc", "", true, "invalid_port"},
		{"leading-zero port over 65535 rejected", "https://new.example.com:065536/sub/abc", "", true, "invalid_port"},
		{"signed port rejected", "https://new.example.com:+443/sub/abc", "", true, "invalid_port"},
		{"hex port rejected", "https://new.example.com:0x1bb/sub/abc", "", true, "invalid_port"},
		{"credentials rejected", "https://user:pass@new.example.com/sub/abc", "", true, "credentials_not_allowed"},
		{"empty credentials rejected", "https://@new.example.com/sub/abc", "", true, "credentials_not_allowed"},
		{"invalid host label rejected", "https://bad..example.com/sub/abc", "", true, "invalid_host"},
		{"inner space rejected", "https://new.example.com/my sub/abc", "", true, "whitespace"},
		{"CRLF rejected", "https://new.example.com/sub/abc\r\nX-Evil: 1", "", true, "control_character"},
		{"NUL byte rejected", "https://new.example.com/sub/abc\x00", "", true, "control_character"},
		{"invalid UTF-8 rejected", "https://new.example.com/sub/\xff", "", true, "invalid_url"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateHappMigrationURL(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateHappMigrationURL(%q) = %q, nil; want error", tc.in, got)
				}
				if tc.wantReason != "" {
					if gotReason := HappMigrationURLReason(err); gotReason != tc.wantReason {
						t.Fatalf("HappMigrationURLReason(%v) = %q, want %q", err, gotReason, tc.wantReason)
					}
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
		name       string
		in         string
		want       string
		wantErr    bool
		wantReason string
	}{
		{"empty", "", "", false, ""},
		{"bare domain with token gets https", "new.example.com/sub/{{SUB_ID}}", "https://new.example.com/sub/{{SUB_ID}}", false, ""},
		{"single-label internal host with port gets https", "sub-internal:8080/sub/{{SUB_ID}}", "https://sub-internal:8080/sub/{{SUB_ID}}", false, ""},
		{"absolute single-label DNS trailing dot preserved", "https://router./sub/{{SUB_ID}}", "https://router./sub/{{SUB_ID}}", false, ""},
		{"schemeless leading-zero port gets https", "legacy.example.com:0443/sub/{{SUB_ID}}", "https://legacy.example.com:0443/sub/{{SUB_ID}}", false, ""},
		{"WHATWG hex IPv4 template rejected", "https://0x7f.0x1/sub/{{SUB_ID}}", "", true, "invalid_host"},
		{"WHATWG bare 0x template rejected", "https://0x/sub/{{SUB_ID}}", "", true, "invalid_host"},
		{"unicode IDN preserved non-destructively in saved template", "https://пример.рф/sub/{{SUB_ID}}", "https://пример.рф/sub/{{SUB_ID}}", false, ""},
		{"schemeless unicode IDN gets https", "пример.рф/sub/{{SUB_ID}}", "https://пример.рф/sub/{{SUB_ID}}", false, ""},
		{"all allowed metadata tokens", "https://new.example.com:2096/sub/{{SUB_ID}}?e={{EMAIL}}&i={{ID}}&s={{SHORT_ID}}&t={{TELEGRAM_ID}}", "https://new.example.com:2096/sub/{{SUB_ID}}?e={{EMAIL}}&i={{ID}}&s={{SHORT_ID}}&t={{TELEGRAM_ID}}", false, ""},
		{"valid bracketed IPv6 template with port", "https://[2001:db8::1]:443/sub/{{SUB_ID}}", "https://[2001:db8::1]:443/sub/{{SUB_ID}}", false, ""},
		{"unbracketed IPv6 template with port rejected", "https://2001:db8::1:443/sub/{{SUB_ID}}", "", true, "invalid_host"},
		{"schemeless unbracketed IPv6 template with port rejected", "2001:db8::1:443/sub/{{SUB_ID}}", "", true, "invalid_host"},
		{"opaque http:port rejected", "http:80/sub/{{SUB_ID}}", "", true, "invalid_scheme"},
		{"opaque javascript:digits rejected", "javascript:1234", "", true, "invalid_scheme"},
		{"unknown token rejected", "https://new.example.com/sub/{{INBOUND}}", "", true, "unsupported_token"},
		{"typo token rejected", "https://new.example.com/sub/{{SUBID}}", "", true, "unsupported_token"},
		{"single-brace placeholder rejected", "https://new.example.com/sub/{subId}", "", true, "invalid_braces"},
		{"unclosed brace rejected", "https://new.example.com/sub/{{SUB_ID", "", true, "invalid_braces"},
		{"token as entire host rejected", "https://{{SUB_ID}}/sub", "", true, "invalid_braces"},
		{"token in subdomain rejected", "https://{{SUB_ID}}.example.com/sub", "", true, "invalid_braces"},
		{"token in port rejected", "https://example.com:{{TELEGRAM_ID}}/sub", "", true, "invalid_braces"},
		{"bracketed non-IPv6 host rejected", "https://[new.example.com]/sub/{{SUB_ID}}", "", true, "invalid_host"},
		{"malformed percent before token rejected", "https://new.example.com/sub/%{{SUB_ID}}", "", true, "malformed_percent_encoding"},
		{"malformed percent in query rejected", "https://new.example.com/sub/{{SUB_ID}}?a=%ZZ", "", true, "malformed_percent_encoding"},
		{"ftp scheme rejected", "ftp://new.example.com/sub/{{SUB_ID}}", "", true, "invalid_scheme"},
		{"credentials rejected", "https://u:p@new.example.com/sub/{{SUB_ID}}", "", true, "credentials_not_allowed"},
		{"control char rejected", "https://new.example.com/sub/{{SUB_ID}}\n", "", true, "control_character"},
		{"space rejected", "https://new.example.com/my sub/{{SUB_ID}}", "", true, "whitespace"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateHappMigrationURLTemplate(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateHappMigrationURLTemplate(%q) = %q, nil; want error", tc.in, got)
				}
				if tc.wantReason != "" {
					if gotReason := HappMigrationURLReason(err); gotReason != tc.wantReason {
						t.Fatalf("HappMigrationURLReason(%v) = %q, want %q", err, gotReason, tc.wantReason)
					}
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
