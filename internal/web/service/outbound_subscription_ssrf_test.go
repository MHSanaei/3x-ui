package service

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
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
