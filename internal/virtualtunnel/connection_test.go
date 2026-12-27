package virtualtunnel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestConnectionForOpenVPNIncludesDownloadableProfile(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	dir := t.TempDir()
	inbound := &model.Inbound{Id: 41, Tag: "in-1194-openvpn", Remark: "Office VPN", Protocol: model.OpenVPN, Port: 1194, Enable: true, Settings: `{"transport":"tcp","ipv4PoolCidr":"10.66.0.0/16"}`}
	client := model.Client{Email: "alice@example.test", Password: "s3cret-Pass"}
	if _, err := prepareOpenVPN(&model.VirtualTunnel{Id: inbound.Id, Protocol: ProtocolOpenVPN, Config: inbound.Settings}, dir); err != nil {
		t.Fatalf("prepareOpenVPN: %v", err)
	}
	got, err := connectionFor(inbound, client, "vpn.example.test", dir)
	if err != nil {
		t.Fatalf("connectionFor: %v", err)
	}
	if got.Protocol != "openvpn" || got.Server != "vpn.example.test" || got.Port != 1194 || got.Transport != "tcp" {
		t.Fatalf("connection = %+v", got)
	}
	if got.Username != client.Email || got.Password != client.Password {
		t.Fatalf("credentials = %q / %q", got.Username, got.Password)
	}
	ca, _ := os.ReadFile(filepath.Join(dir, "ca.crt"))
	key, _ := os.ReadFile(filepath.Join(dir, "ta.key"))
	for _, wanted := range []string{
		"remote vpn.example.test 1194\n", "proto tcp\n",
		"<ca>\n" + strings.TrimSpace(string(ca)) + "\n</ca>",
		"<tls-crypt>\n" + strings.TrimSpace(string(key)) + "\n</tls-crypt>",
		"<auth-user-pass>\nalice@example.test\ns3cret-Pass\n</auth-user-pass>",
		"remote-cert-tls server",
	} {
		if !strings.Contains(got.Config, wanted) {
			t.Fatalf("OpenVPN profile missing %q\n%s", wanted, got.Config)
		}
	}
	if got.ConfigFilename != "Office VPN - alice@example.test.ovpn" {
		t.Fatalf("ConfigFilename = %q", got.ConfigFilename)
	}
	if strings.Contains(got.Config, "PRIVATE KEY") {
		t.Fatal("OpenVPN profile leaked server private key material")
	}
}

func TestResolveServerAddressHonorsInboundStrategy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inbound model.Inbound
		want    string
	}{
		{"custom", model.Inbound{ShareAddrStrategy: "custom", ShareAddr: "vpn.example.com", Listen: "203.0.113.4"}, "vpn.example.com"},
		{"listen", model.Inbound{ShareAddrStrategy: "listen", ShareAddr: "ignored.example.com", Listen: "203.0.113.4"}, "203.0.113.4"},
		{"wildcard falls back", model.Inbound{ShareAddrStrategy: "custom", ShareAddr: "", Listen: "0.0.0.0"}, "panel.example.com"},
		{"loopback ignored", model.Inbound{Listen: "127.0.0.1"}, "panel.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveServerAddress(&tc.inbound, "panel.example.com"); got != tc.want {
				t.Fatalf("ResolveServerAddress = %q, want %q", got, tc.want)
			}
		})
	}
}
