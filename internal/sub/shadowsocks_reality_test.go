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

func TestShadowsocksRealityHostOverrides(t *testing.T) {
	const stream = `{"network":"tcp","security":"reality","realitySettings":{"serverNames":["example.com"],"privateKey":"server-private","shortIds":["abcd1234"],"settings":{"publicKey":"client-public","fingerprint":"chrome","spiderX":"/seed"}},"externalProxy":[{"forceTls":"same","dest":"same.example","port":443},{"forceTls":"none","dest":"none.example","port":443},{"forceTls":"tls","dest":"tls.example","port":443}]}`
	inbound := &model.Inbound{
		Id: 1, Listen: "203.0.113.1", Port: 8443, Protocol: model.Shadowsocks,
		Settings:       `{"method":"aes-256-gcm","password":"server-pass"}`,
		StreamSettings: stream,
	}
	client := model.Client{Email: "user@example.com", Password: "client-pass"}

	jsonSvc := NewSubJsonService("", "", "", "", nil)
	outbounds := jsonSvc.getConfig(&SubService{}, inbound, client, "")
	if len(outbounds) != 1 {
		t.Fatalf("JSON host overrides = %d configs, want one verified REALITY endpoint; stream=%#v", len(outbounds), jsonSvc.streamData(inbound.StreamSettings, client.Password))
	}
	var config struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}
	if err := json.Unmarshal(outbounds[0], &config); err != nil {
		t.Fatal(err)
	}
	var outbound struct {
		Settings struct {
			Servers []struct {
				Server string `json:"address"`
			} `json:"servers"`
		} `json:"settings"`
		StreamSettings struct {
			Security string `json:"security"`
		} `json:"streamSettings"`
	}
	if err := json.Unmarshal(config.Outbounds[0], &outbound); err != nil {
		t.Fatal(err)
	}
	if outbound.Settings.Servers[0].Server != "same.example" || outbound.StreamSettings.Security != "reality" {
		t.Fatalf("unexpected JSON override outbound: %s", outbounds[0])
	}

	clashSvc := &SubClashService{}
	if proxies := clashSvc.getProxies(&SubService{}, inbound, client, ""); len(proxies) != 0 {
		t.Fatalf("Clash exposed %d Shadowsocks REALITY proxies, want none", len(proxies))
	}

	plain := *inbound
	plain.StreamSettings = `{"network":"tcp","security":"none","externalProxy":[{"forceTls":"same","dest":"same.example","port":443},{"forceTls":"none","dest":"none.example","port":443},{"forceTls":"tls","dest":"tls.example","port":443}]}`
	// The TLS endpoint has no mihomo form: its ss proxy knows TLS only inside a plugin.
	if proxies := clashSvc.getProxies(&SubService{}, &plain, client, ""); len(proxies) != 2 {
		t.Fatalf("plain Shadowsocks host overrides = %d proxies, want 2", len(proxies))
	}
}

