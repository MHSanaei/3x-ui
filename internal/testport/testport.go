// Package testport reserves ports for tests whose fixture binds them later. A port is
// probed on every address, since an inbound without a listen address binds them all.
package testport

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

var (
	mu           sync.Mutex
	held         = map[int]struct{}{}
	listenConfig net.ListenConfig
)

// TCP returns a TCP port that stays the caller's until its test ends.
func TCP(tb testing.TB) int {
	tb.Helper()
	return reserve(tb, probeTCP)
}

// UDP returns a UDP port that stays the caller's until its test ends.
func UDP(tb testing.TB) int {
	tb.Helper()
	return reserve(tb, probeUDP)
}

// TCPAndUDP returns one port free for both protocols, for a listener pair on one number.
func TCPAndUDP(tb testing.TB) int {
	tb.Helper()
	return reserve(tb, probeTCPAndUDP)
}

// reserve skips a port this process still holds: Linux hands a released port straight
// back about once in 7000 calls, and one fixture's core then binds the same port twice.
func reserve(tb testing.TB, probe func() (int, error)) int {
	tb.Helper()
	for range 64 {
		port, err := probe()
		if err != nil {
			tb.Fatalf("reserve a port: %v", err)
		}
		mu.Lock()
		_, taken := held[port]
		if !taken {
			held[port] = struct{}{}
		}
		mu.Unlock()
		if taken {
			continue
		}
		// Released with the test, or a long -count run holds every port the kernel can offer.
		tb.Cleanup(func() {
			mu.Lock()
			delete(held, port)
			mu.Unlock()
		})
		return port
	}
	tb.Fatalf("no port left that this test process does not already hold")
	return 0
}

func probeTCP() (int, error) { return probe(kernelPort("tcp"), "tcp") }

func probeUDP() (int, error) { return probe(kernelPort("udp"), "udp") }

// A port free for TCP can be taken, or excluded on Windows, for UDP.
func probeTCPAndUDP() (int, error) { return probe(kernelPort("tcp"), "tcp", "udp") }

// BSD offers ports in order, so a run of numbers held on loopback costs one draw each:
// the cap has to outlast such a run, not one stray collision.
const probeDraws = 1024

// probe keeps the first drawn port that binds on the wildcard address and on loopback:
// Linux refuses a wildcard bind over any held address, BSD only over a held wildcard one.
func probe(draw func() (int, error), networks ...string) (int, error) {
	for range probeDraws {
		port, err := draw()
		if err != nil {
			return 0, err
		}
		if bindsOnEveryAddress(port, networks) {
			return port, nil
		}
	}
	return 0, errors.New("no port free on every address for " + strings.Join(networks, " and "))
}

func kernelPort(network string) func() (int, error) {
	return func() (int, error) {
		port, release, err := bind(network, ":0")
		if err != nil {
			return 0, err
		}
		release()
		return port, nil
	}
}

func bindsOnEveryAddress(port int, networks []string) bool {
	for _, network := range networks {
		for _, host := range []string{"", "127.0.0.1"} {
			_, release, err := bind(network, net.JoinHostPort(host, strconv.Itoa(port)))
			if err != nil {
				return false
			}
			release()
		}
	}
	return true
}

func bind(network, address string) (port int, release func(), err error) {
	if network == "udp" {
		conn, err := listenConfig.ListenPacket(context.Background(), network, address)
		if err != nil {
			return 0, nil, err
		}
		return conn.LocalAddr().(*net.UDPAddr).Port, func() { _ = conn.Close() }, nil
	}
	listener, err := listenConfig.Listen(context.Background(), network, address)
	if err != nil {
		return 0, nil, err
	}
	return listener.Addr().(*net.TCPAddr).Port, func() { _ = listener.Close() }, nil
}
