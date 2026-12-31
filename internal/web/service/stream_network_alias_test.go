package service

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// TestCanonicalizeStreamNetworkKey covers xray-core v26.7.11's "method" alias
// for streamSettings "network": a config keyed on "method" (from an imported
// or API-authored inbound) must be folded back to the panel-canonical
// "network" key that every downstream reader — link generation, port-conflict
// detection, flow eligibility — depends on.
func TestCanonicalizeStreamNetworkKey(t *testing.T) {
	tests := []struct {
		name        string
		in          string
		wantNetwork string
		wantMethod  bool
	}{
		{
			name:        "method alias becomes network",
			in:          `{"method": "ws", "security": "tls"}`,
			wantNetwork: "ws",
		},
		{
			name:        "method wins when both present",
			in:          `{"method": "grpc", "network": "tcp"}`,
			wantNetwork: "grpc",
		},
		{
			name:        "plain network untouched",
			in:          `{"network": "tcp"}`,
			wantNetwork: "tcp",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := canonicalizeStreamNetworkKey(tc.in)
			var stream map[string]any
			if err := json.Unmarshal([]byte(got), &stream); err != nil {
				t.Fatalf("result is not valid JSON: %v", err)
			}
			if stream["network"] != tc.wantNetwork {
				t.Fatalf("network = %v, want %q", stream["network"], tc.wantNetwork)
			}
			if _, hasMethod := stream["method"]; hasMethod {
				t.Fatalf("method key must be removed, got %s", got)
			}
		})
	}
}

func TestCanonicalizeStreamNetworkKey_EmptyPassthrough(t *testing.T) {
	if got := canonicalizeStreamNetworkKey(""); got != "" {
		t.Fatalf("empty stream must round-trip, got %q", got)
	}
}

// Every panel reader looks for the panel's own transport names, so the core's other spellings of
// them have to be gone from a stored stream, the one nested in XHTTP's download included.
func TestCanonicalizeStreamNetworkKey_TransportNames(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"raw": {
			`{"network":"raw","rawSettings":{"acceptProxyProtocol":true}}`,
			`{"network":"tcp","tcpSettings":{"acceptProxyProtocol":true}}`,
		},
		"rawSettings beats tcpSettings": {
			`{"network":"tcp","rawSettings":{"acceptProxyProtocol":true},"tcpSettings":{}}`,
			`{"network":"tcp","tcpSettings":{"acceptProxyProtocol":true}}`,
		},
		"null rawSettings is absent": {
			`{"network":"tcp","rawSettings":null,"tcpSettings":{"acceptProxyProtocol":true}}`,
			`{"network":"tcp","tcpSettings":{"acceptProxyProtocol":true}}`,
		},
		"splithttp": {
			`{"method":"splithttp","splithttpSettings":{"path":"/a"}}`,
			`{"network":"xhttp","xhttpSettings":{"path":"/a"}}`,
		},
		"xhttpSettings beats splithttpSettings": {
			`{"network":"xhttp","xhttpSettings":{"path":"/a"},"splithttpSettings":{"path":"/b"}}`,
			`{"network":"xhttp","xhttpSettings":{"path":"/a"}}`,
		},
		"mkcp":                        {`{"network":"mkcp","kcpSettings":{"mtu":1350}}`, `{"network":"kcp","kcpSettings":{"mtu":1350}}`},
		"websocket":                   {`{"network":"WebSocket","wsSettings":{"path":"/w"}}`, `{"network":"ws","wsSettings":{"path":"/w"}}`},
		"security in any letter case": {`{"network":"tcp","security":"TLS"}`, `{"network":"tcp","security":"tls"}`},
		"blank security is none":      {`{"network":"tcp","security":""}`, `{"network":"tcp","security":"none"}`},
		"alpn in one string": {
			`{"network":"tcp","tlsSettings":{"alpn":"h2,http/1.1"}}`,
			`{"network":"tcp","tlsSettings":{"alpn":["h2","http/1.1"]}}`,
		},
		"raw settings without a transport name": {
			`{"rawSettings":{"acceptProxyProtocol":true}}`,
			`{"network":"tcp","tcpSettings":{"acceptProxyProtocol":true}}`,
		},
		"no transport at all": {`{"sockopt":{"tproxy":"tproxy"}}`, `{"sockopt":{"tproxy":"tproxy"}}`},
		"http header lists in one string": {
			`{"network":"tcp","tcpSettings":{"header":{"type":"HTTP","request":{"path":"/a,/b","headers":{"Host":["a.test"],"Pragma":"no-cache"}},"response":{"headers":{"Pragma":"no-cache"}}}}}`,
			`{"network":"tcp","tcpSettings":{"header":{"type":"http","request":{"path":["/a","/b"],"headers":{"Host":["a.test"],"Pragma":["no-cache"]}},"response":{"headers":{"Pragma":["no-cache"]}}}}}`,
		},
		"download stream": {
			`{"network":"xhttp","xhttpSettings":{"downloadSettings":{"network":"splithttp","splithttpSettings":{"path":"/d"}}}}`,
			`{"network":"xhttp","xhttpSettings":{"downloadSettings":{"network":"xhttp","xhttpSettings":{"path":"/d"}}}}`,
		},
		"download stream in extra": {
			`{"network":"xhttp","xhttpSettings":{"extra":{"downloadSettings":{"network":"splithttp"}}}}`,
			`{"network":"xhttp","xhttpSettings":{"extra":{"downloadSettings":{"network":"xhttp"}}}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got, want any
			if err := json.Unmarshal([]byte(canonicalizeStreamNetworkKey(tc.in)), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %v\nwant %v", got, want)
			}
		})
	}
}

// The core runs a stream that names no transport over RAW. Links, the form and the PROXY protocol
// check all look the transport up by name.
func TestNormalizeStreamSettings_NamesTheDefaultTransport(t *testing.T) {
	for name, tc := range map[string]struct {
		protocol model.Protocol
		stream   string
		want     any
	}{
		"vless":        {model.VLESS, `{"security":"tls","tlsSettings":{}}`, "tcp"},
		"null network": {model.Trojan, `{"network":null,"security":"none"}`, "tcp"},
		"named":        {model.VMESS, `{"network":"ws"}`, "ws"},
		"tunnel":       {model.Tunnel, `{"sockopt":{"tproxy":"tproxy"}}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			inbound := &model.Inbound{Protocol: tc.protocol, StreamSettings: tc.stream}
			(&InboundService{}).normalizeStreamSettings(inbound)
			var stream map[string]any
			if err := json.Unmarshal([]byte(inbound.StreamSettings), &stream); err != nil {
				t.Fatal(err)
			}
			if stream["network"] != tc.want {
				t.Fatalf("network = %v, want %v in %s", stream["network"], tc.want, inbound.StreamSettings)
			}
		})
	}

	for _, stream := range []string{"", "{}", "null"} {
		inbound := &model.Inbound{Protocol: model.VLESS, StreamSettings: stream}
		(&InboundService{}).normalizeStreamSettings(inbound)
		if inbound.StreamSettings != stream {
			t.Fatalf("stream %q became %q", stream, inbound.StreamSettings)
		}
	}
}
