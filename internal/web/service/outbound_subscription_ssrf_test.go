package service

import (
	"context"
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
	}
	for _, host := range allowed {
		if namesInternalHost(host) {
			t.Errorf("namesInternalHost(%q) = true, want false", host)
		}
	}
}
