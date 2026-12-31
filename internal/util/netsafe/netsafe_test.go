package netsafe

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
)

func TestIsBlockedIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", true},
		{"::1", true},
		{"10.0.0.5", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"169.254.0.1", true},
		{"0.0.0.0", true},
		{"::", true},
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"2606:4700:4700::1111", false},
		// IPv6 transition prefixes tunnel an arbitrary IPv4 destination that
		// Go's net.IP predicates do not see through (GHSA-cfpf-wmjp-gh6c).
		{"2002:7f00:0001::1", true},           // 6to4 -> 127.0.0.1
		{"2002:a9fe:a9fe::1", true},           // 6to4 -> 169.254.169.254
		{"64:ff9b::7f00:1", true},             // NAT64 well-known -> 127.0.0.1
		{"64:ff9b::a9fe:a9fe", true},          // NAT64 well-known -> 169.254.169.254
		{"64:ff9b:1::a9fe:a9fe", true},        // NAT64 local-use
		{"2001:0:dead:beef::80ff:fffe", true}, // Teredo -> 127.0.0.1
		{"100.64.0.1", true},                  // CGNAT
		{"::ffff:100.64.0.1", true},           // CGNAT via 4-in-6
		{"fec0::1", true},                     // site-local
		{"64:ff9b::8.8.8.8", false},           // NAT64 to a public host stays reachable
		{"2001:db8::1", false},                // documentation prefix is not Teredo
	}
	for _, c := range cases {
		t.Run(c.ip, func(t *testing.T) {
			ip := net.ParseIP(c.ip)
			if ip == nil {
				t.Fatalf("could not parse %q", c.ip)
			}
			if got := IsBlockedIP(ip); got != c.want {
				t.Fatalf("IsBlockedIP(%s) = %v, want %v", c.ip, got, c.want)
			}
		})
	}
}

func TestAllowPrivateFromContext_RoundTrip(t *testing.T) {
	ctx := ContextWithAllowPrivate(context.Background(), true)
	if !AllowPrivateFromContext(ctx) {
		t.Fatal("expected AllowPrivate=true after ContextWithAllowPrivate(true)")
	}
	ctx = ContextWithAllowPrivate(ctx, false)
	if AllowPrivateFromContext(ctx) {
		t.Fatal("expected AllowPrivate=false after overriding with false")
	}
}

func TestNormalizeHost_Valid(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"example.com", "example.com"},
		{"  example.com  ", "example.com"},
		{"a.b.c.example.com", "a.b.c.example.com"},
		{"10.0.0.1", "10.0.0.1"},
		{"[2606:4700:4700::1111]", "2606:4700:4700::1111"},
		{"2606:4700:4700::1111", "2606:4700:4700::1111"},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got, err := NormalizeHost(c.in)
			if err != nil {
				t.Fatalf("NormalizeHost(%q) returned error: %v", c.in, err)
			}
			if !strings.EqualFold(got, c.want) {
				t.Fatalf("NormalizeHost(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestNormalizeHost_Invalid(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"-leading-dash.com",
		"trailing-dash-.com",
		"bad host with spaces",
		"under_score.example.com",
		"exa$mple.com",
		strings.Repeat("a", 254),
	}
	for _, in := range cases {
		t.Run(in, func(t *testing.T) {
			if _, err := NormalizeHost(in); err == nil {
				t.Fatalf("NormalizeHost(%q) expected error, got nil", in)
			}
		})
	}
}

func TestSSRFGuardedDialContext_BlocksLiteralPrivateIP(t *testing.T) {
	_, err := SSRFGuardedDialContext(context.Background(), "tcp", "127.0.0.1:1")
	if err == nil {
		t.Fatal("expected dial to 127.0.0.1 to be blocked")
	}
	if !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected 'blocked' in error, got: %v", err)
	}
}

func TestSSRFGuardedDialContext_AllowPrivateBypassesGuard(t *testing.T) {
	ctx := ContextWithAllowPrivate(context.Background(), true)
	_, err := SSRFGuardedDialContext(ctx, "tcp", "127.0.0.1:1")
	if err == nil {
		t.Fatal("dial to a closed loopback port should still fail at the connect step")
	}
	if strings.Contains(err.Error(), "blocked private/internal address") {
		t.Fatalf("expected guard to be bypassed when AllowPrivate=true, got: %v", err)
	}
}

func TestSSRFGuardedDialContext_BadAddress(t *testing.T) {
	if _, err := SSRFGuardedDialContext(context.Background(), "tcp", "no-port"); err == nil {
		t.Fatal("expected error for address without port")
	}
}

func TestHoldsBlockedIP(t *testing.T) {
	for network, want := range map[string]bool{
		// Each starts outside the internal range that it reaches into.
		"8.0.0.0/6": true, "126.0.0.0/7": true, "168.0.0.0/6": true, "172.0.0.0/11": true,
		"192.160.0.0/12": true, "100.0.0.0/8": true, "192.0.0.0/3": true,
		"f800::/5": true, "fe00::/8": true, "ff00::/14": true, "ff12::/16": true, "2000::/14": true,
		// These carry IPv4 addresses.
		"::ffff:8.0.0.0/102": true, "64:ff9b::800:0/102": true, "64:ff9a::/31": true,
		"::ffff:8.8.8.0/120": false, "64:ff9b::808:800/120": false,
		"10.0.0.7/32": true, "::1/128": true, "0.0.0.0/0": true, "::/0": true,
		"8.8.8.0/24": false, "172.32.0.0/11": false, "2001:4860::/32": false, "2001::/32": true,
	} {
		if got := HoldsBlockedIP(netip.MustParsePrefix(network)); got != want {
			t.Errorf("HoldsBlockedIP(%s) = %v, want %v", network, got, want)
		}
	}
}

// A proxy cannot be asked for a second address, and a host's IPv6 may have a route but no connection.
func TestProxiedAddressPrefersARoutedIPv4(t *testing.T) {
	conn, err := net.Dial("udp4", "8.8.8.8:9")
	if err != nil {
		t.Skip("this host has no IPv4 route")
	}
	_ = conn.Close()
	v6, v4 := net.IPAddr{IP: net.ParseIP("2001:4860:4860::8888")}, net.IPAddr{IP: net.ParseIP("8.8.8.8")}
	if got := proxiedAddress(t.Context(), []net.IPAddr{v6, v4}); !got.Equal(v4.IP) {
		t.Errorf("proxiedAddress = %s, want %s", got, v4.IP)
	}
	if got := proxiedAddress(t.Context(), []net.IPAddr{v6}); !got.Equal(v6.IP) {
		t.Errorf("proxiedAddress = %s, want %s", got, v6.IP)
	}
}
