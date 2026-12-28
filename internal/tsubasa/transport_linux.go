//go:build linux

package tsubasa

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Non-default wire transports require the Linux raw-socket and TUN privileges
// already expected of the administrator-owned service. Never grant capabilities.
func checkTransportPrerequisites(cfg Config) error {
	if cfg.Server.transport() == "udp" {
		return nil
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil || !hasFakeTCPCapabilities(string(status)) {
		return errors.New("Tsubasa FakeTCP requires effective CAP_NET_ADMIN and CAP_NET_RAW")
	}
	return checkTransportPorts(cfg)
}

func hasFakeTCPCapabilities(status string) bool {
	const required = (1 << 12) | (1 << 13) // Linux CAP_NET_ADMIN and CAP_NET_RAW
	for _, line := range strings.Split(status, "\n") {
		if raw, ok := strings.CutPrefix(line, "CapEff:"); ok {
			caps, err := strconv.ParseUint(strings.TrimSpace(raw), 16, 64)
			return err == nil && caps&required == required
		}
	}
	return false
}

// Probe availability without modifying the host. The child must subsequently
// bind its own port; these listeners are closed before launch.
func checkTransportPorts(cfg Config) error {
	transport := cfg.Server.transport()
	if transport == "udp" {
		return nil
	}
	addr := net.JoinHostPort(cfg.ListenIP, strconv.Itoa(cfg.Port))
	var lc net.ListenConfig
	tcp, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil {
		return fmt.Errorf("Tsubasa TCP port is unavailable: %w", err)
	}
	defer tcp.Close()
	if transport == "auto" {
		udp, err := lc.ListenPacket(context.Background(), "udp", addr)
		if err != nil {
			return fmt.Errorf("Tsubasa UDP port is unavailable: %w", err)
		}
		_ = udp.Close()
	}
	return nil
}

// Confirm the child, not a competing process, owns a TCP listening socket on
// the requested port. Upstream auto may otherwise silently fall back to UDP.
func checkStartedTransport(cfg Config, pid int) error {
	if cfg.Server.transport() == "udp" {
		return nil
	}
	if pid <= 0 {
		return errors.New("Tsubasa FakeTCP process is not running")
	}
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	entries, err := os.ReadDir(filepath.Join(proc, "fd"))
	if err != nil {
		return errors.New("cannot inspect Tsubasa FakeTCP listener ownership")
	}
	owned := make(map[string]bool)
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(proc, "fd", entry.Name()))
		if err != nil {
			continue // a transient socket may have been closed
		}
		if inode, ok := strings.CutPrefix(target, "socket:["); ok && strings.HasSuffix(inode, "]") {
			owned[strings.TrimSuffix(inode, "]")] = true
		}
	}
	owns := func(protocol, state string) bool {
		for _, table := range []string{protocol, protocol + "6"} {
			data, err := os.ReadFile(filepath.Join(proc, "net", table))
			if err != nil {
				continue // IPv6 tables may be unavailable
			}
			if ownsSocketPort(string(data), cfg.Port, state, owned) {
				return true
			}
		}
		return false
	}
	if !owns("tcp", "0A") {
		return errors.New("Tsubasa FakeTCP did not establish its configured TCP listener")
	}
	if cfg.Server.transport() == "auto" && !owns("udp", "07") {
		return errors.New("Tsubasa auto transport did not establish its configured UDP listener")
	}
	return nil
}

func ownsSocketPort(table string, port int, state string, owned map[string]bool) bool {
	for _, line := range strings.Split(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[3] != state || !owned[fields[9]] {
			continue
		}
		if _, raw, ok := strings.Cut(fields[1], ":"); ok {
			n, err := strconv.ParseUint(raw, 16, 16)
			if err == nil && int(n) == port {
				return true
			}
		}
	}
	return false
}
