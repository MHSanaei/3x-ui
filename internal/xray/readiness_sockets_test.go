package xray

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestReadinessChecksOwnedTCPUDPAndUnixSockets(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux socket ownership fixture")
	}
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	path := filepath.Join(t.TempDir(), "listener.sock")
	unix, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close()

	targets := []readinessTarget{
		{tag: "tcp", network: "tcp", listener: readinessListener{address: "127.0.0.1", port: uint32(tcp.Addr().(*net.TCPAddr).Port)}},
		{tag: "udp", network: "udp", listener: readinessListener{address: "127.0.0.1", port: uint32(udp.LocalAddr().(*net.UDPAddr).Port)}},
		{tag: "unix", network: "unix", listener: readinessListener{address: path}},
	}
	if err := checkLaunchSockets(t.Context(), os.Getpid(), targets); err != nil {
		t.Fatal(err)
	}
	targets[1].network = "tcp"
	if err := checkLaunchSockets(t.Context(), os.Getpid(), targets); err == nil {
		t.Fatal("a UDP socket satisfied TCP readiness")
	}
}
