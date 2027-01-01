package sub

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	pinHexA   = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	pinColonA = "AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89"
	pinHexB   = "11111111111111111111111111111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pinColonB = "11:11:11:11:11:11:11:11:11:11:11:11:11:11:11:11:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA"
)

// clashInboundProxies renders one client of an inbound on 203.0.113.1:443 for mihomo,
// without the node names. A non-nil host fronts the inbound like a managed Host does.
func clashInboundProxies(t *testing.T, protocol model.Protocol, settings, stream string, host map[string]any) []map[string]any {
	t.Helper()
	if host != nil {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(stream), &parsed); err != nil {
			t.Fatalf("stream: %v", err)
		}
		host["isHost"] = true
		host["dest"], host["port"] = "203.0.113.1", float64(443)
		parsed["externalProxy"] = []any{host}
		raw, err := json.Marshal(parsed)
		if err != nil {
			t.Fatal(err)
		}
		stream = string(raw)
	}
	inbound := &model.Inbound{
		Listen: "203.0.113.1", Port: 443, Protocol: protocol, Remark: "r", Settings: settings, StreamSettings: stream,
	}
	client := model.Client{
		Email: "user", ID: "11111111-2222-4333-8444-555555555555", Password: "pw", Auth: "auth",
		PrivateKey: "4Lj8wPtBbVHvTDTzNEVfkZkQjrHSUYJNgv1UAd6bCUg=",
	}
	proxies := (&SubClashService{SubService: &SubService{}}).getProxies(&SubService{}, inbound, client, "203.0.113.1")
	for _, proxy := range proxies {
		delete(proxy, "name")
	}
	return proxies
}

