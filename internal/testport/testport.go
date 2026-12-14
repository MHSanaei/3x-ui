// Package testport reserves loopback ports for tests whose fixture binds them later.
package testport

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"
	"testing"
)

var (
	mu           sync.Mutex
	held         = map[int]struct{}{}
	listenConfig net.ListenConfig
)

// TCP returns a loopback TCP port that stays the caller's until its test ends.
func TCP(tb testing.TB) int {
	tb.Helper()
	return reserve(tb, probeTCP)
}

// UDP returns a loopback UDP port that stays the caller's until its test ends.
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
			tb.Fatalf("reserve a loopback port: %v", err)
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
	tb.Fatalf("no loopback port left that this test process does not already hold")
	return 0
}

func probeTCP() (int, error) {
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func probeUDP() (int, error) {
	conn, err := listenConfig.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).Port, nil
}

// A port free for TCP can be taken, or excluded on Windows, for UDP.
func probeTCPAndUDP() (int, error) {
	for range 20 {
		listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := listener.Addr().(*net.TCPAddr).Port
		conn, err := listenConfig.ListenPacket(context.Background(), "udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		_ = listener.Close()
		if err == nil {
			_ = conn.Close()
			return port, nil
		}
	}
	return 0, errors.New("no loopback port free for both TCP and UDP")
}
