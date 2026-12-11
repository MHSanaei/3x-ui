package sub

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestShadowsocksRealityJSONOutbound(t *testing.T) {
	const stream = `{"network":"tcp","security":"reality","realitySettings":{"privateKey":"server-private","serverNames":["example.com"],"shortIds":["abcd1234"],"settings":{"publicKey":"client-public","fingerprint":"chrome","spiderX":"/seed","mldsa65Verify":"mldsa-verify"}}}`
	cases := []struct {
		name, method, inboundPassword, clientPassword, wantPassword string
	}{
		{"legacy", "aes-256-gcm", "server-pass", "client-pass", "client-pass"},
		{"ss2022", "2022-blake3-aes-256-gcm", "server-key", "client-key", "server-key:client-key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inbound := &model.Inbound{
				Listen: "203.0.113.1", Port: 8443, Protocol: model.Shadowsocks,
				Settings:       `{"method":"` + tc.method + `","password":"` + tc.inboundPassword + `"}`,
				StreamSettings: stream,
			}
			svc := NewSubJsonService("", "", "", "", nil)
			streamJSON, err := json.Marshal(svc.streamData(stream, tc.clientPassword))
			if err != nil {
				t.Fatal(err)
			}
			raw := svc.genServer(&SubService{}, inbound, streamJSON, model.Client{Email: "user@example.com", Password: tc.clientPassword}, "")
			var outbound struct {
				Protocol string `json:"protocol"`
				Settings struct {
					Servers []struct {
						Method   string `json:"method"`
						Password string `json:"password"`
					} `json:"servers"`
				} `json:"settings"`
				StreamSettings struct {
					Security        string         `json:"security"`
					RealitySettings map[string]any `json:"realitySettings"`
				} `json:"streamSettings"`
			}
			if err := json.Unmarshal(raw, &outbound); err != nil {
				t.Fatalf("outbound json: %v\n%s", err, raw)
			}
			if outbound.Protocol != "shadowsocks" || len(outbound.Settings.Servers) != 1 {
				t.Fatalf("unexpected outbound: %s", raw)
			}
			server := outbound.Settings.Servers[0]
			if server.Method != tc.method || server.Password != tc.wantPassword {
				t.Fatalf("server method/password = %q/%q, want %q/%q", server.Method, server.Password, tc.method, tc.wantPassword)
			}
			if outbound.StreamSettings.Security != "reality" {
				t.Fatalf("security = %q, want reality", outbound.StreamSettings.Security)
			}
			reality := outbound.StreamSettings.RealitySettings
			if reality["publicKey"] != "client-public" || reality["serverName"] != "example.com" || reality["shortId"] != "abcd1234" || reality["fingerprint"] != "chrome" || reality["mldsa65Verify"] != "mldsa-verify" {
				t.Fatalf("client reality data = %#v", reality)
			}
			if strings.Contains(string(raw), "server-private") || strings.Contains(string(raw), "privateKey") {
				t.Fatalf("outbound leaked the server private key: %s", raw)
			}
		})
	}
}

func TestShadowsocksRealityURIAndClashAreOmitted(t *testing.T) {
	inbound := &model.Inbound{
		Id: 1, Listen: "203.0.113.1", Port: 8443, Protocol: model.Shadowsocks,
		Settings:       `{"method":"aes-256-gcm","password":"server-pass","clients":[{"email":"user@example.com","password":"client-pass"}]}`,
		StreamSettings: `{"network":"tcp","security":"reality","realitySettings":{"publicKey":"client-public","shortName":"example.com"}}`,
	}
	if got := (&SubService{}).genShadowsocksLink(inbound, "user@example.com"); got != "" {
		t.Fatalf("unsupported ss REALITY URI must be omitted, got %q", got)
	}
	proxy := map[string]any{"type": "ss"}
	if (&SubClashService{}).applySecurity(proxy, "reality", map[string]any{"realitySettings": map[string]any{"publicKey": "p"}}) {
		t.Fatal("Shadowsocks REALITY must be omitted from Clash")
	}
}
