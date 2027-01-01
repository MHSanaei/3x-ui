package sub

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Issue #5232: a vision flow set on a VLESS+XHTTP+REALITY (vlessenc) client
// must survive into subscription output, not just the inbound JSON.

const testMlkemEncryption = "mlkem768x25519plus.native.0rtt.dGVzdC1rZXk"

func TestVlessFlowAllowed(t *testing.T) {
	enc := map[string]any{"encryption": testMlkemEncryption}
	noEnc := map[string]any{"encryption": "none"}

	tests := []struct {
		name     string
		network  string
		security string
		settings map[string]any
		want     bool
	}{
		{"tcp tls", "tcp", "tls", noEnc, true},
		{"tcp reality", "tcp", "reality", noEnc, true},
		{"raw tls", "raw", "tls", noEnc, true},
		{"raw reality", "raw", "reality", noEnc, true},
		{"raw none", "raw", "none", noEnc, false},
		{"uppercase raw tls", "RAW", "tls", noEnc, true},
		{"uppercase tcp reality", "TCP", "reality", noEnc, true},
		{"tcp none", "tcp", "none", noEnc, false},
		{"tcp none vlessenc", "tcp", "none", enc, true},
		{"ws none vlessenc", "ws", "none", enc, true},
		{"xhttp none vlessenc", "xhttp", "none", enc, true},
		{"xhttp reality vlessenc (#5232)", "xhttp", "reality", enc, true},
		{"xhttp tls vlessenc", "xhttp", "tls", enc, true},
		{"xhttp reality no vlessenc", "xhttp", "reality", noEnc, false},
		{"ws tls", "ws", "tls", noEnc, false},
		{"xdrive vlessenc (xray-core #7182)", "xdrive", "none", enc, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := vlessFlowAllowed(tc.network, tc.security, tc.settings); got != tc.want {
				t.Fatalf("vlessFlowAllowed(%q, %q, %v) = %v, want %v", tc.network, tc.security, tc.settings, got, tc.want)
			}
		})
	}
}

func flowTestInbound(streamSettings, encryption string) *model.Inbound {
	return &model.Inbound{
		Listen:   "203.0.113.1",
		Port:     443,
		Protocol: model.VLESS,
		Remark:   "flowtest",
		Settings: `{"clients":[{"id":"11111111-2222-4333-8444-555555555555","email":"user","flow":"xtls-rprx-vision"}],` +
			`"decryption":"` + encryption + `","encryption":"` + encryption + `"}`,
		StreamSettings: streamSettings,
	}
}

const xhttpRealityStream = `{
	"network": "xhttp",
	"security": "reality",
	"xhttpSettings": {"path": "/", "mode": "auto"},
	"realitySettings": {
		"serverNames": ["example.com"],
		"shortIds": ["abcd"],
		"settings": {"publicKey": "pub", "fingerprint": "chrome"}
	}
}`

func TestGenVlessLink_FlowXhttpRealityVlessenc(t *testing.T) {
	s := &SubService{}
	link := s.genVlessLink(flowTestInbound(xhttpRealityStream, testMlkemEncryption), "user")
	if !strings.Contains(link, "flow=xtls-rprx-vision") {
		t.Fatalf("xhttp+reality+vlessenc link must carry the vision flow (#5232), got %q", link)
	}
}

func TestGenVlessLink_NoFlowXhttpRealityWithoutVlessenc(t *testing.T) {
	s := &SubService{}
	link := s.genVlessLink(flowTestInbound(xhttpRealityStream, "none"), "user")
	if strings.Contains(link, "flow=") {
		t.Fatalf("xhttp+reality without vlessenc must not carry a flow, got %q", link)
	}
}

func TestGenVlessLink_DisableFlowSuppressesFlow(t *testing.T) {
	s := &SubService{}
	ib := flowTestInbound(xhttpRealityStream, testMlkemEncryption)
	ib.DisableFlow = true
	link := s.genVlessLink(ib, "user")
	if strings.Contains(link, "flow=") {
		t.Fatalf("DisableFlow inbound must not carry a flow even when the transport is capable, got %q", link)
	}
}

