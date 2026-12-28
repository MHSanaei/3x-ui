package tsubasa

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"testing"
	"time"
)

func TestLinkOptionsDefaults(t *testing.T) {
	for _, o := range []*LinkOptions{nil, {}, {Mode: "obfs"}} {
		if err := o.Validate(); err != nil || !o.IsDefault() {
			t.Fatalf("default rejected: %v", err)
		}
		if q, err := o.QueryValues(); err != nil || q.Encode() != "obfs=tls" {
			t.Fatalf("default URI changed: %v", err)
		}
		if config, err := o.ServerTOML(); err != nil || config != "" {
			t.Fatalf("default server config changed: %v", err)
		}
		if _, pinned := o.PinnedIPv4(); pinned {
			t.Fatal("default link unexpectedly has a pinned destination")
		}
	}
}

func TestLinkOptionsQUIC(t *testing.T) {
	o := &LinkOptions{Mode: "quic", Hostname: "vpn.example.net", FallbackIPv4: "93.184.216.34"}
	if err := o.Validate(); err != nil || o.IsDefault() {
		t.Fatalf("valid QUIC profile rejected: %v", err)
	}
	q, err := o.QueryValues()
	if err != nil || q.Encode() != "hello=browser&look=quic&sni=vpn.example.net" {
		t.Fatalf("unexpected QUIC URI profile: %v", err)
	}
	config, err := o.ServerTOML()
	if err != nil || config != "look = \"quic\"\nlook-site = \"93.184.216.34:443\"\n" {
		t.Fatalf("unexpected QUIC pinned config: %v", err)
	}
	if addr, ok := o.PinnedIPv4(); !ok || addr.String() != "93.184.216.34" {
		t.Fatal("fixed IPv4 pin missing")
	}
}

func TestLinkOptionsTransports(t *testing.T) {
	quic := &LinkOptions{Mode: "quic", Hostname: "vpn.example.net", FallbackIPv4: "93.184.216.34"}
	for _, tc := range []struct {
		name, serverTransport, want string
		options                     *LinkOptions
	}{
		{"udp-default", "", "obfs=tls", nil},
		{"udp-explicit", "udp", "obfs=tls", nil},
		{"fake-tcp", "faketcp", "obfs=tls&transport=faketcp", nil},
		{"auto", "auto", "obfs=tls&transport=faketcp-auto", nil},
		{"quic-udp", "udp", "hello=browser&look=quic&sni=vpn.example.net", quic},
		{"quic-auto", "auto", "hello=browser&look=quic&sni=vpn.example.net&transport=faketcp-auto", quic},
		{"quic-fake-tcp-invalid", "faketcp", "", quic},
		{"client-auto-name-invalid", "faketcp-auto", "", nil},
		{"arbitrary-transport-invalid", "tcp", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := tc.options.QueryValuesForTransport(tc.serverTransport)
			if tc.want == "" {
				if err == nil || q != nil {
					t.Fatal("invalid mode/transport combination produced query")
				}
				return
			}
			if err != nil || q.Encode() != tc.want {
				t.Fatalf("unexpected profile: %v", err)
			}
		})
	}
}

func TestLinkOptionsRejectInvalid(t *testing.T) {
	cases := []LinkOptions{
		{Mode: "unknown"},
		{Mode: "obfs", Hostname: "vpn.example.net"},
		{Mode: "obfs", FallbackIPv4: "93.184.216.34"},
		{Mode: "quic"},
		{Mode: "quic", Hostname: "vpn.example.net"},
	}
	for _, hostname := range []string{
		"localhost", "vpn.local", "vpn.internal", "vpn.home.arpa", "*.example.net",
		"https://vpn.example.net", "vpn.example.net:443", "vpn.example.net\n",
		"vpn..example.net", "vpn-.example.net", "vpn.example.net.", "1.2.3.4",
		"vpn.example.123", "invalid hostname", "-vpn.example.net",
	} {
		cases = append(cases, LinkOptions{Mode: "quic", Hostname: hostname, FallbackIPv4: "93.184.216.34"})
	}
	for _, ip := range []string{
		"localhost", "vpn.example.net", "93.184.216.34:443", "93.184.216.34/32", "93.184.216.34\n",
		"::ffff:93.184.216.34", "2001:4860:4860::8888", "0.0.0.0", "10.0.0.1",
		"100.64.0.1", "127.0.0.1", "169.254.169.254", "172.16.0.1", "192.0.0.1",
		"192.0.2.1", "192.168.1.1", "198.18.0.1", "198.51.100.1", "203.0.113.1",
		"224.0.0.1", "240.0.0.1", "255.255.255.255",
	} {
		cases = append(cases, LinkOptions{Mode: "quic", Hostname: "vpn.example.net", FallbackIPv4: ip})
	}
	for i := range cases {
		o := &cases[i]
		if err := o.Validate(); err == nil {
			t.Fatalf("invalid link options accepted: case %d", i)
		}
		if q, err := o.QueryValues(); err == nil || q != nil {
			t.Fatalf("invalid case %d produced link parameters", i)
		}
		if config, err := o.ServerTOML(); err == nil || config != "" {
			t.Fatalf("invalid case %d produced server config", i)
		}
	}
	var o LinkOptions
	if err := json.Unmarshal([]byte(`{"mode":"quic","extra":"not a supported flag"}`), &o); err == nil {
		t.Fatal("arbitrary link setting accepted")
	}
}

// A dry run against an administrator-provided verified upstream 313.43
// executable checks CLI/parser compatibility only. No process is started
// as a tunnel, and a fixed literal fallback needs no DNS lookup.
func TestLinkOptionsOfficialDryRun(t *testing.T) {
	binary := os.Getenv("TSUBASA_TEST_BINARY")
	if binary == "" {
		t.Skip("supply verified upstream 313.43 binary")
	}
	quic := &LinkOptions{Mode: "quic", Hostname: "vpn.example.net", FallbackIPv4: "93.184.216.34"}
	for _, tc := range []struct {
		name, serverTransport, wireTransport string
		link                                 *LinkOptions
	}{
		{"obfs-default", "", "", nil},
		{"obfs-faketcp", "faketcp", "faketcp", nil},
		{"obfs-auto", "auto", "faketcp-auto", nil},
		{"quic-udp", "udp", "", quic},
		{"quic-auto", "auto", "faketcp-auto", quic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := sample(t)
			c.Binary = binary
			c.Link = tc.link
			c.Server = &ServerOptions{Transport: tc.serverTransport}
			p, err := Prepare(t.TempDir(), c)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := p.Check(ctx); err != nil {
				t.Fatal(err)
			}
			links, err := p.Links(ctx, "example.net")
			if err != nil || len(links) != len(c.Clients) {
				t.Fatalf("official link check: %v", err)
			}
			for _, raw := range links {
				u, err := url.Parse(raw)
				if err != nil {
					t.Fatal("official URI failed to parse")
				}
				q := u.Query()
				if q.Get("transport") != tc.wireTransport {
					t.Fatal("unexpected official transport")
				}
				if tc.link.IsDefault() {
					if q.Get("obfs") != "tls" || q.Get("look") != "" ||
						q.Get("hello") != "" || q.Get("sni") != "" {
						t.Fatal("unexpected official obfs link parameters")
					}
					continue
				}
				// The official generator derives SNI from the pinned IP;
				// the panel emits the independently configured hostname.
				if q.Get("look") != "quic" || q.Get("hello") != "browser" ||
					q.Get("obfs") != "" || q.Get("sni") != tc.link.FallbackIPv4 {
					t.Fatal("unexpected official QUIC link parameters")
				}
			}
		})
	}
}
