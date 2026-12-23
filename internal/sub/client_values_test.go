package sub

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/xtls/xray-core/infra/conf"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// xray-core reads an XHTTP range from "500-600" or from the bare number 500, and its server
// refuses a client that pads or posts outside it, so a number must reach every client too.
func TestXhttpNumberRangesReachClients(t *testing.T) {
	const numbers = `{"network":"xhttp","security":"none","xhttpSettings":{"path":"/x","sessionIDTable":"abcd",
		"xPaddingBytes":500,"sessionIDLength":16,"scMaxEachPostBytes":500000,"scMinPostsIntervalMs":10}}`
	const defaults = `{"network":"xhttp","security":"none","xhttpSettings":{"path":"/x","scMaxEachPostBytes":1000000,"scMinPostsIntervalMs":30}}`
	const id = "11111111-2222-4333-8444-555555555555"
	inbound := func(protocol model.Protocol, stream string) *model.Inbound {
		return &model.Inbound{
			Listen: "203.0.113.1", Port: 443, Protocol: protocol, Remark: "r",
			Settings: `{"encryption":"none","clients":[{"id":"` + id + `","email":"user"}]}`, StreamSettings: stream,
		}
	}
	wantExtra := map[string]any{
		"xPaddingBytes": "500", "sessionIDTable": "abcd", "sessionIDLength": "16", "scMaxEachPostBytes": "500000", "scMinPostsIntervalMs": "10",
	}

	t.Run("vless link", func(t *testing.T) {
		query := decodedLinkQuery(t, (&SubService{}).genVlessLink(inbound(model.VLESS, numbers), "user"), "vless")
		var extra map[string]any
		if err := json.Unmarshal([]byte(query.Get("extra")), &extra); err != nil {
			t.Fatalf("extra %q: %v", query.Get("extra"), err)
		}
		if !reflect.DeepEqual(extra, wantExtra) || query.Get("x_padding_bytes") != "500" {
			t.Fatalf("extra = %v, x_padding_bytes = %q; want %v and 500", extra, query.Get("x_padding_bytes"), wantExtra)
		}
		if got := decodedLinkQuery(t, (&SubService{}).genVlessLink(inbound(model.VLESS, defaults), "user"), "vless"); got.Has("extra") {
			t.Fatalf("the core's own defaults must stay off the wire (#5141): %s", got.Get("extra"))
		}
	})
	t.Run("vmess link", func(t *testing.T) {
		link := (&SubService{}).genVmessLink(inbound(model.VMESS, numbers), "user")
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(link, "vmess://"))
		var got map[string]any
		if err != nil || json.Unmarshal(raw, &got) != nil {
			t.Fatalf("link %q does not decode: %v", link, err)
		}
		for key, want := range wantExtra {
			if got[key] != want {
				t.Errorf("%s = %v, want %v", key, got[key], want)
			}
		}
		if got["x_padding_bytes"] != "500" {
			t.Errorf("x_padding_bytes = %v, want 500", got["x_padding_bytes"])
		}
	})
	t.Run("json", func(t *testing.T) {
		client := model.Client{ID: id, Email: "user"}
		got, _ := jsonSubStream(t, inbound(model.VLESS, numbers), client)
		want := map[string]any{
			"path": "/x", "sessionIDTable": "abcd", "xPaddingBytes": float64(500), "sessionIDLength": float64(16),
			"scMaxEachPostBytes": float64(500000), "scMinPostsIntervalMs": float64(10),
		}
		if !reflect.DeepEqual(got["xhttpSettings"], want) {
			t.Errorf("xhttpSettings = %v, want %v", got["xhttpSettings"], want)
		}
		got, _ = jsonSubStream(t, inbound(model.VLESS, defaults), client)
		if want := map[string]any{"path": "/x"}; !reflect.DeepEqual(got["xhttpSettings"], want) {
			t.Errorf("default xhttpSettings = %v, want %v", got["xhttpSettings"], want)
		}
	})
	t.Run("clash", func(t *testing.T) {
		got := clashInboundProxies(t, model.VLESS, `{}`, numbers, nil)
		want := map[string]any{
			"path": "/x", "x-padding-bytes": "500", "session-table": "abcd", "session-length": "16",
			"sc-max-each-post-bytes": "500000", "sc-min-posts-interval-ms": "10",
		}
		if len(got) != 1 || !reflect.DeepEqual(got[0]["xhttp-opts"], want) {
			t.Errorf("proxies = %v, want xhttp-opts %v", got, want)
		}
	})
}

