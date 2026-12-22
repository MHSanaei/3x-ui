package virtualtunnel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestConnectionForOpenVPNIncludesDownloadableProfile(t *testing.T) {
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
	if got.ConfigFilename != "openvpn-41.ovpn" {
		t.Fatalf("ConfigFilename = %q", got.ConfigFilename)
	}
	if strings.Contains(got.Config, "PRIVATE KEY") {
		t.Fatal("OpenVPN profile leaked server private key material")
	}
}

func TestConnectionForOtherProtocolsExposesConnectionData(t *testing.T) {
	client := model.Client{Email: "alice@example.test", Password: "s3cret-Pass"}
	cases := []struct {
		protocol  model.Protocol
		port      int
		settings  string
		wantPSK   string
		wantTrans string
		wantCA    bool
		wantId    string
	}{
		{model.L2TP, 1701, `{"ipsecPsk":"l2tp-key"}`, "l2tp-key", "udp", false, ""},
		{model.PPTP, 1723, `{}`, "", "tcp", false, ""},
		{model.IKEv2, 500, `{"serverIdentity":"ike.example.test"}`, "", "udp", true, "ike.example.test"},
		{model.AnyConnect, 4443, `{}`, "", "tcp+udp", true, ""},
	}
	for _, tc := range cases {
		t.Run(string(tc.protocol), func(t *testing.T) {
			dir := t.TempDir()
			if tc.protocol == model.AnyConnect {
				if err := ensurePKI(dir); err != nil {
					t.Fatalf("ensurePKI: %v", err)
				}
			}
			ib := &model.Inbound{Id: 7, Tag: "vpn-in", Remark: "Family VPN", Protocol: tc.protocol, Port: tc.port, Enable: true, Settings: tc.settings}
			got, err := connectionFor(ib, client, "203.0.113.10", dir)
			if err != nil {
				t.Fatalf("connectionFor: %v", err)
			}
			if got.Protocol != string(tc.protocol) || got.Server != "203.0.113.10" || got.Port != tc.port {
				t.Fatalf("connection = %+v", got)
			}
			if got.PSK != tc.wantPSK || got.Transport != tc.wantTrans {
				t.Fatalf("PSK/transport = %q / %q, want %q / %q", got.PSK, got.Transport, tc.wantPSK, tc.wantTrans)
			}
			if got.ServerIdentity != tc.wantId {
				t.Fatalf("ServerIdentity = %q, want %q", got.ServerIdentity, tc.wantId)
			}
			if got.Username != client.Email || got.Password != client.Password {
				t.Fatalf("credentials = %q / %q", got.Username, got.Password)
			}
			if tc.wantCA && !strings.Contains(got.CA, "BEGIN CERTIFICATE") {
				t.Fatalf("CA = %q", got.CA)
			}
			if !tc.wantCA && got.CA != "" {
				t.Fatalf("unexpected CA = %q", got.CA)
			}
			if got.Config != "" {
				t.Fatalf("unexpected config for %s", tc.protocol)
			}
		})
	}
}

func TestConnectionForDefaultPSKMatchesPreparedSecrets(t *testing.T) {
	client := model.Client{Email: "alice@example.test", Password: "s3cret-Pass"}
	got, err := connectionFor(&model.Inbound{Id: 3, Protocol: model.L2TP, Port: 1701, Settings: `{}`}, client, "vpn.example.test", t.TempDir())
	if err != nil {
		t.Fatalf("l2tp: %v", err)
	}
	if got.PSK != defaultL2TPPSK {
		t.Fatalf("l2tp PSK = %q, want %q", got.PSK, defaultL2TPPSK)
	}
}

func TestConnectionForIKEv2ExposesCAAndServerIdentityWithoutPSK(t *testing.T) {
	dir := t.TempDir()
	inbound := &model.Inbound{Id: 8, Tag: "ike-in", Protocol: model.IKEv2, Port: 500, Enable: true, Settings: `{"serverIdentity":"vpn.example.test"}`}
	client := model.Client{Email: "alice@example.test", Password: "s3cret-Pass"}
	got, err := connectionFor(inbound, client, "203.0.113.10", dir)
	if err != nil {
		t.Fatalf("connectionFor: %v", err)
	}
	if got.PSK != "" {
		t.Fatalf("IKEv2 PSK = %q, want empty for EAP auth", got.PSK)
	}
	if got.ServerIdentity != "vpn.example.test" {
		t.Fatalf("ServerIdentity = %q", got.ServerIdentity)
	}
	if !strings.Contains(got.CA, "BEGIN CERTIFICATE") {
		t.Fatalf("CA = %q", got.CA)
	}
	cert, err := readCertificate(filepath.Join(dir, "server.crt"))
	if err != nil {
		t.Fatalf("read server certificate: %v", err)
	}
	if cert.Subject.CommonName != "vpn.example.test" {
		t.Fatalf("server certificate CN = %q", cert.Subject.CommonName)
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