// The certificate checks of an inbound or its Host must reach mihomo under the names it reads:
// "fingerprint" (one pin), "name-cert-verify" and "ech-opts".
func TestClashCarriesCertificateChecks(t *testing.T) {
	vless := func(extra map[string]any) map[string]any {
		proxy := map[string]any{
			"type": "vless", "server": "203.0.113.1", "port": 443, "udp": true, "network": "tcp", "tls": true,
			"uuid": "11111111-2222-4333-8444-555555555555", "servername": "a.example.test", "client-fingerprint": "chrome",
		}
		for k, v := range extra {
			proxy[k] = v
		}
		return proxy
	}
	hysteria := func(extra map[string]any) map[string]any {
		proxy := map[string]any{
			"type": "hysteria2", "server": "203.0.113.1", "port": 443, "udp": true, "password": "auth", "sni": "a.example.test",
		}
		for k, v := range extra {
			proxy[k] = v
		}
		return proxy
	}
	const (
		vlessStream = `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"a.example.test","settings":{
			"fingerprint":"chrome","pinnedPeerCertSha256":["` + pinHexA + `"],"verifyPeerCertByName":"cert.example.test,other.example.test","echConfigList":"AEX+DQ=="}}}`
		hysteriaStream = `{"network":"hysteria","security":"tls","tlsSettings":{"serverName":"a.example.test","alpn":["h3"],"settings":{
			"fingerprint":"chrome","verifyPeerCertByName":"cert.example.test","echConfigList":"AEX+DQ=="}},
			"finalmask":{"quicParams":{"udpHop":{"ports":"20000-30000"}}}}`
	)
	ech := map[string]any{"enable": true, "config": "AEX+DQ=="}

	cases := []struct {
		name     string
		protocol model.Protocol
		stream   string
		host     map[string]any
		want     map[string]any
	}{
		{
			name: "inbound", protocol: model.VLESS, stream: vlessStream,
			want: vless(map[string]any{"fingerprint": pinColonA, "name-cert-verify": "cert.example.test", "ech-opts": ech}),
		},
		{
			name: "host overrides", protocol: model.VLESS, stream: vlessStream,
			host: map[string]any{"forceTls": "same", "pinnedPeerCertSha256": []any{pinHexB}, "verifyPeerCertByName": "host.example.test", "echConfigList": "AAAA"},
			want: vless(map[string]any{
				"fingerprint": pinColonB, "name-cert-verify": "host.example.test", "ech-opts": map[string]any{"enable": true, "config": "AAAA"},
			}),
		},
		{
			// mihomo refuses the whole document over ECH data that is not base64, and it cannot
			// be told which DNS server to ask, so these forms stay out.
			name: "ech from a DNS server", protocol: model.VLESS,
			stream: `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"a.example.test","settings":{"fingerprint":"chrome","echConfigList":"a.example.test+https://1.1.1.1/dns-query"}}}`,
			want:   vless(nil),
		},
		{
			name: "hysteria inbound", protocol: model.Hysteria, stream: hysteriaStream,
			want: hysteria(map[string]any{
				"alpn": []string{"h3"}, "client-fingerprint": "chrome", "name-cert-verify": "cert.example.test", "ech-opts": ech, "ports": "20000-30000",
			}),
		},
		{
			name: "hysteria host overrides", protocol: model.Hysteria, stream: hysteriaStream,
			host: map[string]any{
				"forceTls": "none", "sni": "host.example.test", "fingerprint": "safari", "alpn": []any{"h3", "h2"}, "allowInsecure": true,
				"pinnedPeerCertSha256": []any{pinHexB}, "verifyPeerCertByName": "hostcert.example.test", "echConfigList": "AAAA",
				"finalMask": `{"udp":[{"type":"salamander","settings":{"password":"obfs"}},{"type":"udphop","settings":{"mode":"intervalRemote","remotePorts":"40000-50000"}}]}`,
			},
			want: hysteria(map[string]any{
				"sni": "host.example.test", "client-fingerprint": "safari", "alpn": []string{"h3", "h2"}, "skip-cert-verify": true,
				"fingerprint": pinColonB, "name-cert-verify": "hostcert.example.test", "ech-opts": map[string]any{"enable": true, "config": "AAAA"},
				"obfs": "salamander", "obfs-password": "obfs", "ports": "40000-50000",
			}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := clashInboundProxies(t, tc.protocol, `{"version":2,"encryption":"none"}`, tc.stream, tc.host)
			if len(got) != 1 || !reflect.DeepEqual(got[0], tc.want) {
				t.Fatalf("proxies = %v\nwant one %v", got, tc.want)
			}
		})
	}
}

// mihomo lets download-settings inherit what they omit from the upload, while xray builds an independent
// stream: the upload's ECH data and certificate name must not check the download server.
func TestClashDownloadSettingsKeepOwnCertificateChecks(t *testing.T) {
	stream := func(downloadTLS string) string {
		return `{"network":"xhttp","security":"tls","tlsSettings":{"serverName":"up.example.test","settings":{"verifyPeerCertByName":"cert.example.test","echConfigList":"AEX+DQ=="}},
			"xhttpSettings":{"path":"/x","downloadSettings":{"address":"dl.example.test","port":443,"network":"xhttp","security":"tls","tlsSettings":` + downloadTLS + `}}}`
	}
	for _, tc := range []struct {
		name, tls, wantName string
		wantECH             map[string]any
	}{
		{"none of its own", `{"serverName":"dl.example.test"}`, "", map[string]any{"enable": false}},
		{"its own", `{"verifyPeerCertByName":"dlcert.example.test","echConfigList":"AAAA"}`, "dlcert.example.test", map[string]any{"enable": true, "config": "AAAA"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := clashInboundProxies(t, model.VLESS, `{}`, stream(tc.tls), nil)
			if len(got) != 1 {
				t.Fatalf("proxies = %v, want one", got)
			}
			opts, _ := got[0]["xhttp-opts"].(map[string]any)
			download, _ := opts["download-settings"].(map[string]any)
			if download["name-cert-verify"] != tc.wantName || !reflect.DeepEqual(download["ech-opts"], tc.wantECH) {
				t.Fatalf("download-settings = %v, want name-cert-verify %q and ech-opts %v", download, tc.wantName, tc.wantECH)
			}
		})
	}
}