// xray-core 26.9.9 ignores quicParams.udpHop, so a link that still carries it never hops.
func TestShareLinkUpgradesLegacyUDPHop(t *testing.T) {
	inbound := &model.Inbound{
		Listen: "203.0.113.1", Port: 443, Protocol: model.VLESS, Remark: "r",
		Settings: `{"encryption":"none","clients":[{"id":"11111111-2222-4333-8444-555555555555","email":"user"}]}`,
		StreamSettings: `{"network":"xhttp","security":"tls","tlsSettings":{"serverName":"a.example.test","alpn":["h3"]},"xhttpSettings":{"path":"/x"},
			"finalmask":{"quicParams":{"udpHop":{"ports":"20000-30000","interval":"10-20"},"keepAlivePeriod":15}}}`,
	}
	fm := decodedLinkQuery(t, (&SubService{}).genVlessLink(inbound, "user"), "vless").Get("fm")
	var got map[string]any
	if err := json.Unmarshal([]byte(fm), &got); err != nil {
		t.Fatalf("fm %q: %v", fm, err)
	}
	want := map[string]any{
		"quicParams": map[string]any{"keepAlivePeriod": float64(15)},
		"udp": []any{map[string]any{"type": "udphop", "settings": map[string]any{
			"mode": "intervalRemote", "remotePorts": "20000-30000", "interval": "10-20",
		}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("fm = %v, want %v", got, want)
	}
}

// The core decodes pinnedPeerCertSha256 as hex and refuses a config with the base64 form that
// older panels generated, on the inbound and on a Host alike.
func TestBase64CertificatePinReachesClientsAsHex(t *testing.T) {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i)
	}
	pin := base64.StdEncoding.EncodeToString(raw)
	const pinHex = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	for name, stream := range map[string]string{
		"inbound": `{"network":"tcp","security":"tls","tcpSettings":{},"tlsSettings":{"serverName":"a.example.test","settings":{"pinnedPeerCertSha256":["` + pin + `"]}}}`,
		"host": `{"network":"tcp","security":"tls","tcpSettings":{},"tlsSettings":{"serverName":"a.example.test"},
			"externalProxy":[{"dest":"203.0.113.1","port":443,"forceTls":"same","isHost":true,"pinnedPeerCertSha256":["` + pin + `"]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			inbound := &model.Inbound{
				Listen: "203.0.113.1", Port: 443, Protocol: model.VLESS, Remark: "r", StreamSettings: stream,
				Settings: `{"encryption":"none","clients":[{"id":"11111111-2222-4333-8444-555555555555","email":"user"}]}`,
			}
			link := (&SubService{}).genVlessLink(inbound, "user")
			if got := decodedLinkQuery(t, link, "vless").Get("pcs"); got != pinHex {
				t.Errorf("link pcs = %q, want %q", got, pinHex)
			}
			got, _ := jsonSubStream(t, inbound, model.Client{Email: "user", ID: "11111111-2222-4333-8444-555555555555"})
			tls, _ := got["tlsSettings"].(map[string]any)
			if tls["pinnedPeerCertSha256"] != pinHex {
				t.Errorf("json pin = %v, want %q", tls["pinnedPeerCertSha256"], pinHex)
			}
		})
	}
}

// The core refuses an XDRIVE outbound that leaves QUIC out of the multiplexed connection.
func TestJSONXdriveClientLoadsWithSkippedQUICMux(t *testing.T) {
	inbound := &model.Inbound{
		Listen: "203.0.113.1", Port: 443, Protocol: model.VLESS, Remark: "r",
		Settings:       `{"decryption":"x","encryption":"mlkem768x25519plus.native.0rtt.` + base64.RawURLEncoding.EncodeToString(make([]byte, 1184)) + `"}`,
		StreamSettings: `{"network":"xdrive","security":"none","xdriveSettings":{"service":"local","remoteFolder":"/tmp/shared"}}`,
	}
	mux := `{"enabled":true,"concurrency":8,"xudpConcurrency":16,"xudpProxyUDP443":"skip"}`
	client := model.Client{Email: "user", ID: "11111111-2222-4333-8444-555555555555"}
	configs := NewSubJsonService(mux, "", "", "", nil).getConfig(&SubService{}, inbound, client, "")
	if len(configs) != 1 {
		t.Fatalf("got %d configs, want 1", len(configs))
	}
	var parsed struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}
	if err := json.Unmarshal(configs[0], &parsed); err != nil {
		t.Fatal(err)
	}
	var outbound conf.OutboundDetourConfig
	if err := json.Unmarshal(parsed.Outbounds[0], &outbound); err != nil {
		t.Fatal(err)
	}
	if _, err := outbound.Build(); err != nil {
		t.Fatalf("the core refuses the outbound: %v\n%s", err, parsed.Outbounds[0])
	}
	var settings struct {
		Multiplex map[string]any `json:"multiplex"`
	}
	if err := json.Unmarshal(*outbound.Settings, &settings); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"maxInnerConns": float64(8), "xudpMaxInnerConns": float64(16)}; !reflect.DeepEqual(settings.Multiplex, want) {
		t.Fatalf("multiplex = %v, want %v", settings.Multiplex, want)
	}
}

// The core resolves names inside a WireGuard tunnel through remoteDNS, which takes bare IPs only.
func TestJSONWireguardClientUsesInboundDNS(t *testing.T) {
	const key = "4Lj8wPtBbVHvTDTzNEVfkZkQjrHSUYJNgv1UAd6bCUg="
	for dns, want := range map[string]any{
		"9.9.9.9, 2620:fe::fe,https://dns.example/dns-query": []any{"9.9.9.9", "2620:fe::fe"},
		"https://dns.example/dns-query":                      nil,
	} {
		t.Run(dns, func(t *testing.T) {
			inbound := &model.Inbound{
				Listen: "203.0.113.1", Port: 51820, Protocol: model.WireGuard, Remark: "wg",
				Settings: `{"secretKey":"` + key + `","dns":"` + dns + `"}`,
			}
			configs := NewSubJsonService("", "", "", "", nil).getConfig(&SubService{}, inbound, model.Client{Email: "user", PrivateKey: key}, "")
			var parsed struct {
				Outbounds []struct {
					Settings map[string]any `json:"settings"`
				} `json:"outbounds"`
			}
			if len(configs) != 1 || json.Unmarshal(configs[0], &parsed) != nil || len(parsed.Outbounds) == 0 {
				t.Fatalf("no usable config: %s", configs)
			}
			if got := parsed.Outbounds[0].Settings["remoteDNS"]; !reflect.DeepEqual(got, want) {
				t.Fatalf("remoteDNS = %v, want %v", got, want)
			}
		})
	}
}

// Loon has no finalmask, so a REALITY inbound masked with sudoku must not become a plain Loon node.
func TestLoonKeepsMaskedRealityAsLink(t *testing.T) {
	link := func(finalmask string) string {
		return (&SubService{}).genVlessLink(&model.Inbound{
			Listen: "203.0.113.1", Port: 443, Protocol: model.VLESS, Remark: "r",
			Settings: `{"encryption":"none","clients":[{"id":"11111111-2222-4333-8444-555555555555","email":"user"}]}`,
			StreamSettings: `{"network":"tcp","security":"reality","tcpSettings":{"header":{"type":"none"}},"finalmask":` + finalmask + `,
				"realitySettings":{"serverNames":["r.example.test"],"shortIds":["ab12"],"settings":{"publicKey":"pub","fingerprint":"chrome"}}}`,
		}, "user")
	}
	masked := link(`{"tcp":[{"type":"sudoku","settings":{"password":"p"}}]}`)
	if _, node, ok := loonRealityNode(masked); ok {
		t.Errorf("sudoku link became the Loon node %q", node)
	}
	if _, _, ok := loonRealityNode(link(`{"tcp":[{"type":"fragment","settings":{"packets":"tlshello"}}]}`)); !ok {
		t.Error("a fragment mask works on one side only, the node must stay")
	}
}