func TestGenVlessLink_FlowTcpRealityStillWorks(t *testing.T) {
	stream := `{
		"network": "tcp",
		"security": "reality",
		"tcpSettings": {"header": {"type": "none"}},
		"realitySettings": {
			"serverNames": ["example.com"],
			"shortIds": ["abcd"],
			"settings": {"publicKey": "pub", "fingerprint": "chrome"}
		}
	}`
	s := &SubService{}
	link := s.genVlessLink(flowTestInbound(stream, "none"), "user")
	if !strings.Contains(link, "flow=xtls-rprx-vision") {
		t.Fatalf("tcp+reality link must keep the vision flow, got %q", link)
	}
}

func decodedLinkQuery(t *testing.T, link, wantScheme string) url.Values {
	t.Helper()
	if strings.TrimSpace(link) == "" {
		t.Fatalf("empty link, want a %s link", wantScheme)
	}
	u, err := url.Parse(link)
	if err != nil {
		t.Fatalf("parse link %q: %v", link, err)
	}
	if u.Scheme != wantScheme {
		t.Fatalf("link scheme = %q, want %q (link %q)", u.Scheme, wantScheme, link)
	}
	if u.Hostname() == "" {
		t.Fatalf("link %q has an empty hostname", link)
	}
	return u.Query()
}

func TestGenVlessLink_RawVisionFlow(t *testing.T) {
	rawTLS := `{"network":"raw","security":"tls","tlsSettings":{"serverName":"example.com"}}`
	rawReality := `{"network":"raw","security":"reality","realitySettings":{"serverNames":["example.com"],"shortIds":["abcd"],"settings":{"publicKey":"pub","fingerprint":"chrome"}}}`
	rawNone := `{"network":"raw","security":"none"}`
	rawUpperTLS := `{"network":"RAW","security":"tls","tlsSettings":{"serverName":"example.com"}}`
	for _, tc := range []struct {
		name, stream, encryption, wantFlow string
		disableFlow                        bool
	}{
		{"raw tls", rawTLS, "none", "xtls-rprx-vision", false},
		{"raw reality", rawReality, "none", "xtls-rprx-vision", false},
		{"uppercase raw tls", rawUpperTLS, "none", "xtls-rprx-vision", false},
		{"raw none", rawNone, "none", "", false},
		{"raw disableFlow", rawTLS, "none", "", true},
		{"raw none vlessenc", rawNone, testMlkemEncryption, "xtls-rprx-vision", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ib := flowTestInbound(tc.stream, tc.encryption)
			ib.DisableFlow = tc.disableFlow
			link := (&SubService{}).genVlessLink(ib, "user")
			if got := decodedLinkQuery(t, link, "vless").Get("flow"); got != tc.wantFlow {
				t.Fatalf("flow = %q, want %q (link %q)", got, tc.wantFlow, link)
			}
		})
	}
}

func TestGenTrojanLink_RawRealityDoesNotEmitUnsupportedFlow(t *testing.T) {
	stream := `{"network":"raw","security":"reality","realitySettings":{"serverNames":["example.com"],"shortIds":["abcd"],"settings":{"publicKey":"pub","fingerprint":"chrome"}}}`
	inbound := &model.Inbound{
		Listen: "203.0.113.1", Port: 443, Protocol: model.Trojan, Remark: "trojan",
		Settings:       `{"clients":[{"email":"user","password":"pw","flow":"xtls-rprx-vision"}]}`,
		StreamSettings: stream,
	}
	link := (&SubService{}).genTrojanLink(inbound, "user")
	if got := decodedLinkQuery(t, link, "trojan").Get("flow"); got != "" {
		t.Fatalf("Trojan REALITY must not emit flow, got %q (link %q)", got, link)
	}
}

