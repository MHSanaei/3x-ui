package outbound

import (
	"net"
	"reflect"
	"strings"
	"testing"
)

// A MASQUE outbound names its server flat in settings, like hysteria; without it the
// outbound test has no endpoint to resolve and reports the outbound unreachable.
func TestExtractOutboundEndpointsMasque(t *testing.T) {
	got := extractOutboundEndpoints(map[string]any{
		"protocol": "masque",
		"settings": map[string]any{"address": "masque.example.com", "port": float64(8443)},
	})
	if want := []string{"masque.example.com:8443"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("extractOutboundEndpoints() = %v, want %v", got, want)
	}
}

func endpointOutbound(tag, protocol, host string, port int) map[string]any {
	return map[string]any{"tag": tag, "protocol": protocol, "settings": map[string]any{"address": host, "port": port}}
}

func TestOutboundEndpointsIPv6DialAddresses(t *testing.T) {
	tests := []struct {
		protocol string
		host     string
		wantHost string
	}{
		{"vless", "2001:3040:1:100::301:2020", "2001:3040:1:100::301:2020"},
		{"vless", "[2001:3040:1:100::301:2020]", "2001:3040:1:100::301:2020"},
		{"vmess", "::1", "::1"},
		{"trojan", "[::1]", "::1"},
		{"shadowsocks", "192.0.2.1", "192.0.2.1"},
		{"socks", "proxy.example.com", "proxy.example.com"},
		{"http", "::1", "::1"},
		{"hysteria", "::1", "::1"},
		{"masque", "[::1]", "::1"},
		{"vless", "fe80::1%eth0", "fe80::1%eth0"},
		{"vless", "[fe80::1%eth0]", "fe80::1%eth0"},
	}
	for _, tt := range tests {
		t.Run(tt.protocol+"/"+tt.host, func(t *testing.T) {
			ob := endpointOutbound("probe", tt.protocol, tt.host, 8443)
			endpoints := extractOutboundEndpoints(ob)
			if len(endpoints) != 1 {
				t.Fatalf("endpoints = %v, want one dial address", endpoints)
			}
			gotHost, gotPort, err := net.SplitHostPort(endpoints[0])
			if err != nil {
				t.Fatalf("endpoint %q cannot be dialed: %v", endpoints[0], err)
			}
			if gotHost != tt.wantHost || gotPort != "8443" {
				t.Fatalf("dial target = (%q, %q), want (%q, 8443)", gotHost, gotPort, tt.wantHost)
			}
		})
	}
}

func TestOutboundTCPIPv6ReachesListener(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	for _, protocol := range []string{"vless", "vmess", "socks"} {
		t.Run(protocol, func(t *testing.T) {
			items := []any{
				endpointOutbound("raw", protocol, "::1", port),
				endpointOutbound("bracketed", protocol, "[::1]", port),
			}
			svc := &OutboundService{}
			for _, ob := range items {
				t.Run(ob.(map[string]any)["tag"].(string), func(t *testing.T) {
					r, err := svc.TestOutbound(mustJSON(t, ob), "", "", "tcp", nil)
					if err != nil {
						t.Fatal(err)
					}
					assertTCPListenerResult(t, r, listener.Addr().String())
				})
			}
			t.Run("batch", func(t *testing.T) {
				results, err := svc.TestOutbounds(mustJSON(t, items), "", "", "tcp", nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(results) != 2 || results[0].Tag != "raw" || results[1].Tag != "bracketed" {
					t.Fatalf("batch results lost input ordering: %+v", results)
				}
				for _, r := range results {
					assertTCPListenerResult(t, r, listener.Addr().String())
				}
			})
		})
	}
}

func assertTCPListenerResult(t *testing.T, r *TestOutboundResult, address string) {
	t.Helper()
	if !r.Success || r.Error != "" || r.Mode != "tcp" || len(r.Endpoints) != 1 {
		t.Fatalf("TCP probe failed to reach %s: %+v", address, r)
	}
	endpoint := r.Endpoints[0]
	if !endpoint.Success || endpoint.Error != "" || endpoint.Address != address {
		t.Fatalf("endpoint = %+v, want successful dial to %s", endpoint, address)
	}
}

func TestOutboundTCPReportsRefusedIPv6Connection(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	for _, host := range []string{"::1", "[::1]"} {
		t.Run(host, func(t *testing.T) {
			ob := endpointOutbound("closed", "vless", host, port)
			r, err := (&OutboundService{}).TestOutbound(mustJSON(t, ob), "", "", "tcp", nil)
			if err != nil {
				t.Fatal(err)
			}
			if r.Success || len(r.Endpoints) != 1 || r.Endpoints[0].Success || r.Endpoints[0].Address != address || !strings.Contains(r.Error, "connectex:") && !strings.Contains(r.Error, "connection refused") {
				t.Fatalf("closed IPv6 listener did not produce a connection error: %+v", r)
			}
		})
	}
}
