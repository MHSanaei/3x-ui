package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestSubscriptionFetchClientBlocksPrivateDial(t *testing.T) {
	setupSettingTestDB(t)
	client := (&OutboundSubscriptionService{}).subscriptionFetchClient(5*time.Second, false)

	ctx := netsafe.ContextWithAllowPrivate(context.Background(), false)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	_, err = client.Do(req)
	if err == nil {
		t.Fatal("the fetch client dialed a private address instead of blocking it")
	}
	if !strings.Contains(err.Error(), "blocked private") {
		t.Fatalf("expected an SSRF-guard block, got a plain dial error: %v", err)
	}
}

func TestNamesInternalHostBlocksUnixSocketsAndLegacyIPv4(t *testing.T) {
	t.Parallel()

	blocked := []string{
		"/var/run/docker.sock",
		"/run/postgresql/.s.PGSQL.5432",
		"@service.sock",
		"relative/path.sock",
		`\\server.local\share`,
		"127.1",
		"127.0.1",
		"0177.0.0.1",
		"0x7f.0.0.1",
		"10.1",
		"169.254.43518",
		"0177.0.0.1:8080",
		"127.1:80",
		"2130706433",
	}
	for _, host := range blocked {
		if !namesInternalHost(host) {
			t.Errorf("namesInternalHost(%q) = false, want true", host)
		}
	}

	allowed := []string{
		"vpn.example.com",
		"vpn.example.com:443",
		"8.8.8.8",
		"1.1.1.1:443",
		"[2606:4700:4700::1111]:443",
		"0x08080808",
		"010.010.010.010",
		"8.526344",
	}
	for _, host := range allowed {
		if namesInternalHost(host) {
			t.Errorf("namesInternalHost(%q) = true, want false", host)
		}
	}
}

func TestLegacyIPv4RejectsGoOnlyNumericSyntax(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"0b1111111.0.0.1", "0o177.0.0.1", "0x7_f.0.0.1", "0x+7f.0.0.1", "4294967296", "256.0.0.1"} {
		if ip, ok := parseLegacyIPv4(host); ok {
			t.Errorf("parseLegacyIPv4(%q) = %v, accepted invalid inet_aton syntax", host, ip)
		}
	}
}

func TestLegacyAndSocketAddressesAtSSRFCallers(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"127.1", "0177.0.0.1", "0x7f.0.0.1", "0x7f000001", "2130706433", "169.254.43518", "/var/run/docker.sock", "@service.sock", "relative/path.sock"} {
		t.Run(host, func(t *testing.T) {
			outbound := map[string]any{"address": host, "port": 443}
			if reason := internalDialTarget(outbound, false, nil); reason == "" {
				t.Error("internal subscription target allowed")
			}
			if reason := internalDialTarget(outbound, true, nil); reason != "" {
				t.Errorf("AllowPrivate policy rejected target: %s", reason)
			}
			if isPublicRelayTarget(net.JoinHostPort(host, "443")) {
				t.Error("internal target classified as public relay")
			}
			if reason := internalDialTarget(outbound, true, []string{"443"}); reason == "" {
				t.Error("own-port protection bypassed with AllowPrivate")
			}
		})
	}
	for _, host := range []string{"8.8.8.8", "134744072", "0x08080808", "010.010.010.010", "8.526344", "vpn.example.com", "2606:4700:4700::1111"} {
		t.Run(host, func(t *testing.T) {
			outbound := map[string]any{"address": host, "port": 443}
			if reason := internalDialTarget(outbound, false, nil); reason != "" {
				t.Errorf("public subscription target rejected: %s", reason)
			}
			if !isPublicRelayTarget(net.JoinHostPort(host, "443")) {
				t.Error("public target classified as internal relay")
			}
		})
	}
}

// Each stream is one the core accepts, so a misspelled key cannot pass for a checked one.
func streamWith(t *testing.T, stream string) map[string]any {
	t.Helper()
	raw := `{"tag":"p","protocol":"vless","settings":{"address":"8.8.8.8","port":443,` +
		`"id":"00000000-0000-4000-8000-000000000000","encryption":"none"},"streamSettings":` + stream + `}`
	if err := xray.ValidateOutboundConfig([]byte(raw)); err != nil {
		t.Fatalf("the core refuses %s: %v", stream, err)
	}
	var outbound map[string]any
	if err := json.Unmarshal([]byte(raw), &outbound); err != nil {
		t.Fatal(err)
	}
	return outbound
}

