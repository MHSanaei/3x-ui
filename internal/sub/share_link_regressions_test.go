package sub

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// These pin link parameters the panel's removed TypeScript generator had tests
// for; the panel now shows these Go links, so the cases live here.

func linkQuery(t *testing.T, link string) url.Values {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatalf("link %q does not parse: %v", link, err)
	}
	return u.Query()
}

func vmessLinkObject(t *testing.T, link string) map[string]any {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(link, "vmess://"))
	var obj map[string]any
	if err != nil || json.Unmarshal(raw, &obj) != nil {
		t.Fatalf("undecodable vmess link %q", link)
	}
	return obj
}

func withProtocol(inbound *model.Inbound, protocol model.Protocol, settings string) *model.Inbound {
	inbound.Protocol = protocol
	if settings != "" {
		inbound.Settings = settings
	}
	return inbound
}

// mKCP's header and seed moved into mkcp-legacy masks; links must still carry the
// last header and seed as headerType/seed (VMess: type/path) for older clients.
func TestShareLinksFlattenKcpLegacyMasks(t *testing.T) {
	const kcp = `{"network":"kcp","kcpSettings":{"mtu":1400},"security":"none","finalmask":{"udp":[` +
		`{"type":"mkcp-legacy","settings":{"header":"","value":"secret-seed"}},` +
		`{"type":"mkcp-legacy","settings":{"header":"wechat","value":""}}]}}`
	s := &SubService{}
	for name, link := range map[string]string{
		"vless":  s.genVlessLink(shareLinkInbound(kcp), "user"),
		"trojan": s.genTrojanLink(withProtocol(shareLinkInbound(kcp), model.Trojan, `{"clients":[{"password":"pw","email":"user"}]}`), "user"),
		"ss":     s.genShadowsocksLink(withProtocol(shareLinkInbound(kcp), model.Shadowsocks, `{"method":"aes-256-gcm","password":"","clients":[{"password":"pw","email":"user"}]}`), "user"),
	} {
		q := linkQuery(t, link)
		if q.Get("headerType") != "wechat-video" || q.Get("seed") != "secret-seed" || q.Get("mtu") != "1400" {
			t.Errorf("%s link = %s, want headerType=wechat-video, seed=secret-seed, mtu=1400", name, link)
		}
	}

	obj := vmessLinkObject(t, s.genVmessLink(withProtocol(shareLinkInbound(kcp), model.VMESS, ""), "user"))
	if obj["net"] != "kcp" || obj["type"] != "wechat-video" || obj["path"] != "secret-seed" {
		t.Errorf("vmess object = %v, want net=kcp, type=wechat-video, path=secret-seed", obj)
	}

	plain := `{"network":"kcp","kcpSettings":{"mtu":1400},"security":"none","finalmask":{"udp":[{"type":"mkcp-legacy","settings":{"header":"","value":""}}]}}`
	if q := linkQuery(t, s.genVlessLink(shareLinkInbound(plain), "user")); q.Has("headerType") || q.Has("seed") {
		t.Errorf("plain mask link query = %v, want neither headerType nor seed", q)
	}
}