func TestShadowsocksRealityCanonicalExportContract(t *testing.T) {
	const (
		sentinel  = "server-only-sentinel"
		canonical = `{"network":"tcp","security":"reality","realitySettings":{"dest":"` + sentinel + `:443","privateKey":"` + sentinel + `","serverNames":["example.com"],"shortIds":["abcd1234"],"settings":{"publicKey":"client-public","fingerprint":"chrome","spiderX":"/seed","mldsa65Verify":"mldsa-verify"}}}`
	)
	cases := []struct {
		name, stream string
		protected    bool
	}{
		{"canonical", canonical, true},
		{"security value case", strings.Replace(canonical, `"security":"reality"`, `"security":"REALITY"`, 1), false},
		{"security key case", strings.Replace(canonical, `"security"`, `"Security"`, 1), false},
		{"reality key case", strings.Replace(canonical, `"realitySettings"`, `"RealitySettings"`, 1), false},
		{"missing reality block", `{"network":"tcp","security":"reality"}`, false},
		{"duplicate reality block", `{"network":"tcp","security":"reality","realitySettings":{"settings":{"publicKey":"client-public"}},"RealitySettings":{"privateKey":"` + sentinel + `"}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inbound := &model.Inbound{
				Id: 1, Listen: "203.0.113.1", Port: 8443, Protocol: model.Shadowsocks,
				Settings:       `{"method":"aes-256-gcm","password":"server-pass","clients":[{"email":"user@example.com","password":"client-pass"}]}`,
				StreamSettings: tc.stream,
			}
			client := model.Client{Email: "user@example.com", Password: "client-pass"}
			jsonSvc := NewSubJsonService("", "", "", "", nil)
			outbounds := jsonSvc.getConfig(&SubService{}, inbound, client, "203.0.113.1")
			link := (&SubService{}).genShadowsocksLink(inbound, "user@example.com")
			proxies := (&SubClashService{}).getProxies(&SubService{}, inbound, client, "203.0.113.1")

			if link != "" {
				t.Fatalf("protected Shadowsocks link = %q, want omitted", link)
			}
			if len(proxies) != 0 {
				t.Fatalf("Clash exposed %d protected proxies", len(proxies))
			}
			if !tc.protected {
				if len(outbounds) != 0 {
					t.Fatalf("noncanonical protected config produced %d JSON outbounds", len(outbounds))
				}
				return
			}
			if len(outbounds) != 1 {
				t.Fatalf("canonical protected config produced %d JSON outbounds, want one", len(outbounds))
			}
			raw := string(outbounds[0])
			if strings.Contains(raw, sentinel) || strings.Contains(raw, "privateKey") {
				t.Fatalf("canonical JSON leaked server-only REALITY fields: %s", raw)
			}
			if !strings.Contains(raw, "client-public") || !strings.Contains(raw, "reality") {
				t.Fatalf("canonical JSON lost client REALITY fields: %s", raw)
			}
		})
	}
}

func TestShadowsocksRealityAmbiguousStreamOmitsAllExports(t *testing.T) {
	cases := map[string]string{
		"duplicate security":       `{"network":"tcp","security":"none","security":"reality","realitySettings":{"settings":{}}}`,
		"duplicate security alias": `{"network":"tcp","Security":"reality","security":"none","realitySettings":{"settings":{}}}`,
		"unicode security field":   `{"network":"tcp","ſecurity":"reality","realitySettings":{"settings":{}}}`,
	}
	for name, stream := range cases {
		t.Run(name, func(t *testing.T) {
			inbound := &model.Inbound{
				Id: 1, Listen: "203.0.113.1", Port: 8443, Protocol: model.Shadowsocks,
				Settings:       `{"method":"aes-256-gcm","password":"server-pass","clients":[{"email":"user@example.com","password":"client-pass"}]}`,
				StreamSettings: stream,
			}
			client := model.Client{Email: "user@example.com", Password: "client-pass"}
			if link := (&SubService{}).genShadowsocksLink(inbound, "user@example.com"); link != "" {
				t.Fatalf("ambiguous stream emitted a URI: %q", link)
			}
			if outbounds := NewSubJsonService("", "", "", "", nil).getConfig(&SubService{}, inbound, client, "203.0.113.1"); len(outbounds) != 0 {
				t.Fatalf("ambiguous stream emitted %d JSON outbounds", len(outbounds))
			}
			if proxies := (&SubClashService{}).getProxies(&SubService{}, inbound, client, "203.0.113.1"); len(proxies) != 0 {
				t.Fatalf("ambiguous stream emitted %d Clash proxies", len(proxies))
			}
		})
	}
}

func TestShadowsocksRealityInactiveSettingsKeepOrdinaryExports(t *testing.T) {
	const sentinel = "server-only-sentinel"
	inbound := &model.Inbound{
		Id: 1, Listen: "203.0.113.1", Port: 8443, Protocol: model.Shadowsocks,
		Settings: `{"method":"aes-256-gcm","password":"server-pass","clients":[{"email":"user@example.com","password":"client-pass"}]}`,
		StreamSettings: `{"network":"tcp","security":"none",` +
			`"realitySettings":{"privateKey":"` + sentinel + `","dest":"` + sentinel + `:443"},` +
			`"RealitySettingſ":{"privateKey":"` + sentinel + `-alias"}}`,
	}
	client := model.Client{Email: "user@example.com", Password: "client-pass"}
	if link := (&SubService{}).genShadowsocksLink(inbound, "user@example.com"); link == "" {
		t.Fatal("ordinary Shadowsocks lost its share link because an inactive REALITY block remained")
	}
	outbounds := NewSubJsonService("", "", "", "", nil).getConfig(&SubService{}, inbound, client, "203.0.113.1")
	if len(outbounds) != 1 {
		t.Fatalf("ordinary Shadowsocks produced %d JSON outbounds, want one", len(outbounds))
	}
	raw := string(outbounds[0])
	if strings.Contains(raw, sentinel) || strings.Contains(strings.ToLower(raw), "realitysettings") {
		t.Fatalf("ordinary JSON kept inactive REALITY server fields: %s", raw)
	}
	if proxies := (&SubClashService{}).getProxies(&SubService{}, inbound, client, "203.0.113.1"); len(proxies) != 1 {
		t.Fatalf("ordinary Shadowsocks produced %d Clash proxies, want one", len(proxies))
	}
}

func TestShadowsocksRealityExportRejectsUnsafeConfig(t *testing.T) {
	inbound := &model.Inbound{
		Id: 1, Listen: "203.0.113.1", Port: 8443, Protocol: model.Shadowsocks,
		Settings:       `{"method":"aes-256-gcm","password":"server-pass","network":"tcp,udp"}`,
		StreamSettings: `{"network":"tcp","security":"reality","realitySettings":{"publicKey":"client-public","serverName":"example.com"}}`,
	}
	client := model.Client{Email: "user@example.com", Password: "client-pass"}
	if outbounds := NewSubJsonService("", "", "", "", nil).getConfig(&SubService{}, inbound, client, "127.0.0.1"); len(outbounds) != 0 {
		t.Fatalf("unsafe SS REALITY produced %d JSON configs", len(outbounds))
	}
	if proxies := (&SubClashService{}).getProxies(&SubService{}, inbound, client, "127.0.0.1"); len(proxies) != 0 {
		t.Fatalf("unsafe SS REALITY produced %d Clash proxies", len(proxies))
	}
}
