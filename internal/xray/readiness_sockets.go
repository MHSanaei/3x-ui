package xray

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	socketstat "github.com/shirou/gopsutil/v4/net"
)

func readinessSocketNetwork(inbound *InboundConfig, listener readinessListener) string {
	// These create a device rather than a proxyman socket. WireGuard can
	// delegate the UDP listener to the kernel; its user-manager check remains.
	switch inbound.Protocol {
	case "tun", "wireguard":
		return ""
	}
	if strings.HasPrefix(listener.address, "/") || strings.HasPrefix(listener.address, "@") {
		return "unix"
	}
	switch listener.transport {
	case "mkcp", "masque", "hysteria":
		return "udp"
	case "splithttp", "xdrive":
		// XHTTP can start TCP, HTTP/3 or both from its TLS settings.
		return "either"
	case "tcp":
		var settings struct{ Network string }
		if json.Unmarshal(inbound.Settings, &settings) == nil {
			switch inbound.Protocol {
			case "tunnel", "dokodemo-door", "shadowsocks":
				switch settings.Network {
				case "udp", "tcp,udp", "udp,tcp":
					return settings.Network
				}
			}
		}
	}
	return "tcp"
}

// checkLaunchSockets verifies the launched child's stream/datagram listeners on
// Linux. Other platforms can check connectable stream listeners. These checks
// verify socket admission, not application traffic or device health.
func checkLaunchSockets(ctx context.Context, pid int, targets []readinessTarget) error {
	if runtime.GOOS != "linux" {
		return dialLaunchStreams(ctx, targets)
	}
	sockets, err := socketstat.ConnectionsPidWithoutUidsWithContext(ctx, "all", int32(pid))
	if err != nil {
		return fmt.Errorf("inspect Xray child sockets: %w", err)
	}
	for _, target := range targets {
		if !socketsMatch(target, sockets) {
			return fmt.Errorf("Xray listener %q has no matching live socket", target.tag)
		}
	}
	return nil
}

func socketsMatch(target readinessTarget, sockets []socketstat.ConnectionStat) bool {
	if target.network == "" {
		return true
	}
	var tcp, udp, unix bool
	for _, conn := range sockets {
		if target.network == "unix" {
			path, _, _ := strings.Cut(target.listener.address, ",")
			unix = unix || conn.Family == syscall.AF_UNIX && conn.Type == syscall.SOCK_STREAM && conn.Laddr.IP == path
			continue
		}
		if conn.Laddr.Port != target.listener.port || !listenerIPMatches(target.listener.address, conn.Laddr.IP) {
			continue
		}
		tcp = tcp || conn.Type == syscall.SOCK_STREAM && conn.Status == "LISTEN"
		udp = udp || conn.Type == syscall.SOCK_DGRAM && conn.Raddr.Port == 0
	}
	switch target.network {
	case "unix":
		return unix
	case "udp":
		return udp
	case "tcp,udp", "udp,tcp":
		return tcp && udp
	case "either":
		return tcp || udp
	default:
		return tcp
	}
}

func listenerIPMatches(expected, actual string) bool {
	got, err := netip.ParseAddr(actual)
	if err != nil {
		return false
	}
	if expected == "localhost" {
		return got.IsLoopback()
	}
	if expected == "" {
		return got.IsUnspecified()
	}
	want, err := netip.ParseAddr(strings.Trim(expected, "[]"))
	return err == nil && (want.Unmap() == got.Unmap() || want.IsUnspecified() && got.IsUnspecified())
}

func dialLaunchStreams(ctx context.Context, targets []readinessTarget) error {
	dialer := net.Dialer{Timeout: 150 * time.Millisecond}
	for _, target := range targets {
		network := target.network
		address := target.listener.address
		switch network {
		case "unix":
			address, _, _ = strings.Cut(address, ",")
		case "tcp", "tcp,udp", "udp,tcp":
			network = "tcp"
			switch address {
			case "", "0.0.0.0":
				address = "127.0.0.1"
			case "[::]", "::":
				address = "::1"
			}
			address = net.JoinHostPort(strings.Trim(address, "[]"), strconv.Itoa(int(target.listener.port)))
		default:
			continue
		}
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return fmt.Errorf("Xray listener %q is unavailable: %w", target.tag, err)
		}
		_ = conn.Close()
	}
	return nil
}
