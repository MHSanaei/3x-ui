package testport

import (
	"context"
	"runtime"
	"strconv"
	"testing"
)

func TestReserveSkipsAPortTheProcessStillHolds(t *testing.T) {
	kernel := []int{41001, 41001, 41002}
	probe := func() (int, error) {
		port := kernel[0]
		kernel = kernel[1:]
		return port, nil
	}
	first, second := reserve(t, probe), reserve(t, probe)
	if first != 41001 || second != 41002 {
		t.Fatalf("reserved %d then %d, want 41001 then 41002: a port the kernel repeats must not be handed out twice", first, second)
	}
}

func TestReserveFreesAPortWhenItsTestEnds(t *testing.T) {
	probe := func() (int, error) { return 41003, nil }
	for _, name := range []string{"first holder", "next holder"} {
		t.Run(name, func(t *testing.T) {
			if got := reserve(t, probe); got != 41003 {
				t.Fatalf("reserved %d, want 41003", got)
			}
		})
	}
}

// An inbound without a listen address binds every address, so a port held on another one stops
// the core. Few held sockets, many draws: holding thousands would starve parallel packages.
func TestReservedPortIsFreeOnEveryAddress(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux answers on 127.0.0.2 without configuration")
	}
	cases := []struct {
		name     string
		reserve  func(testing.TB) int
		networks []string
	}{
		{"TCP", TCP, []string{"tcp"}},
		{"UDP", UDP, []string{"udp"}},
		{"TCPAndUDP", TCPAndUDP, []string{"tcp", "udp"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, network := range tc.networks {
				for range 200 {
					release, err := bind(network, "127.0.0.2:0")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(release)
				}
			}
			for range 2000 {
				port := tc.reserve(t)
				for _, network := range tc.networks {
					release, err := bind(network, ":"+strconv.Itoa(port))
					if err != nil {
						t.Fatalf("%s() = %d, which a %s bind on every address refuses: %v", tc.name, port, network, err)
					}
					release()
				}
			}
		})
	}
}

func bind(network, address string) (func(), error) {
	if network == "udp" {
		conn, err := listenConfig.ListenPacket(context.Background(), network, address)
		if err != nil {
			return nil, err
		}
		return func() { _ = conn.Close() }, nil
	}
	listener, err := listenConfig.Listen(context.Background(), network, address)
	if err != nil {
		return nil, err
	}
	return func() { _ = listener.Close() }, nil
}