// mihomo reads a Trojan's server name from "sni" only; without it the REALITY hello names the server address.
func TestClashTrojanRealitySendsServerName(t *testing.T) {
	got := clashInboundProxies(t, model.Trojan, `{}`, `{"network":"tcp","security":"reality","realitySettings":{
		"serverNames":["r.example.test"],"shortIds":["ab12"],"settings":{"publicKey":"pub","fingerprint":"chrome"}}}`, nil)
	if len(got) != 1 || got[0]["sni"] != "r.example.test" {
		t.Fatalf("proxies = %v, want one with sni r.example.test", got)
	}
}

// mihomo has no finalmask, XHTTP only for VLESS, TLS on every Trojan, and no transport or TLS for
// Shadowsocks outside a plugin. A node it would dial in another way can never connect, so it is left out.
func TestClashListsOnlyNodesMihomoCanDial(t *testing.T) {
	const (
		ss      = `{"method":"aes-256-gcm","password":"server"}`
		wg      = `{"secretKey":"4Lj8wPtBbVHvTDTzNEVfkZkQjrHSUYJNgv1UAd6bCUg="}`
		hy      = `{"version":2}`
		xhttp   = `{"network":"xhttp","security":"none","xhttpSettings":{"path":"/x"}}`
		sudoku  = `{"type":"sudoku","settings":{"password":"p"}}`
		headers = `{"type":"header-custom","settings":{"clients":[],"servers":[]}}`

		trojanTLS = `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"a.example.test"}}`
	)
	mask := func(network, layer, masks string) string {
		return `{"network":"` + network + `","security":"none","finalmask":{"` + layer + `":[` + masks + `]}}`
	}
	h3 := func(masks string) string {
		return `{"network":"xhttp","security":"tls","tlsSettings":{"serverName":"a.example.test","alpn":["h3"]},"finalmask":` + masks + `}`
	}
	cases := []struct {
		name             string
		protocol         model.Protocol
		settings, stream string
		host             map[string]any
		want             int
	}{
		{"vless xhttp", model.VLESS, `{}`, xhttp, nil, 1},
		{"vmess xhttp", model.VMESS, `{}`, xhttp, nil, 0},
		{"trojan xhttp", model.Trojan, `{}`, xhttp, nil, 0},
		{"trojan tcp tls", model.Trojan, `{}`, trojanTLS, nil, 1},
		{"trojan tcp without tls", model.Trojan, `{}`, `{"network":"tcp","security":"none"}`, nil, 0},
		{"trojan ws without a security key", model.Trojan, `{}`, `{"network":"ws","wsSettings":{"path":"/"}}`, nil, 0},
		{"trojan tls dropped by a host", model.Trojan, `{}`, trojanTLS, map[string]any{"forceTls": "none"}, 0},
		{"shadowsocks xhttp", model.Shadowsocks, ss, xhttp, nil, 0},
		{"shadowsocks grpc", model.Shadowsocks, ss, `{"network":"grpc","security":"none"}`, nil, 0},
		{"shadowsocks tcp", model.Shadowsocks, ss, `{"network":"tcp","security":"none"}`, nil, 1},
		{"shadowsocks tcp tls", model.Shadowsocks, ss, `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"a"}}`, nil, 0},
		{"tcp sudoku", model.VLESS, `{}`, mask("tcp", "tcp", sudoku), nil, 0},
		{"ws header-custom", model.VMESS, `{}`, mask("ws", "tcp", headers), nil, 0},
		{"tcp xmc", model.Trojan, `{}`, mask("tcp", "tcp", `{"type":"XMC","settings":{}}`), nil, 0},
		{"tcp sudoku of a host", model.VLESS, `{}`, `{"network":"tcp","security":"none"}`, map[string]any{"finalMask": `{"tcp":[` + sudoku + `]}`}, 0},
		{"tcp masks of one side", model.VLESS, `{}`, mask("tcp", "tcp", `{"type":"fragment"},{"type":"filter"},{"type":"proxy-protocol"}`), nil, 1},
		{"udp mask on tcp", model.VLESS, `{}`, mask("tcp", "udp", sudoku), nil, 1},
		{"udp mask on xhttp h3", model.VLESS, `{}`, h3(`{"udp":[` + sudoku + `]}`), nil, 0},
		{"tcp mask on xhttp h3", model.VLESS, `{}`, h3(`{"tcp":[` + sudoku + `]}`), nil, 1},
		{"hysteria salamander and noise", model.Hysteria, hy, `{"network":"hysteria","security":"tls","finalmask":{"udp":[{"type":"noise"},{"type":"salamander","settings":{"password":"p"}}]}}`, nil, 1},
		{"hysteria sudoku", model.Hysteria, hy, `{"network":"hysteria","security":"tls","finalmask":{"udp":[` + sudoku + `]}}`, nil, 0},
		{"wireguard noise", model.WireGuard, wg, `{"finalmask":{"udp":[{"type":"noise"}]}}`, nil, 1},
		{"wireguard salamander", model.WireGuard, wg, `{"finalmask":{"udp":[{"type":"salamander","settings":{"password":"p"}}]}}`, nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clashInboundProxies(t, tc.protocol, tc.settings, tc.stream, tc.host); len(got) != tc.want {
				t.Fatalf("got %d proxies %v, want %d", len(got), got, tc.want)
			}
		})
	}
}