func TestSubscriptionPolicyCoversStreamServers(t *testing.T) {
	t.Parallel()
	const (
		tcp      = `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"a.example.com"%s}}`
		kcp      = `{"network":"kcp","security":"tls","tlsSettings":{"serverName":"a.example.com"},"finalmask":{"udp":[%s]}}`
		realm    = `{"type":"Realm","settings":{"url":"%s","stunServers":["%s"]}}`
		resolver = `{"type":"xdns","settings":{"domains":[{"names":["t.example.com"],"types":[16]}],"resolvers":[{"addrs":["%s"]%s}]}}`
		doh      = `"echConfigList":"https://HOST/dns-query"`
	)
	for name, stream := range map[string]string{
		"tls":          fmt.Sprintf(tcp, `,`+doh),
		"tls, by name": fmt.Sprintf(tcp, `,"echConfigList":"b.example.com+udp://HOST"`),
		"download":     `{"network":"xhttp","security":"tls","tlsSettings":{"serverName":"a.example.com"},"xhttpSettings":{"extra":{"downloadSettings":{"address":"8.8.8.8","port":443,"network":"xhttp","security":"tls","tlsSettings":{"serverName":"a.example.com",` + doh + `}}}}}`,
		"realm":        fmt.Sprintf(kcp, fmt.Sprintf(realm, "realm+http://token@HOST/id", "8.8.8.8:3478")),
		"stun":         fmt.Sprintf(kcp, fmt.Sprintf(realm, "realm://token@8.8.8.8/id", "HOST")),
		"xdns":         fmt.Sprintf(kcp, fmt.Sprintf(resolver, "HOST", "")),
		"xdns, tcp":    fmt.Sprintf(kcp, fmt.Sprintf(resolver, "tcp://HOST", "")),
		"xdns, tls":    fmt.Sprintf(kcp, fmt.Sprintf(resolver, "https://8.8.8.8/dns-query", `,"tlsConfig":{"serverName":"a.example.com",`+doh+`}`)),
		"turn":         fmt.Sprintf(kcp, `{"type":"turn","settings":{"servers":[{"server":"turn:HOST","username":"u","password":"p"}]}}`),
		"xmc":          `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"a.example.com"},"finalmask":{"tcp":[{"type":"xmc","settings":{"yggdrasil":{"api":"http://HOST/api","username":"u","password":"p"}}}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			at := func(host string) map[string]any { return streamWith(t, strings.ReplaceAll(stream, "HOST", host)) }
			for _, host := range []string{"10.0.0.7:8443", "localhost:8443"} {
				if reason := internalDialTarget(at(host), false, nil); !strings.Contains(reason, "private/internal address") {
					t.Errorf("%s: reason = %q, want it refused as private", host, reason)
				}
				if reason := internalDialTarget(at(host), true, nil); reason != "" {
					t.Errorf("%s with allowPrivate: refused: %s", host, reason)
				}
			}
			if reason := internalDialTarget(at("vpn.example.com:62789"), false, []string{"11111"}); reason != "" {
				t.Errorf("public server refused: %s", reason)
			}
			for _, host := range []string{"vpn.example.com:62789", "vpn.example.com:062789"} {
				if reason := internalDialTarget(at(host), true, []string{"62789"}); !strings.Contains(reason, "Xray's own") {
					t.Errorf("%s: reason = %q, want the port refused", host, reason)
				}
			}
		})
	}
}

func TestSubscriptionPolicyCoversStreamNetworks(t *testing.T) {
	t.Parallel()
	const (
		stream = `{"network":"kcp","security":"tls","tlsSettings":{"serverName":"a.example.com"},"finalmask":{"udp":[%s]}}`
		hop    = `{"type":"udphop","settings":{"mode":"intervalRemote","remoteIPs":["8.8.8.8","%s"],"remotePorts":"1000-65000"}}`
		icmp   = `{"type":"xicmp","settings":{"ips":["%s"]}}`
		realm  = `{"type":"realm","settings":{"url":"realm://token@8.8.8.8/id","stunServers":["8.8.8.8:3478"],"portMapping":{"enabled":%s}}}`
	)
	for _, c := range []struct {
		mask, value string
		refused     bool
	}{
		{hop, "10.0.0.7", true},
		{hop, "192.168.0.0/24", true},
		{hop, "8.0.0.0/6", true},
		{hop, "2001:4860::/32", false},
		{hop, "8.8.4.0/24", false},
		{icmp, "::1", true},
		{icmp, "8.8.8.8", false},
		{realm, "true", true},
		{realm, "false", false},
	} {
		outbound := streamWith(t, fmt.Sprintf(stream, fmt.Sprintf(c.mask, c.value)))
		// The API and metrics listeners speak TCP, so a UDP hop range may cover their ports.
		if reason := internalDialTarget(outbound, false, []string{"62789"}); (reason != "") != c.refused {
			t.Errorf("%s with %s: reason = %q, want refused = %v", c.mask, c.value, reason, c.refused)
		}
		if reason := internalDialTarget(outbound, true, []string{"62789"}); reason != "" {
			t.Errorf("%s with %s and allowPrivate: refused: %s", c.mask, c.value, reason)
		}
	}
}
