package service

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func countInbounds(t *testing.T) int64 {
	t.Helper()
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Count(&count).Error; err != nil {
		t.Fatalf("count inbounds: %v", err)
	}
	return count
}

// The core refuses each of these at startup, and one refused inbound holds back every
// later config change, so the save has to fail with the core's own reason.
func TestAddInbound_RefusesWhatTheCoreRefuses(t *testing.T) {
	cases := []struct {
		name     string
		protocol model.Protocol
		listen   string
		settings string
		stream   string
		sniffing string
		wantErr  string
	}{
		{name: "tunnel portMap target without a port", protocol: model.Tunnel, settings: `{"portMap":{"80":"1.2.3.4"}}`, wantErr: "invalid portMap: 1.2.3.4"},
		{name: "masque without an address pool", protocol: model.MASQUE, settings: `{"clients":[],"address":[]}`, wantErr: `"address" is not set`},
		{name: "vless without decryption", protocol: model.VLESS, settings: `{"clients":[]}`, wantErr: "decryption"},
		{name: "trojan fallback path without a slash", protocol: model.Trojan, settings: `{"clients":[],"fallbacks":[{"path":"GunService","dest":80}]}`, wantErr: `"path" must be empty or start with "/"`},
		{name: "sniffing exclusion that is not an IP", protocol: model.VLESS, settings: `{"clients":[],"decryption":"none"}`, sniffing: `{"enabled":true,"destOverride":["tls"],"ipsExcluded":["nonsense"]}`, wantErr: "illegal ip rule: nonsense"},
		{name: "wireguard key", protocol: model.WireGuard, settings: `{"clients":[],"secretKey":"???"}`, wantErr: "failed to deserialize key"},
		{name: "null wireguard peer, which crashes the loader outside any recover", protocol: model.WireGuard, settings: `{"secretKey":"` + wgTestSecretKey() + `","peers":[null]}`, wantErr: `"peers" lists null`},
		{name: "domain name in listen", protocol: model.VLESS, listen: "example.com", settings: `{"clients":[],"decryption":"none"}`, wantErr: "unable to listen on domain address"},
		{name: "unknown shadowsocks cipher", protocol: model.Shadowsocks, settings: `{"clients":[],"method":"aes-128-cfb","password":"p"}`, wantErr: "unsupported cipher method"},
		{
			name: "xhttp cookie uplink outside packet-up", protocol: model.VLESS, settings: `{"clients":[],"decryption":"none"}`,
			stream: `{"network":"xhttp","xhttpSettings":{"path":"/","mode":"stream-up","uplinkDataPlacement":"cookie"}}`, wantErr: "UplinkDataPlacement can be cookie only in packet-up mode",
		},
		{
			name: "xhttp session id table too small", protocol: model.VLESS, settings: `{"clients":[],"decryption":"none"}`,
			stream: `{"network":"xhttp","xhttpSettings":{"path":"/","sessionIDTable":"ab","sessionIDLength":"2-3"}}`, wantErr: "sessionIDTable or sessionIDLength is too small",
		},
		{name: "vless decryption the loader panics on", protocol: model.VLESS, settings: `{"clients":[],"decryption":"mlkem768x25519plus.native.600s"}`, wantErr: "decryption"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			in := &model.Inbound{
				Enable: true, Listen: tc.listen, Port: 20443, Protocol: tc.protocol,
				Settings: tc.settings, StreamSettings: tc.stream, Sniffing: tc.sniffing,
			}
			_, _, err := (&InboundService{}).AddInbound(in)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("AddInbound = %v, want an error containing %q", err, tc.wantErr)
			}
			if n := countInbounds(t); n != 0 {
				t.Fatalf("%d inbounds stored after the refusal, want 0", n)
			}
		})
	}
}

func TestAddInbound_TakesAValidInboundOfEveryShape(t *testing.T) {
	const noClients = `{"clients":[],"decryption":"none"}`
	cases := []struct {
		name     string
		protocol model.Protocol
		listen   string
		port     int
		settings string
	}{
		{"tun has no port", "tun", "", 0, `{"name":"xray0","mtu":1500,"gateway":[],"dns":[],"userLevel":0,"autoSystemRoutingTable":[],"autoOutboundsInterface":"auto"}`},
		{"http", model.HTTP, "", 20443, `{"accounts":[{"user":"u","pass":"p"}],"allowTransparent":false}`},
		{"tunnel", model.Tunnel, "", 20443, `{"portMap":{},"allowedNetwork":"tcp,udp","followRedirect":false}`},
		{"shadowsocks without a client yet", model.Shadowsocks, "", 20443, `{"method":"chacha20-ietf-poly1305","password":"","network":"tcp,udp","clients":[]}`},
		{"shadowsocks 2022 without a client yet", model.Shadowsocks, "", 20443, `{"method":"2022-blake3-aes-128-gcm","password":"MDEyMzQ1Njc4OWFiY2RlZg==","network":"tcp,udp","clients":[]}`},
		{"wireguard without a client yet", model.WireGuard, "", 20443, `{"mtu":1420,"secretKey":"` + wgTestSecretKey() + `","peers":[],"clients":[],"noKernelTun":false}`},
		{"unix socket with a mode", model.VLESS, "/run/xray/in.sock,0666", 0, noClients},
		{"abstract socket", model.VLESS, "@xray-in", 0, noClients},
		{"localhost", model.VLESS, "localhost", 20443, noClients},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			in := &model.Inbound{Enable: true, Listen: tc.listen, Port: tc.port, Protocol: tc.protocol, Settings: tc.settings}
			if _, _, err := (&InboundService{}).AddInbound(in); err != nil {
				t.Fatalf("AddInbound: %v", err)
			}
		})
	}
}

