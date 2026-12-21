package virtualtunnel

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestParsePool(t *testing.T) {
	p, err := parsePool("10.66.5.0/16")
	if err != nil {
		t.Fatalf("parsePool: %v", err)
	}
	if got := p.Network.String(); got != "10.66.0.0" {
		t.Fatalf("network = %s", got)
	}
	if got := p.maskString(); got != "255.255.0.0" {
		t.Fatalf("mask = %s", got)
	}
	if got := p.First.String(); got != "10.66.0.1" {
		t.Fatalf("first = %s", got)
	}
	if got := p.Last.String(); got != "10.66.255.254" {
		t.Fatalf("last = %s", got)
	}
	if _, err := parsePool("not-a-cidr"); err == nil {
		t.Fatal("invalid CIDR accepted")
	}
	if _, err := parsePool("2001:db8::/64"); err == nil {
		t.Fatal("IPv6 pool accepted")
	}
}

func TestPrepareWritesConfigs(t *testing.T) {
	cases := []struct {
		name, protocol, config, wantFile, wantCommand string
	}{
		{
			name:     "openvpn",
			protocol: ProtocolOpenVPN,
			config:   `{"port":11940,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16","dnsServers":"1.1.1.1"}`,
			wantFile: "server.conf",
			wantCommand: "openvpn",
		},
		{
			name:     "pptp",
			protocol: ProtocolPPTP,
			config:   `{"ipv4PoolCidr":"10.68.0.0/24","dnsServers":"1.1.1.1","username":"u","password":"p"}`,
			wantFile: "pptpd.conf",
			wantCommand: "pptpd",
		},
		{
			name:     "l2tp",
			protocol: ProtocolL2TP,
			config:   `{"ipv4PoolCidr":"10.67.0.0/16","dnsServers":"1.1.1.1","username":"u","password":"p","ipsecPsk":"k"}`,
			wantFile: "xl2tpd.conf",
		},
		{
			name:     "ikev2",
			protocol: ProtocolIKEv2,
			config:   `{"ipv4PoolCidr":"10.70.0.0/16","dnsServers":"1.1.1.1","username":"u","password":"p","psk":"k"}`,
			wantFile: "swanctl.conf",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tunnel := &model.VirtualTunnel{Id: 1, Name: tc.name, Protocol: tc.protocol, Config: tc.config}
			var (
				spec *Spec
				err  error
			)
			switch tc.protocol {
			case ProtocolOpenVPN:
				spec, err = prepareOpenVPN(tunnel, dir)
			case ProtocolPPTP:
				spec, err = preparePPTP(tunnel, dir)
			case ProtocolL2TP:
				spec, err = prepareL2TP(tunnel, dir)
			case ProtocolIKEv2:
				spec, err = prepareIKEv2(tunnel, dir)
			}
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			if fileExists(filepath.Join(dir, tc.wantFile)) == false {
				t.Fatalf("%s was not written", tc.wantFile)
			}
			if tc.wantCommand != "" && spec.Command != tc.wantCommand {
				t.Fatalf("command = %q, want %q", spec.Command, tc.wantCommand)
			}
			if spec.WorkDir != dir {
				t.Fatalf("workdir = %q, want %q", spec.WorkDir, dir)
			}
		})
	}
}

func TestPrepareOpenVPNCreatesPKI(t *testing.T) {
	dir := t.TempDir()
	tunnel := &model.VirtualTunnel{Id: 1, Protocol: ProtocolOpenVPN, Config: `{}`}
	if _, err := prepareOpenVPN(tunnel, dir); err != nil {
		t.Fatalf("prepareOpenVPN: %v", err)
	}
	for _, name := range []string{"ca.crt", "ca.key", "server.crt", "server.key", "ta.key", "server.conf"} {
		if !fileExists(filepath.Join(dir, name)) {
			t.Fatalf("%s missing", name)
		}
	}
}

func TestPrepareRejectsBadSettings(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		config   string
	}{
		{"bad json", ProtocolOpenVPN, `{"port":`},
		{"bad port", ProtocolOpenVPN, `{"port":70000}`},
		{"bad pool", ProtocolPPTP, `{"ipv4PoolCidr":"nope","username":"u","password":"p"}`},
		{"missing credentials", ProtocolPPTP, `{"ipv4PoolCidr":"10.0.0.0/24"}`},
		{"pptp pool too wide", ProtocolPPTP, `{"ipv4PoolCidr":"10.0.0.0/16","username":"u","password":"p"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tunnel := &model.VirtualTunnel{Id: 1, Protocol: tc.protocol, Config: tc.config}
			var err error
			switch tc.protocol {
			case ProtocolOpenVPN:
				_, err = prepareOpenVPN(tunnel, t.TempDir())
			default:
				_, err = preparePPTP(tunnel, t.TempDir())
			}
			if err == nil {
				t.Fatal("invalid settings accepted")
			}
		})
	}
}

func TestPrepareAnyConnectRequiresOcserv(t *testing.T) {
	if _, err := exec.LookPath("ocpasswd"); err != nil {
		t.Skip("ocpasswd is not installed")
	}
	tunnel := &model.VirtualTunnel{
		Id:       1,
		Protocol: ProtocolAnyConnect,
		Config:   `{"port":44430,"ipv4PoolCidr":"10.71.0.0/16","dnsServers":"1.1.1.1","username":"u","password":"p"}`,
	}
	dir := t.TempDir()
	spec, err := prepareAnyConnect(tunnel, dir)
	if err != nil {
		t.Fatalf("prepareAnyConnect: %v", err)
	}
	if spec.Command != "ocserv" || !fileExists(filepath.Join(dir, "ocserv.conf")) {
		t.Fatalf("unexpected spec %+v", spec)
	}
}

func TestDeleteRemovesTunnelFiles(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	t.Chdir(t.TempDir())
	tunnel := &model.VirtualTunnel{
		Name:     "cleanup",
		Protocol: ProtocolPPTP,
		Config:   `{"ipv4PoolCidr":"10.68.0.0/24","username":"u","password":"p"}`,
	}
	if err := Create(tunnel); err != nil {
		t.Fatalf("Create: %v", err)
	}
	dir := tunnelDir(tunnel.Id)
	if !fileExists(filepath.Join(dir, "pptpd.conf")) {
		t.Fatal("config file was not written")
	}
	if err := Delete(tunnel.Id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if fileExists(dir) {
		t.Fatal("tunnel files survived delete")
	}
}
