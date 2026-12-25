package happheader

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func numberedLines(n int) string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf("x-test-%d: 1", i+1)
	}
	return strings.Join(lines, "\n")
}

// #7626: Happ documents more parameters than the panel has settings for.
func TestParseAccepts(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []Header
	}{
		{"empty field", "", nil},
		{"only blank lines", " \r\n\n\t", nil},
		{
			"colons after the first belong to the value",
			"check-url-via-proxy: https://example.com/a",
			[]Header{{"check-url-via-proxy", "https://example.com/a"}},
		},
		{
			"CRLF, blank lines and outer spaces",
			"  subscriptions-collapse :  0  \r\n\r\nmux-enable:1\r\n",
			[]Header{{"subscriptions-collapse", "0"}, {"mux-enable", "1"}},
		},
		{
			// Happ documents these three, so no blanket Proxy-* ban.
			"documented proxy parameters",
			"proxy-enable: 1\nproxy-ping-timeout: 10\nproxy-ping-mode: keepalive",
			[]Header{{"proxy-enable", "1"}, {"proxy-ping-timeout", "10"}, {"proxy-ping-mode", "keepalive"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.raw)
			if err != nil {
				t.Fatalf("Parse(%q) error: %v", tc.raw, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("Parse(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}

	if got, err := Parse(numberedLines(64)); err != nil || len(got) != 64 {
		t.Fatalf("64 headers: got %d, error %v", len(got), err)
	}
	if _, err := Parse("x-test: " + strings.Repeat("a", 4096-len("x-test: "))); err != nil {
		t.Fatalf("exactly 4096 bytes: %v", err)
	}
}

// #7626: a bad line is refused with its number instead of being silently dropped.
func TestParseRejects(t *testing.T) {
	const reserved = "is managed by the panel or the web server and cannot be set here"
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"no colon", "mux-enable: 1\nsubscriptions-collapse 0", `line 2: expected "name: value"`},
		{"blank lines still count", "mux-enable: 1\r\n\r\nbroken", `line 3: expected "name: value"`},
		{"empty name", ": 0", "line 1: the header name is empty"},
		{"empty value", "mux-enable: 1\nping-result:  ", `line 2: header "ping-result" has no value`},
		{"name is not a token", "ping result: icon", `line 1: "ping result" is not a valid header name`},
		{"control character in the value", "ping-result: ic\x00on", `line 1: the value of "ping-result" contains a control character`},
		{"lone carriage return in the value", "ping-result: icon\rrouting: x", `line 1: the value of "ping-result" contains a control character`},
		// "#" is a legal token character, and "#name: value" is Happ's body syntax.
		{"leading hash", "mux-enable: 1\n#ping-result: icon", `line 2: lines starting with "#" are not supported`},
		{"repeated name in another case", "New-Domain: a.example.com\nnew-domain: b.example.com", `line 2: header "new-domain" is already set on line 1`},
		{"panel header", "mux-enable: 1\nrouting: x", `line 2: header "routing" ` + reserved},
		{"transport header prefix", "content-type: text/html", `line 1: header "content-type" ` + reserved},
		{"65 headers", numberedLines(65), "line 65: more than 64 headers"},
		{"4097 bytes", "x-test: " + strings.Repeat("a", 4097-len("x-test: ")), "the field is 4097 bytes long, the limit is 4096"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.raw)
			if err == nil {
				t.Fatalf("Parse accepted %q", tc.raw)
			}
			if err.Error() != tc.want {
				t.Fatalf("error = %q, want %q", err, tc.want)
			}
			if got != nil {
				t.Fatalf("headers returned with an error: %v", got)
			}
		})
	}
}

// #7626: a restored backup can hold anything, and one bad line must not cost the good ones.
func TestParseStoredKeepsGoodLines(t *testing.T) {
	got, err := ParseStored("mux-enable: 1\nbroken\nRouting: x\nMux-Enable: 0\nping-result: icon")
	if want := []Header{{"mux-enable", "1"}, {"ping-result", "icon"}}; !slices.Equal(got, want) {
		t.Fatalf("headers = %v, want %v", got, want)
	}
	want := strings.Join([]string{
		`line 2: expected "name: value"`,
		`line 3: header "Routing" is managed by the panel or the web server and cannot be set here`,
		`line 4: header "Mux-Enable" is already set on line 1`,
	}, "\n")
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func TestParseStoredEnforcesLimits(t *testing.T) {
	got, err := ParseStored(numberedLines(200))
	if want := "line 65: more than 64 headers"; len(got) != 64 || err == nil || err.Error() != want {
		t.Fatalf("200 stored headers: kept %d, error %v; want 64 and %q", len(got), err, want)
	}
	got, err = ParseStored("mux-enable: 1\nx-test: " + strings.Repeat("a", 5000))
	if want := []Header{{"mux-enable", "1"}}; !slices.Equal(got, want) {
		t.Fatalf("oversized field: headers = %v, want %v", got, want)
	}
	if want := "line 2: the field exceeds 4096 bytes"; err == nil || err.Error() != want {
		t.Fatalf("oversized field: error = %v, want %q", err, want)
	}
}