// What the check cannot judge on this host must not block a save: files of another host,
// geo databases the panel downloads on first use, and certificates of a disabled inbound.
func TestAddInbound_CoreCheckLeavesHostFilesAlone(t *testing.T) {
	nodeID := 7
	missing := filepath.Join(t.TempDir(), "not-here.pem")
	tlsStream := `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"` + missing + `","keyFile":"` + missing + `"}]}}`
	cases := []struct {
		name     string
		inbound  model.Inbound
		sniffing string
	}{
		{name: "certificate and noise script on the node", inbound: model.Inbound{
			Enable: true, NodeID: &nodeID,
			StreamSettings: strings.TrimSuffix(tlsStream, "}") + `,"finalmask":{"udp":[{"type":"noise","settings":{"script":"node-only.lua"}}]}}`,
		}},
		{name: "certificate not issued yet on a disabled inbound", inbound: model.Inbound{StreamSettings: tlsStream}},
		{name: "geo database not downloaded yet", inbound: model.Inbound{
			Enable:   true,
			Sniffing: `{"enabled":true,"destOverride":["tls"],"domainsExcluded":["ext:geosite_IR.dat:ir"],"ipsExcluded":["!geoip:ir"]}`,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			t.Setenv("XUI_BIN_FOLDER", t.TempDir())
			t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
			seedNodeRow(t, database.GetDB(), &model.Node{Id: nodeID, Name: "n7", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, PanelVersion: "v3.13.0"})
			in := tc.inbound
			in.Port, in.Protocol, in.Settings = 20443, model.VLESS, `{"clients":[],"decryption":"none"}`
			if _, _, err := (&InboundService{}).AddInbound(&in); err != nil {
				t.Fatalf("AddInbound: %v", err)
			}
		})
	}
}

// A row the core already refuses has to stay editable; only a new refusal is an error.
func TestUpdateInbound_CoreCheckKeepsABrokenRowEditable(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	stored := mkInbound(t, 20444, model.Tunnel, `{"portMap":{"80":"1.2.3.4"}}`)

	rename := *stored
	rename.Remark = "renamed"
	rename.Settings = `{"portMap": {"80": "1.2.3.4"}, "allowedNetwork": "tcp,udp"}`
	if _, _, err := (&InboundService{}).UpdateInbound(&rename); err != nil {
		t.Fatalf("an edit that leaves the refused value alone: %v", err)
	}

	worse := rename
	worse.Settings = `{"portMap":{"80":"5.6.7.8"}}`
	_, _, err := (&InboundService{}).UpdateInbound(&worse)
	if err == nil || !strings.Contains(err.Error(), "invalid portMap: 5.6.7.8") {
		t.Fatalf("UpdateInbound with another refused value = %v, want the core's reason", err)
	}
	var after model.Inbound
	if err := database.GetDB().First(&after, stored.Id).Error; err != nil {
		t.Fatal(err)
	}
	if after.Remark != "renamed" || strings.Contains(after.Settings, "5.6.7.8") {
		t.Fatalf("stored row = %q %s, want the rename kept and the refused value out", after.Remark, after.Settings)
	}
}

func TestCheckXrayConfig_RefusesATemplateInboundTheCoreRefuses(t *testing.T) {
	setupConflictDB(t)
	template := func(settings string) string {
		return `{"inbounds":[{"tag":"dns-in","listen":"127.0.0.1","port":5353,"protocol":"tunnel","settings":` + settings + `}]}`
	}
	err := (&XraySettingService{}).CheckXrayConfig(template(`{"rewriteAddress":"1.1.1.1","portMap":{"53":"8.8.8.8"}}`))
	if err == nil || !strings.Contains(err.Error(), `"dns-in"`) || !strings.Contains(err.Error(), "invalid portMap: 8.8.8.8") {
		t.Fatalf("CheckXrayConfig = %v, want the tag and the core's reason", err)
	}
	nullUser := `{"inbounds":[{"tag":"tpl","listen":"127.0.0.1","port":5354,"protocol":"trojan","settings":{"Clients":[null]}}]}`
	if err := (&XraySettingService{}).CheckXrayConfig(nullUser); err == nil || !strings.Contains(err.Error(), `"Clients" lists null`) {
		t.Fatalf("CheckXrayConfig with a null client = %v, want a refusal", err)
	}
	if err := (&XraySettingService{}).CheckXrayConfig(template(`{"rewriteAddress":"1.1.1.1","portMap":{"53":"8.8.8.8:53"}}`)); err != nil {
		t.Fatalf("CheckXrayConfig refused an inbound the core takes: %v", err)
	}
}
