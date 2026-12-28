//go:build linux

package tsubasa

import (
	"net"
	"os"
	"testing"
)

func TestFakeTCPCapabilities(t *testing.T) {
	for _, tt := range []struct {
		status string
		want   bool
	}{
		{"CapEff:\t0000000000003000\n", true},
		{"CapEff:\t0000000000002000\n", false},
		{"CapEff:\t0000000000001000\n", false},
		{"CapEff:\tbad-hex\n", false},
		{"CapBnd:\t0000000000003000\n", false},
	} {
		if got := hasFakeTCPCapabilities(tt.status); got != tt.want {
			t.Errorf("capability validation=%v want=%v for %q", got, tt.want, tt.status)
		}
	}
}

func TestFakeTCPListenerOwnership(t *testing.T) {
	const entry = "   0: 0100007F:3BC4 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 123456 1"
	owned := map[string]bool{"123456": true}
	if !ownsSocketPort(entry, 15300, "0A", owned) || ownsSocketPort(entry, 15301, "0A", owned) ||
		ownsSocketPort(entry, 15300, "0A", map[string]bool{}) ||
		ownsSocketPort("malformed", 15300, "0A", owned) {
		t.Fatal("TCP ownership matching failed")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	cfg := Config{ListenIP: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, Server: &ServerOptions{Transport: "faketcp"}}
	if err = checkStartedTransport(cfg, os.Getpid()); err != nil {
		t.Fatalf("owned listening socket not found: %v", err)
	}
	cfg.Server.Transport = "auto"
	if err = checkStartedTransport(cfg, os.Getpid()); err == nil {
		t.Fatal("auto treated TCP-only listener as ready")
	}
	if err = checkTransportPorts(cfg); err == nil {
		t.Fatal("TCP conflict missed")
	}
	_ = l.Close()
	if err = checkStartedTransport(cfg, os.Getpid()); err == nil {
		t.Fatal("absence of child TCP listener treated as auto-ready")
	}
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	cfg.Port = u.LocalAddr().(*net.UDPAddr).Port
	if err = checkTransportPorts(cfg); err == nil {
		t.Fatal("UDP conflict missed in auto")
	}
	cfg.Server.Transport = "faketcp"
	if err = checkTransportPorts(cfg); err != nil {
		t.Fatalf("UDP-only conflict affects TCP-only mode: %v", err)
	}
}
