package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/util/netproxy"
)

// A probe that lost its rule leaves by the core's first outbound, "direct", which reaches the server that
// "blocked" keeps it from.
func TestNodeProbesAtOnceKeepTheirOutbound(t *testing.T) {
	process, apiPort := startNodeBridgeTestXray(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "reached")
	}))
	defer server.Close()
	reaches := func(bridge *outboundBridge) bool {
		t.Helper()
		client, err := netproxy.NewHTTPClient(bridge.proxyURL, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer client.CloseIdleConnections()
		resp, err := client.Get(server.URL)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body) == "reached"
	}
	open := func(tag string) *outboundBridge {
		t.Helper()
		bridge := openOutboundBridge(1, tag)
		if bridge == nil {
			t.Fatal("bridge was not built")
		}
		return bridge
	}

	blocked, direct := open("blocked"), open("direct")
	if reaches(blocked) || !reaches(direct) {
		t.Error("a second probe took the first one's rule away")
	}
	direct.close()
	if reaches(blocked) {
		t.Error("the end of one probe took the other one's rule away")
	}

	saved := balancerTestConfig{outbounds: allBalancerTestOutbounds, extraRule: true}.build(t, apiPort)
	saveDuringTest(t, process, saved)
	if reaches(blocked) {
		t.Error("a save during the probe took its rule away")
	}
	if got := liveRoute(t, process, 8888); got != "blocked" {
		t.Errorf("route for port 8888 saved during the probe = %q, want blocked", got)
	}
	blocked.close()
	if len(openBridges) != 0 {
		t.Errorf("%d bridges left behind", len(openBridges))
	}
	if got := liveRoute(t, process, 8888); got != "blocked" {
		t.Errorf("route for port 8888 after the probe = %q, want blocked", got)
	}
}
