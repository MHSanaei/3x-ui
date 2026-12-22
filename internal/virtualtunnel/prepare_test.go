package virtualtunnel

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
			name:        "openvpn",
			protocol:    ProtocolOpenVPN,
			config:      `{"port":11940,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16","dnsServers":"1.1.1.1"}`,
			wantFile:    "server.conf",
			wantCommand: "openvpn",
		},
		{
			name:        "pptp",
			protocol:    ProtocolPPTP,
			config:      `{"ipv4PoolCidr":"10.68.0.0/24","dnsServers":"1.1.1.1","username":"u","password":"p"}`,
			wantFile:    "pptpd.conf",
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

func TestPrepareWritesClientCredentials(t *testing.T) {
	dir := t.TempDir()
	tunnel := &model.VirtualTunnel{
		Id:       1,
		Protocol: ProtocolOpenVPN,
		Config:   `{"port":1194,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`,
		Clients:  []model.TunnelClient{{Email: "alice@example.test", Password: "s3cret-Pass"}},
	}
	if _, err := prepareOpenVPN(tunnel, dir); err != nil {
		t.Fatalf("prepareOpenVPN: %v", err)
	}
	users, err := os.ReadFile(filepath.Join(dir, "users.tsv"))
	if err != nil {
		t.Fatalf("read users.tsv: %v", err)
	}
	if string(users) != "alice@example.test\ts3cret-Pass\n" {
		t.Fatalf("users.tsv = %q", users)
	}
	conf, err := os.ReadFile(filepath.Join(dir, "server.conf"))
	if err != nil {
		t.Fatalf("read server.conf: %v", err)
	}
	for _, wanted := range []string{"auth-user-pass-verify", "verify-client-cert none", "username-as-common-name"} {
		if !strings.Contains(string(conf), wanted) {
			t.Fatalf("server.conf missing %q", wanted)
		}
	}
	authInfo, err := os.Stat(filepath.Join(dir, "auth.sh"))
	if err != nil || (runtime.GOOS != "windows" && authInfo.Mode()&0o100 == 0) {
		t.Fatalf("auth.sh is not executable: %v", err)
	}

	pptpDir := t.TempDir()
	pptp := &model.VirtualTunnel{
		Id:       2,
		Protocol: ProtocolPPTP,
		Config:   `{"ipv4PoolCidr":"10.68.0.0/24"}`,
		Clients:  []model.TunnelClient{{Email: "bob@example.test", Password: "another-Pass"}},
	}
	if _, err := preparePPTP(pptp, pptpDir); err != nil {
		t.Fatalf("preparePPTP: %v", err)
	}
	pptpdConf, _ := os.ReadFile(filepath.Join(pptpDir, "pptpd.conf"))
	if !strings.Contains(string(pptpdConf), "remoteip 10.68.0.10-210") {
		t.Fatalf("pptpd.conf remoteip = %s", string(pptpdConf))
	}
	secrets, _ := os.ReadFile(filepath.Join(pptpDir, "chap-secrets"))
	if !strings.Contains(string(secrets), "bob@example.test pptpd another-Pass *") {
		t.Fatalf("chap-secrets = %q", string(secrets))
	}
}

func TestAnyConnectConfigAllowsPasswordOnlyClients(t *testing.T) {
	p, err := parsePool("10.71.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	cfg := anyConnectConfig{baseConfig: baseConfig{Port: 44430, DNSServers: "1.1.1.1"}}
	lines := ocservConfigLines(cfg, "/tmp/x", "/tmp/x/ocpasswd", p)
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"run-as-user = root",
		"run-as-group = root",
		"ipv4-network = 10.71.0.0",
		"route = default",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ocserv config missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "verify-client-cert") {
		t.Fatalf("ocserv 1.2.4 rejects verify-client-cert:\n%s", joined)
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