// Shadowsocks over WebSocket or HTTPUpgrade exists in mihomo only as v2ray-plugin, whose one
// "host" is both the Host header and the TLS server name.
func TestClashShadowsocksWebSocketUsesV2rayPlugin(t *testing.T) {
	const tls = `"security":"tls","tlsSettings":{"serverName":"cdn.example.test","settings":{"pinnedPeerCertSha256":["` + pinHexA + `"]}}`
	cases := []struct {
		name, stream string
		want         map[string]any
	}{
		{
			"ws tls", `{"network":"ws","wsSettings":{"path":"/ws","host":"cdn.example.test"},` + tls + `}`,
			map[string]any{"mode": "websocket", "mux": false, "host": "cdn.example.test", "path": "/ws", "tls": true, "fingerprint": pinColonA},
		},
		{
			"ws tls without a host", `{"network":"ws","wsSettings":{"path":"/ws"},` + tls + `}`,
			map[string]any{"mode": "websocket", "mux": false, "host": "cdn.example.test", "path": "/ws", "tls": true, "fingerprint": pinColonA},
		},
		{
			"httpupgrade", `{"network":"httpupgrade","security":"none","httpupgradeSettings":{"path":"/up"}}`,
			map[string]any{"mode": "websocket", "mux": false, "host": "203.0.113.1", "path": "/up", "v2ray-http-upgrade": true},
		},
		{"another host than the server name", `{"network":"ws","wsSettings":{"path":"/ws","host":"front.example.test"},` + tls + `}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := clashInboundProxies(t, model.Shadowsocks, `{"method":"aes-256-gcm","password":"server"}`, tc.stream, nil)
			if tc.want == nil {
				if len(got) != 0 {
					t.Fatalf("proxies = %v, want none", got)
				}
				return
			}
			want := map[string]any{
				"type": "ss", "server": "203.0.113.1", "port": 443, "udp": true, "cipher": "aes-256-gcm", "password": "pw",
				"plugin": "v2ray-plugin", "plugin-opts": tc.want,
			}
			if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
				t.Fatalf("proxies = %v\nwant one %v", got, want)
			}
			if legacyClashProxy(got[0]) != nil {
				t.Fatal("a plugin node must stay out of the legacy Clash document")
			}
		})
	}
}
