package sub

import (
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Clash has no shadowsocks tcp/http header, so the inbound path drops the node
// (applyTransport returns false) and the external-link path must drop it too,
// instead of handing mihomo a proxy that connects with the wrong obfuscation.
func TestClashExternalShadowsocksMatchesInboundPath(t *testing.T) {
	const settings = `{"method":"aes-256-gcm","password":"inboundpw","clients":[{"password":"clientpw","email":"user"}]}`
	// base64("aes-256-gcm:clientpw") — the SIP002 userinfo of the links below.
	const userinfo = "YWVzLTI1Ni1nY206Y2xpZW50cHc"

	tests := []struct {
		name        string
		stream      string
		link        string
		wantDropped bool
	}{
		{
			name:   "plain tcp",
			stream: `{"network":"tcp","security":"none"}`,
			link:   "ss://" + userinfo + "@203.0.113.1:8443?type=tcp#ss",
		},
		{
			name:        "tcp http header",
			stream:      `{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"http","request":{"path":["/"],"headers":{"Host":["test"]}}}}}`,
			link:        "ss://" + userinfo + "@203.0.113.1:8443?type=tcp&headerType=http&host=test#ss",
			wantDropped: false,
		},
		{
			// simple-obfs always sends GET /, which a header without "/" refuses.
			name:        "tcp http header on another path",
			stream:      `{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"http","request":{"path":["/foo"],"headers":{"Host":["test"]}}}}}`,
			link:        "ss://" + userinfo + "@203.0.113.1:8443?type=tcp&headerType=http&host=test&path=%2Ffoo#ss",
			wantDropped: true,
		},
		{
			// mihomo's ss proxy knows TLS only inside a plugin and would dial in the clear.
			name:        "tls",
			stream:      `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"ss.sni"}}`,
			link:        "ss://" + userinfo + "@203.0.113.1:8443?type=tcp&security=tls&sni=ss.sni#ss",
			wantDropped: true,
		},
		{
			name:   "websocket",
			stream: `{"network":"ws","security":"tls","tlsSettings":{"serverName":"ss.sni"},"wsSettings":{"path":"/ws","host":"ss.sni"}}`,
			link:   "ss://" + userinfo + "@203.0.113.1:8443?type=ws&path=%2Fws&host=ss.sni&security=tls&sni=ss.sni#ss",
		},
	}

	svc := NewSubClashService(false, "", false, &SubService{})
	client := model.Client{Password: "clientpw", Email: "user"}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inbound := &model.Inbound{
				Listen:         "203.0.113.1",
				Port:           8443,
				Protocol:       model.Shadowsocks,
				Remark:         "ss",
				Settings:       settings,
				StreamSettings: tc.stream,
			}

			fromInbound := svc.buildProxy(svc.SubService, inbound, client, svc.streamData(tc.stream), nil)
			fromLink := svc.clashProxyFromExternal(tc.link, "external")

			if tc.wantDropped {
				if fromInbound != nil || fromLink != nil {
					t.Fatalf("not representable in clash, want both dropped: inbound %#v, link %#v", fromInbound, fromLink)
				}
				return
			}
			if fromInbound == nil || fromLink == nil {
				t.Fatalf("want a proxy from both paths: inbound %#v, link %#v", fromInbound, fromLink)
			}
			delete(fromInbound, "name")
			delete(fromLink, "name")
			if !reflect.DeepEqual(fromInbound, fromLink) {
				t.Fatalf("inbound %#v != link %#v", fromInbound, fromLink)
			}
		})
	}
}

// xray-core falls back to "/" only for an empty path list, so an explicit "" entry
// is a path of its own; a string splits on commas like its StringList.
func TestTCPHeaderAcceptsRootPath(t *testing.T) {
	tests := []struct {
		name string
		path any
		want bool
	}{
		{"missing", nil, true},
		{"empty []any", []any{}, true},
		{"empty []string", []string{}, true},
		{"root []any", []any{"/"}, true},
		{"root []string", []string{"/"}, true},
		{"other path", []any{"/foo"}, false},
		{"mixed paths", []string{"/foo", "/"}, true},
		{"explicit empty []any", []any{""}, false},
		{"explicit empty []string", []string{""}, false},
		{"scalar empty", "", false},
		{"scalar root", "/", true},
		{"scalar comma-separated", "/foo,/", true},
		{"scalar other", "/foo,/bar", false},
		{"non-string element", []any{"/", 1}, false},
		{"unsupported shape", 1, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := map[string]any{}
			if tc.path != nil {
				request["path"] = tc.path
			}
			if got := tcpHeaderAcceptsRootPath(map[string]any{"request": request}); got != tc.want {
				t.Fatalf("tcpHeaderAcceptsRootPath(%#v) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}