// Server-only masks never reach a client, and the legacy fragment fields are
// copied only from a last entry that is a usable string.
func TestShareLinkFinalMaskKeepsOnlyClientMasks(t *testing.T) {
	for _, tc := range []struct {
		name, mask, want string
	}{
		{
			"filter masks dropped",
			`{"tcp":[{"type":"filter","settings":{"allowedSourceIPs":["10.0.0.0/8"]}}],"udp":[{"type":"filter","settings":{"blockedSourceIPs":["geoip:cn"]}},{"type":"salamander","settings":{"password":"p"}}]}`,
			`{"udp":[{"settings":{"password":"p"},"type":"salamander"}]}`,
		},
		{
			"proxy-protocol is the balancer's to send",
			`{"tcp":[{"type":"sudoku","settings":{"password":"p"}},{"type":"proxy-protocol","settings":{"version":2}}]}`,
			`{"tcp":[{"settings":{"password":"p"},"type":"sudoku"}]}`,
		},
		{
			"xmc keeps the account and hides the other players",
			`{"tcp":[{"type":"xmc","settings":{"dataChannel":"acme:a","yggdrasil":{"api":"https://skin.test","username":"u","password":"p","allow":[{"uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","name":"Notch"}]}}}]}`,
			`{"tcp":[{"settings":{"dataChannel":"acme:a","yggdrasil":{"api":"https://skin.test","username":"u","password":"p"}},"type":"xmc"}]}`,
		},
		{
			"mixed-type last fragment entry",
			`{"tcp":[{"type":"fragment","settings":{"packets":"tlshello","lengths":["5-10",25],"delays":["10-20",null]}}]}`,
			`{"tcp":[{"settings":{"delays":["10-20",null],"lengths":["5-10",25],"packets":"tlshello"},"type":"fragment"}]}`,
		},
		{
			"blank last fragment entry",
			`{"tcp":[{"type":"fragment","settings":{"lengths":[" "],"delays":["\t"]}}]}`,
			`{"tcp":[{"settings":{"delays":["\t"],"lengths":[" "]},"type":"fragment"}]}`,
		},
		{
			"noise mask keeps its own ranges",
			`{"udp":[{"type":"noise","settings":{"lengths":["5-10"],"delays":["10-20"]}}]}`,
			`{"udp":[{"settings":{"delays":["10-20"],"lengths":["5-10"]},"type":"noise"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := (&SubService{}).genVlessLink(shareLinkInbound(`{"network":"tcp","security":"none","finalmask":`+tc.mask+`}`), "user")
			var got, want any
			if err := json.Unmarshal([]byte(linkQuery(t, link).Get("fm")), &got); err != nil {
				t.Fatalf("fm of %s: %v", link, err)
			}
			_ = json.Unmarshal([]byte(tc.want), &want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("fm = %v, want %v", got, want)
			}
		})
	}
}

// uTLS "None" must not come back as a default fingerprint in the link.
func TestShareLinksKeepFingerprintNone(t *testing.T) {
	s := &SubService{}
	hysteria := withProtocol(shareLinkInbound(`{"security":"tls","tlsSettings":{"serverName":"hy.test","alpn":["h3"],"settings":{"fingerprint":""}},"finalmask":{"udp":[{"type":"salamander","settings":{"password":"pw","packetSize":"512-1200"}}]}}`),
		model.Hysteria, `{"version":2,"clients":[{"auth":"secret","email":"user"}]}`)
	q := linkQuery(t, s.genHysteriaLink(hysteria, "user"))
	if q.Get("fp") != "" || q.Get("obfs") != "gecko" || q.Get("minPacketSize") != "512" || q.Get("maxPacketSize") != "1200" || q.Has("fm") {
		t.Errorf("hysteria query = %v, want no fingerprint and the gecko params without fm", q)
	}
	if q := linkQuery(t, s.genVlessLink(shareLinkInbound(`{"network":"tcp","security":"tls","tlsSettings":{"serverName":"x","settings":{"fingerprint":""}}}`), "user")); q.Get("fp") != "" {
		t.Errorf("vless fp = %q, want none", q.Get("fp"))
	}
}

func TestShareLinksJoinEveryCertificatePin(t *testing.T) {
	s := &SubService{}
	vless := s.genVlessLink(shareLinkInbound(`{"network":"tcp","security":"tls","tlsSettings":{"serverName":"x","settings":{"fingerprint":"chrome","pinnedPeerCertSha256":["AAAA","BBBB"]}}}`), "user")
	if got := linkQuery(t, vless).Get("pcs"); got != "AAAA,BBBB" {
		t.Errorf("vless pcs = %q, want AAAA,BBBB", got)
	}

	hysteria := withProtocol(shareLinkInbound(`{"security":"tls","tlsSettings":{"serverName":"hy.test","settings":{"pinnedPeerCertSha256":[`+
		`"yEfdI5XQl4wHgLggHEsomosoFZfUfCdfLXfT+W2N6cQ=","84491c0312d9e70f519ce24659a2ca7d9c4ec59dc86417ece426945e0f939293",`+
		`"C8:47:DD:23:95:D0:97:8C:07:80:B8:20:1C:4B:28:9A:8B:28:15:97:D4:7C:27:5F:2D:77:D3:F9:6D:8D:E9:C4"]}}}`),
		model.Hysteria, `{"version":2,"clients":[{"auth":"secret","email":"user"}]}`)
	const want = "c847dd2395d0978c0780b8201c4b289a8b281597d47c275f2d77d3f96d8de9c4," +
		"84491c0312d9e70f519ce24659a2ca7d9c4ec59dc86417ece426945e0f939293," +
		"c847dd2395d0978c0780b8201c4b289a8b281597d47c275f2d77d3f96d8de9c4"
	if got := linkQuery(t, s.genHysteriaLink(hysteria, "user")).Get("pinSHA256"); got != want {
		t.Errorf("hysteria pinSHA256 = %q, want %q", got, want)
	}

	// An endpoint that drops TLS must not keep its own pins either.
	stripped := s.genVlessLink(shareLinkInbound(`{"network":"tcp","security":"tls","tlsSettings":{"serverName":"x","settings":{"fingerprint":"chrome"}},`+
		`"externalProxy":[{"forceTls":"none","dest":"edge.example.com","port":8080,"pinnedPeerCertSha256":["aa11"]}]}`), "user")
	if q := linkQuery(t, stripped); q.Has("pcs") || q.Get("security") != "none" {
		t.Errorf("plain endpoint link = %s, want security=none and no pcs", stripped)
	}
}

// Cipher suites only apply with uTLS off, so a Trojan endpoint's cs forces fp=unsafe as on VLESS.
func TestTrojanEndpointCipherSuitesSetUnsafeFingerprint(t *testing.T) {
	inbound := withProtocol(shareLinkInbound(`{"network":"tcp","security":"tls","tlsSettings":{"serverName":"x","settings":{"fingerprint":""}},`+
		`"externalProxy":[{"forceTls":"same","dest":"cdn.example.test","port":443,"cipherSuites":"TLS_AES_256_GCM_SHA384"}]}`),
		model.Trojan, `{"clients":[{"password":"pw","email":"user"}]}`)
	q := linkQuery(t, (&SubService{}).genTrojanLink(inbound, "user"))
	if q.Get("cs") != "TLS_AES_256_GCM_SHA384" || q.Get("fp") != "unsafe" {
		t.Errorf("trojan query = %v, want cs=TLS_AES_256_GCM_SHA384 and fp=unsafe", q)
	}
}

func TestVmessLinksKeepInboundTransportDetails(t *testing.T) {
	s := &SubService{}
	t.Run("endpoint without its own SNI keeps the inbound SNI", func(t *testing.T) {
		inbound := withProtocol(shareLinkInbound(`{"network":"tcp","security":"tls","tlsSettings":{"serverName":"vmess.example.test","settings":{"fingerprint":"chrome"}},`+
			`"externalProxy":[{"forceTls":"same","dest":"104.16.0.1","port":443}]}`), model.VMESS, "")
		obj := vmessLinkObject(t, s.genVmessLink(inbound, "user"))
		if obj["add"] != "104.16.0.1" || obj["sni"] != "vmess.example.test" {
			t.Errorf("vmess object = %v, want add=104.16.0.1 and sni=vmess.example.test", obj)
		}
	})
	t.Run("XHTTP headers travel with the link", func(t *testing.T) {
		inbound := withProtocol(shareLinkInbound(`{"network":"xhttp","security":"none","xhttpSettings":{"path":"/xh","host":"edge.example.test","headers":{"X-Token":"abc"}}}`), model.VMESS, "")
		obj := vmessLinkObject(t, s.genVmessLink(inbound, "user"))
		if !reflect.DeepEqual(obj["headers"], map[string]any{"X-Token": "abc"}) || obj["path"] != "/xh" || obj["host"] != "edge.example.test" {
			t.Errorf("vmess object = %v, want headers X-Token=abc, path /xh, host edge.example.test", obj)
		}
	})
}

func TestXhttpLinksExportOnlyStoredXmux(t *testing.T) {
	for xmux, want := range map[string]string{
		`null`:                   "",
		`{"hKeepAlivePeriod":0}`: `{"xmux":{"hKeepAlivePeriod":0}}`,
		`{"maxConcurrency":8,"hMaxRequestTimes":700}`: `{"xmux":{"hMaxRequestTimes":700,"maxConcurrency":8}}`,
	} {
		link := (&SubService{}).genVlessLink(shareLinkInbound(`{"network":"xhttp","xhttpSettings":{"path":"/up","xmux":`+xmux+`}}`), "user")
		if got := linkQuery(t, link).Get("extra"); got != want {
			t.Errorf("xmux %s: extra = %q, want %q", xmux, got, want)
		}
	}
}

func TestTuicLinkCongestionControl(t *testing.T) {
	const clients = `"clients":[{"uuid":"11111111-2222-3333-4444-555555555555","password":"pw","email":"user"}]`
	for _, tc := range []struct{ name, settings, want string }{
		{"empty", `{"congestion_control":"",` + clients + `}`, "bbr"},
		{"blank", `{"congestion_control":" ",` + clients + `}`, "bbr"},
		{"upper case", `{"congestion_control":"BBR",` + clients + `}`, "bbr"},
		{"padded mixed case", `{"congestion_control":" CuBiC ",` + clients + `}`, "cubic"},
		{"reno alias", `{"congestion_control":"reno",` + clients + `}`, "new_reno"},
		{"unknown", `{"congestion_control":"invalid",` + clients + `}`, "new_reno"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbound := &model.Inbound{Listen: "198.51.100.1", Port: 8443, Protocol: model.TUIC, Remark: "tu", Settings: tc.settings}
			if got := linkQuery(t, (&SubService{}).genTuicLink(inbound, "user")).Get("congestion_control"); got != tc.want {
				t.Fatalf("congestion_control = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("legacy flat settings", func(t *testing.T) {
		inbound := &model.Inbound{
			Listen: "198.51.100.1", Port: 8443, Protocol: model.TUIC, Remark: "tu",
			Settings: `{"congestion_control":"cubic","sni":"old.example","udp_relay_mode":"quic","server":{"congestion_control":""},` + clients + `}`,
		}
		q := linkQuery(t, (&SubService{}).genTuicLink(inbound, "user"))
		if q.Get("congestion_control") != "cubic" || q.Get("sni") != "old.example" || q.Get("udp_relay_mode") != "quic" {
			t.Fatalf("legacy query = %v, want cubic, old.example, quic", q)
		}
	})

	t.Run("endpoint overrides SNI and ALPN", func(t *testing.T) {
		inbound := &model.Inbound{
			Listen: "198.51.100.1", Port: 8443, Protocol: model.TUIC, Remark: "TUIC-Node",
			Settings:       `{"server":{"alpn":["h3"],"sni":"default.example.com"},` + clients + `}`,
			StreamSettings: `{"externalProxy":[{"dest":"host-us.example.com","port":9443,"remark":"US","sni":"override.example.com","alpn":["h3","h2"],"allowInsecure":true}]}`,
		}
		link := (&SubService{}).genTuicLink(inbound, "user")
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if q.Get("sni") != "override.example.com" || q.Get("alpn") != "h3,h2" || q.Get("allow_insecure") != "1" || u.Fragment != "TUIC-Node-US-user" {
			t.Fatalf("endpoint link = %s, want the endpoint's sni/alpn, allow_insecure=1 and one remark", link)
		}
	})
}

func TestMtprotoLinkCarriesEachClientsSecret(t *testing.T) {
	inbound := &model.Inbound{
		Listen: "203.0.113.7", Port: 8443, Protocol: model.MTProto, Remark: "mt",
		Settings: `{"fakeTlsDomain":"www.cloudflare.com","clients":[` +
			`{"email":"alice","enable":true,"secret":"ee0123456789abcdef0123456789abcdef7777772e636c6f7564666c6172652e636f6d"},` +
			`{"email":"bob","enable":true,"secret":"eeabcdefabcdefabcdefabcdefabcdef01676f6f676c652e636f6d"}]}`,
	}
	for email, secret := range map[string]string{
		"alice": "ee0123456789abcdef0123456789abcdef7777772e636c6f7564666c6172652e636f6d",
		"bob":   "eeabcdefabcdefabcdefabcdefabcdef01676f6f676c652e636f6d",
	} {
		if got := linkQuery(t, (&SubService{}).genMtprotoLink(inbound, email)).Get("secret"); got != secret {
			t.Errorf("%s secret = %q, want %q", email, got, secret)
		}
	}
}
