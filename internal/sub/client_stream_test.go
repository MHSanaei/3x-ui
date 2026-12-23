package sub

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// jsonSubStream returns the streamSettings the JSON subscription hands out for the
// inbound's first endpoint, plus the whole rendered config.
func jsonSubStream(t *testing.T, inbound *model.Inbound, client model.Client) (map[string]any, string) {
	t.Helper()
	configs := NewSubJsonService("", "", "", "", nil).getConfig(&SubService{}, inbound, client, "203.0.113.1")
	if len(configs) == 0 {
		t.Fatal("no JSON config for the inbound")
	}
	var parsed struct {
		Outbounds []struct {
			StreamSettings map[string]any `json:"streamSettings"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal(configs[0], &parsed); err != nil || len(parsed.Outbounds) == 0 {
		t.Fatalf("config is not usable: %v\n%s", err, configs[0])
	}
	return parsed.Outbounds[0].StreamSettings, string(configs[0])
}

// An inbound saved through the API keeps the blocks of a security or transport it no longer
// uses, and xray-core reads names in any case; neither may carry server keys to a client.
func TestJSONClientStreamHoldsOnlyTheActiveBlocks(t *testing.T) {
	const (
		serverTLS = `{"serverName":"tls.example.test","alpn":["h2"],"echServerKeys":"SERVER-ONLY",
			"certificates":[{"certificate":["SERVER-ONLY"],"key":["SERVER-ONLY"]}],"settings":{"fingerprint":"chrome"}}`
		serverReality = `{"privateKey":"SERVER-ONLY","mldsa65Seed":"SERVER-ONLY","target":"SERVER-ONLY:443",
			"serverNames":["r.example.test"],"shortIds":["ab12"],"settings":{"publicKey":"pub","fingerprint":"chrome","spiderX":"/x"}}`
		serverXdrive   = `{"service":"s3","remoteFolder":"SERVER-ONLY","secrets":["SERVER-ONLY"]}`
		serverHysteria = `{"version":2,"auth":"SERVER-ONLY","masquerade":{"type":"file","dir":"SERVER-ONLY"}}`
	)
	clientTLS := map[string]any{"serverName": "tls.example.test", "alpn": []any{"h2"}, "fingerprint": "chrome"}
	client := model.Client{
		Email: "user", ID: "11111111-2222-4333-8444-555555555555", Password: "pw", Auth: "client-auth",
	}

	cases := []struct {
		name     string
		protocol model.Protocol
		settings string
		stream   string
		want     map[string]any
	}{
		{
			name:     "blocks of an unused security and transport",
			protocol: model.VLESS,
			stream: `{"network":"xhttp","security":"none","tlsSettings":` + serverTLS + `,"realitySettings":` + serverReality + `,
				"xdriveSettings":` + serverXdrive + `,"hysteriaSettings":` + serverHysteria + `,"sockopt":{"mark":255},
				"xhttpSettings":{"path":"/x","downloadSettings":{"address":"dl.example.test","port":443}},
				"finalmask":{"tcp":[{"type":"sudoku","settings":{"password":"shared"}}]}}`,
			want: map[string]any{
				"network": "xhttp", "security": "none",
				"xhttpSettings": map[string]any{
					"path": "/x", "downloadSettings": map[string]any{"address": "dl.example.test", "port": float64(443)},
				},
				"finalmask": map[string]any{"tcp": []any{map[string]any{"type": "sudoku", "settings": map[string]any{"password": "shared"}}}},
			},
		},
		{
			name:     "shadowsocks with a leftover certificate",
			protocol: model.Shadowsocks,
			settings: `{"method":"aes-256-gcm","password":"server"}`,
			stream:   `{"network":"tcp","security":"none","tlsSettings":` + serverTLS + `,"tcpSettings":{"header":{"type":"none"}}}`,
			want: map[string]any{
				"network": "tcp", "security": "none", "tcpSettings": map[string]any{"header": map[string]any{"type": "none"}},
			},
		},
		{
			name:     "security value in upper case",
			protocol: model.Trojan,
			stream:   `{"network":"tcp","security":"TLS","tlsSettings":` + serverTLS + `,"realitySettings":` + serverReality + `,"tcpSettings":{}}`,
			want: map[string]any{
				"network": "tcp", "security": "tls", "tlsSettings": clientTLS, "tcpSettings": map[string]any{},
			},
		},
		{
			name:     "block and network names in another case",
			protocol: model.VMESS,
			stream: `{"Network":"WebSocket","Security":"tls","TLSSettings":` + serverTLS + `,
				"WsSettings":{"path":"/ws","acceptProxyProtocol":true}}`,
			want: map[string]any{
				"network": "ws", "security": "tls", "tlsSettings": clientTLS, "wsSettings": map[string]any{"path": "/ws"},
			},
		},
		{
			name:     "method and the newer block names win",
			protocol: model.VLESS,
			stream: `{"method":"raw","network":"xdrive","xdriveSettings":` + serverXdrive + `,
				"tcpSettings":{"header":{"type":"http"}},"rawSettings":{"header":{"type":"none"}}}`,
			want: map[string]any{"network": "tcp", "tcpSettings": map[string]any{"header": map[string]any{"type": "none"}}},
		},
		{
			name:     "another protocol over the hysteria transport",
			protocol: model.VLESS,
			stream: `{"network":"hysteria","security":"none",
				"hysteriaSettings":{"version":2,"auth":"shared","udpIdleTimeout":60,"masquerade":{"type":"file","dir":"SERVER-ONLY"}}}`,
			want: map[string]any{
				"network": "hysteria", "security": "none",
				"hysteriaSettings": map[string]any{"version": float64(2), "auth": "shared"},
			},
		},
		{
			name:     "hysteria listener settings",
			protocol: model.Hysteria,
			settings: `{"version":2}`,
			stream: `{"network":"hysteria","security":"tls","tlsSettings":` + serverTLS + `,"realitySettings":` + serverReality + `,
				"hysteriaSettings":{"version":2,"auth":"SERVER-ONLY","udpIdleTimeout":60,
					"masquerade":{"type":"proxy","url":"http://SERVER-ONLY"}}}`,
			want: map[string]any{
				"network": "hysteria", "security": "tls", "tlsSettings": clientTLS,
				"hysteriaSettings": map[string]any{"version": float64(2), "auth": "client-auth"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := tc.settings
			if settings == "" {
				settings = `{"encryption":"none","decryption":"none"}`
			}
			inbound := &model.Inbound{
				Listen: "203.0.113.1", Port: 443, Protocol: tc.protocol, Remark: "r", Settings: settings, StreamSettings: tc.stream,
			}
			got, config := jsonSubStream(t, inbound, client)
			if strings.Contains(config, "SERVER-ONLY") {
				t.Error("the client config carries server-only values")
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("streamSettings = %v\nwant %v", got, tc.want)
			}
		})
	}
}

// An XDRIVE client opens the shared storage itself, so it needs the whole active block.
func TestJSONClientStreamKeepsActiveXdriveStorage(t *testing.T) {
	inbound := &model.Inbound{
		Listen: "203.0.113.1", Port: 443, Protocol: model.VLESS, Remark: "r",
		Settings: `{"encryption":"` + testMlkemEncryption + `","decryption":"x"}`,
		StreamSettings: `{"network":"XDRIVE","security":"none",
			"xdriveSettings":{"service":"s3","remoteFolder":"bucket","secrets":["id","secret"]}}`,
	}
	got, _ := jsonSubStream(t, inbound, model.Client{Email: "user", ID: "11111111-2222-4333-8444-555555555555"})
	want := map[string]any{
		"network": "xdrive", "security": "none",
		"xdriveSettings": map[string]any{"service": "s3", "remoteFolder": "bucket", "secrets": []any{"id", "secret"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("streamSettings = %v, want %v", got, want)
	}
}
