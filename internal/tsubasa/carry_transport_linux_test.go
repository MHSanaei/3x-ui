package tsubasa

import (
	"net"
	"os"
	"strconv"
	"testing"
)

func TestCarryRangeListenerOwnershipAndConflict(t *testing.T) {
	bind := func(port int) (net.PacketConn, int, error) {
		l, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			return nil, 0, err
		}
		return l, l.LocalAddr().(*net.UDPAddr).Port, nil
	}
	var first, last net.PacketConn
	var end int
	for attempt := 0; attempt < 32; attempt++ {
		l, port, err := bind(0)
		if err != nil {
			t.Fatal(err)
		}
		if port < 2 {
			_ = l.Close()
			continue
		}
		f, _, err := bind(port - 1)
		if err != nil {
			_ = l.Close()
			continue
		}
		first, last, end = f, l, port
		break
	}
	if first == nil || last == nil {
		t.Fatal("could not create adjacent UDP fixture")
	}
	defer first.Close()
	defer last.Close()
	main, port, err := bind(0)
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	cfg := Config{ListenIP: "127.0.0.1", Port: port, Carry: &CarryOptions{Enabled: true, Port: end - 1, PortEnd: &end, Password: "isolated-test-carry-password"}}
	if err := checkStartedTransport(cfg, os.Getpid()); err != nil {
		t.Fatal("owned primary and carry range not found")
	}
	_ = last.Close()
	if err := checkStartedTransport(cfg, os.Getpid()); err == nil {
		t.Fatal("missing carry listener treated as ready")
	}
	last, _, err = bind(end)
	if err != nil {
		t.Fatal(err)
	}
	defer last.Close()
	_ = main.Close()
	_ = first.Close()
	if err := checkTransportPorts(cfg); err == nil {
		t.Fatal("carry last port conflict missed")
	}
	for _, p := range []int{port, end - 1} {
		l, _, err := bind(p)
		if err != nil {
			t.Fatal("preflight socket retained after carry collision")
		}
		_ = l.Close()
	}
	_ = last.Close()
	if err := checkTransportPorts(cfg); err != nil {
		t.Fatal("free primary and carry ports not accepted")
	}
}
