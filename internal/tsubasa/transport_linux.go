//go:build linux

package tsubasa

import (
	"context"
	"errors"
	"fmt"
	"io"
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
		return checkTransportPorts(cfg)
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
	first, last, err := ListenPortRange(cfg.Port, cfg.Server)
	if err != nil {
		return err
	}
	transport := cfg.Server.transport()
	carry := cfg.Carry != nil && cfg.Carry.Enabled
	if transport == "udp" && first == last && !carry {
		return nil // unchanged legacy behavior
	}
	// Hold every socket until all requested ports have been checked. Their
	// protocol and address scope follows the conservative reservation rule.
	var held []io.Closer
	defer func() {
		for _, listener := range held {
			_ = listener.Close()
		}
	}()
	var lc net.ListenConfig
	holdUDP := func(port int) error {
		addr := net.JoinHostPort(cfg.ListenIP, strconv.Itoa(port))
		udp, err := lc.ListenPacket(context.Background(), "udp", addr)
		if err != nil {
			return fmt.Errorf("Tsubasa UDP port %d is unavailable: %w", port, err)
		}
		held = append(held, udp)
		return nil
	}
	for port := first; port <= last; port++ {
		addr := net.JoinHostPort(cfg.ListenIP, strconv.Itoa(port))
		if transport == "faketcp" || transport == "auto" {
			tcp, err := lc.Listen(context.Background(), "tcp", addr)
			if err != nil {
				return fmt.Errorf("Tsubasa TCP port %d is unavailable: %w", port, err)
			}
			held = append(held, tcp)
		}
		if transport == "udp" || transport == "auto" {
			if err := holdUDP(port); err != nil {
				return err
			}
		}
	}
	if carry {
		first, last, err := cfg.Carry.PortRange()
		if err != nil {
			return err
		}
		for port := first; port <= last; port++ {
			if err := holdUDP(port); err != nil {
				return err
			}
		}
	}
	return nil
}

// Confirm the child, not a competing process, owns every applicable socket
// in the requested range. Upstream auto may otherwise fall back to UDP.
func checkStartedTransport(cfg Config, pid int) error {
	first, last, err := ListenPortRange(cfg.Port, cfg.Server)
	if err != nil {
		return err
	}
	transport := cfg.Server.transport()
	if pid <= 0 {
		return errors.New("Tsubasa process is not running")
	}
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	entries, err := os.ReadDir(filepath.Join(proc, "fd"))
	if err != nil {
		return errors.New("cannot inspect Tsubasa listener ownership")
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
	// Read each procfs table just once. All ports must be owned in at least
	// one family; a configured IPv4/IPv6 address is enforced by the child.
	tablesByProtocol := make(map[string][]string)
	ownsAll := func(protocol, state string, first, last int) bool {
		tables, read := tablesByProtocol[protocol]
		if !read {
			for _, table := range []string{protocol, protocol + "6"} {
				data, err := os.ReadFile(filepath.Join(proc, "net", table))
				if err == nil {
					tables = append(tables, string(data))
				}
			}
			tablesByProtocol[protocol] = tables
		}
		for port := first; port <= last; port++ {
			found := false
			for _, data := range tables {
				if ownsSocketPort(data, port, state, owned) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	if (transport == "faketcp" || transport == "auto") && !ownsAll("tcp", "0A", first, last) {
		return errors.New("Tsubasa did not establish every configured TCP listener")
	}
	if (transport == "udp" || transport == "auto") && !ownsAll("udp", "07", first, last) {
		return errors.New("Tsubasa did not establish every configured UDP listener")
	}
	if cfg.Carry != nil && cfg.Carry.Enabled {
		first, last, err := cfg.Carry.PortRange()
		if err != nil {
			return err
		}
		if !ownsAll("udp", "07", first, last) {
			return errors.New("Tsubasa did not establish every configured carry UDP listener")
		}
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
