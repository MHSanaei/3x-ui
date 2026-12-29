package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestBroadTargetedCutoffRequiresXrayVersion261222(t *testing.T) {
	cases := []struct {
		version string
		want    bool
	}{
		{"26.12.22", true},
		{"26.12.23", true},
		{"26.13.0", true},
		{"v26.12.22", true},
		{"27.0.0", true},
		{"26.12.21", false},
		{"26.11.9", false},
		{"25.99.99", false},
		{"Unknown", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := xrayVersionSupportsBroadTargetedCutoff(tc.version); got != tc.want {
			t.Fatalf("version %q capability = %v, want %v", tc.version, got, tc.want)
		}
	}
}

func TestBroadTargetedCutoffCoversAllMultiUserXrayInbounds(t *testing.T) {
	cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{
		{Tag: "vmess", Protocol: "vmess"},
		{Tag: "vless", Protocol: "vless"},
		{Tag: "trojan", Protocol: "trojan"},
		{Tag: "ss", Protocol: "shadowsocks", Settings: json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp","clients":[{"method":"aes-256-gcm","password":"pw","email":"u@test"}]}`)},
		{Tag: "wg", Protocol: "wireguard"},
		{Tag: "hy", Protocol: "hysteria"},
		{Tag: "masque", Protocol: "masque"},
		{Tag: "http", Protocol: "http"},
		{Tag: "mixed", Protocol: "mixed"},
		{Tag: "tunnel", Protocol: "tunnel"},
		{Tag: "tun", Protocol: "tun"},
		{Tag: "openvpn", Protocol: "openvpn"},
		{Tag: "mtproto", Protocol: "mtproto"},
		{Tag: "tuic", Protocol: "tuic"},
		{Tag: "amneziawg", Protocol: "amneziawg"},
	}}
	for _, tag := range []string{"vmess", "vless", "trojan", "ss", "wg", "hy", "masque"} {
		if !runningInboundSupportsTargetedCutoffForCore(cfg, tag, true) {
			t.Fatalf("multi-user inbound %q is not eligible for broad targeted cutoff", tag)
		}
	}
	for _, tag := range []string{"http", "mixed", "tunnel", "tun", "openvpn", "mtproto", "tuic", "amneziawg"} {
		if runningInboundSupportsTargetedCutoffForCore(cfg, tag, true) {
			t.Fatalf("non-Xray-user inbound %q must not use broad Xray cutoff eligibility", tag)
		}
	}
	if !runningInboundSupportsTargetedCutoffForCore(cfg, "ss", false) {
		t.Fatal("plain Shadowsocks must remain eligible on legacy cores")
	}
	if runningInboundSupportsTargetedCutoffForCore(cfg, "vless", false) {
		t.Fatal("legacy core must not claim VLESS targeted cutoff")
	}
}
