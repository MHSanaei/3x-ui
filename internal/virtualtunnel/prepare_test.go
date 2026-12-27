package virtualtunnel

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func TestPrepareWritesOpenVPNConfig(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	dir := t.TempDir()
	tunnel := &model.VirtualTunnel{Id: 1, Name: "openvpn", Protocol: ProtocolOpenVPN, Config: `{"port":11940,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16","dnsServers":"1.1.1.1"}`}
	spec, err := prepareOpenVPN(tunnel, dir)
	if err != nil {
		t.Fatalf("prepareOpenVPN: %v", err)
	}
	if !fileExists(filepath.Join(dir, "server.conf")) {
		t.Fatal("server.conf was not written")
	}
	if spec.Command != "openvpn" {
		t.Fatalf("command = %q, want openvpn", spec.Command)
	}
	if spec.WorkDir != dir {
		t.Fatalf("workdir = %q, want %q", spec.WorkDir, dir)
	}
}

func TestPrepareOpenVPNCreatesPKI(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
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

func TestPrepareOpenVPNAddsManagementSocket(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	dir := t.TempDir()
	tunnel := &model.VirtualTunnel{Id: 7, Protocol: ProtocolOpenVPN, Config: `{}`}
	if _, err := prepareOpenVPN(tunnel, dir); err != nil {
		t.Fatalf("prepareOpenVPN: %v", err)
	}
	conf, err := os.ReadFile(filepath.Join(dir, "server.conf"))
	if err != nil {
		t.Fatal(err)
	}
	want := "management " + openVPNManagementSocketPath(dir) + " unix"
	if !strings.Contains(string(conf), want) {
		t.Fatalf("server.conf missing %q:\n%s", want, conf)
	}
}

func TestPrepareRejectsBadSettings(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	cases := []struct {
		name   string
		config string
	}{
		{"bad json", `{"port":`},
		{"bad port", `{"port":70000}`},
		{"bad transport", `{"transport":"sctp"}`},
		{"bad pool", `{"ipv4PoolCidr":"nope"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tunnel := &model.VirtualTunnel{Id: 1, Protocol: ProtocolOpenVPN, Config: tc.config}
			if _, err := prepareOpenVPN(tunnel, t.TempDir()); err == nil {
				t.Fatal("invalid settings accepted")
			}
		})
	}
}

func TestPrepareWritesClientCredentials(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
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
}

func TestPrepareOpenVPNFlushesStatusEverySecond(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	dir := t.TempDir()
	tunnel := &model.VirtualTunnel{Id: 3, Protocol: ProtocolOpenVPN, Config: `{}`}
	if _, err := prepareOpenVPN(tunnel, dir); err != nil {
		t.Fatalf("prepareOpenVPN: %v", err)
	}
	conf, err := os.ReadFile(filepath.Join(dir, "server.conf"))
	if err != nil {
		t.Fatal(err)
	}
	want := "status " + filepath.Join(dir, "status.log") + " 1"
	if !strings.Contains(string(conf), want+"\n") {
		t.Fatalf("server.conf missing %q:\n%s", want, conf)
	}
}