func TestClashVlessRawVisionFlowAndRawSettingsPrecedence(t *testing.T) {
	inbound := &model.Inbound{
		Listen: "203.0.113.1", Port: 443, Protocol: model.VLESS,
		Settings: `{"clients":[],"encryption":"none","decryption":"none"}`,
		StreamSettings: `{"network":"raw","security":"tls","tlsSettings":{"serverName":"example.com"},
			"rawSettings":{"header":{"type":"none"}},
			"tcpSettings":{"header":{"type":"http","request":{"path":["/"]}}}}`,
	}
	client := model.Client{Email: "user", ID: "11111111-2222-4333-8444-555555555555", Flow: "xtls-rprx-vision"}
	proxies := (&SubClashService{}).getProxies(&SubService{}, inbound, client, "203.0.113.1")
	if len(proxies) != 1 {
		t.Fatalf("raw proxy count = %d, want 1", len(proxies))
	}
	if proxies[0]["network"] != "tcp" || proxies[0]["flow"] != "xtls-rprx-vision" {
		t.Fatalf("raw proxy = %#v, want network tcp and Vision flow", proxies[0])
	}

	unsupported := *inbound
	unsupported.StreamSettings = `{"network":"raw","security":"tls","tlsSettings":{"serverName":"example.com"},
		"rawSettings":{"header":{"type":"http","request":{"path":["/custom"]}}}}`
	if got := (&SubClashService{}).getProxies(&SubService{}, &unsupported, client, "203.0.113.1"); len(got) != 0 {
		t.Fatalf("unsupported raw http header produced %d proxies", len(got))
	}

	disabled := *inbound
	disabled.DisableFlow = true
	disabledProxies := (&SubClashService{}).getProxies(&SubService{}, &disabled, client, "203.0.113.1")
	if len(disabledProxies) != 1 || disabledProxies[0]["flow"] != nil {
		t.Fatalf("DisableFlow raw proxy = %#v, want no flow", disabledProxies)
	}
}

// The server drops a flow by the security of the inbound, so a host that puts TLS in front of a plain
// inbound cannot bring it back: Xray refuses a client that asks for a flow its account lacks.
func TestHostTLSBringsNoFlowToAPlainInbound(t *testing.T) {
	for _, tc := range []struct{ name, security, forceTls, want string }{
		{"host adds TLS", `"security":"none"`, "tls", ""},
		{"host keeps TLS", `"security":"tls","tlsSettings":{"serverName":"in.example.test"}`, "same", "xtls-rprx-vision"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := `{"network":"tcp",` + tc.security + `,"externalProxy":[{"dest":"cdn.example","port":443,"isHost":true,"forceTls":"` + tc.forceTls + `"}]}`
			inbound := func() *model.Inbound { return flowTestInbound(stream, "none") }
			client := model.Client{ID: "11111111-2222-4333-8444-555555555555", Email: "user", Flow: "xtls-rprx-vision"}

			got := map[string]string{}
			u, err := url.Parse((&SubService{}).genVlessLink(inbound(), "user"))
			if err != nil {
				t.Fatal(err)
			}
			got["raw"] = u.Query().Get("flow")
			configs := NewSubJsonService("", "", "", "", nil).getConfig(&SubService{}, inbound(), client, "sub.example.test")
			if len(configs) != 1 {
				t.Fatalf("JSON configs = %d, want one", len(configs))
			}
			var config struct {
				Outbounds []struct {
					Settings struct {
						Flow  string `json:"flow"`
						Vnext []struct {
							Users []struct {
								Flow string `json:"flow"`
							} `json:"users"`
						} `json:"vnext"`
					} `json:"settings"`
				} `json:"outbounds"`
			}
			if err := json.Unmarshal(configs[0], &config); err != nil {
				t.Fatal(err)
			}
			got["json"] = config.Outbounds[0].Settings.Flow
			for _, server := range config.Outbounds[0].Settings.Vnext {
				got["json"] = server.Users[0].Flow
			}
			proxies := NewSubClashService(false, "", false, nil).getProxies(&SubService{}, inbound(), client, "sub.example.test")
			if len(proxies) != 1 {
				t.Fatalf("Clash proxies = %d, want one", len(proxies))
			}
			got["clash"], _ = proxies[0]["flow"].(string)
			for format, flow := range got {
				if flow != tc.want {
					t.Errorf("%s flow = %q, want %q", format, flow, tc.want)
				}
			}
		})
	}
}
