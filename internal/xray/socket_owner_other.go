//go:build !linux

package xray

import (
	"fmt"
	"net"
	"net/netip"
	"syscall"

	psnet "github.com/shirou/gopsutil/v4/net"
)

// VerifyConnectedTCPPeer proves that the peer side of localAddr->remoteAddr belongs to pid.
func VerifyConnectedTCPPeer(pid int, localAddr, remoteAddr *net.TCPAddr) error {
	if pid <= 0 {
		return fmt.Errorf("%w: invalid pid %d", ErrSocketOwnershipUnavailable, pid)
	}
	clientIP, clientPort, ok := tcpAddrToIPPort(localAddr)
	if !ok {
		return fmt.Errorf("%w: invalid local TCP address", ErrXrayEndpointOwnership)
	}
	serverIP, serverPort, ok := tcpAddrToIPPort(remoteAddr)
	if !ok {
		return fmt.Errorf("%w: invalid remote TCP address", ErrXrayEndpointOwnership)
	}
	conns, err := psnet.ConnectionsPid("tcp", int32(pid))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSocketOwnershipUnavailable, err)
	}
	for _, c := range conns {
		if c.Status != "ESTABLISHED" || uint16(c.Laddr.Port) != serverPort || uint16(c.Raddr.Port) != clientPort {
			continue
		}
		lip, errL := netip.ParseAddr(c.Laddr.IP)
		rip, errR := netip.ParseAddr(c.Raddr.IP)
		if errL == nil && errR == nil && lip.Unmap() == serverIP && rip.Unmap() == clientIP {
			return nil
		}
	}
	return fmt.Errorf("%w: pid %d does not own %s:%d<-%s:%d", ErrXrayEndpointOwnership, pid, serverIP, serverPort, clientIP, clientPort)
}

// ProcessListeningSockets returns all listening TCP, UDP, and Unix sockets owned by pid.
func ProcessListeningSockets(pid int) ([]OwnedSocket, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("%w: invalid pid %d", ErrSocketOwnershipUnavailable, pid)
	}
	conns, err := psnet.ConnectionsPid("all", int32(pid))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSocketOwnershipUnavailable, err)
	}
	out := make([]OwnedSocket, 0, len(conns))
	for _, c := range conns {
		switch c.Type {
		case syscall.SOCK_STREAM:
			if c.Family == syscall.AF_UNIX {
				if c.Laddr.IP != "" {
					out = append(out, OwnedSocket{Network: "unix", UnixPath: c.Laddr.IP, Listening: true})
				}
				continue
			}
			if c.Status != "LISTEN" || c.Laddr.Port == 0 {
				continue
			}
			ip, err := netip.ParseAddr(c.Laddr.IP)
			if err != nil {
				continue
			}
			network := "tcp"
			if ip.Is6() {
				network = "tcp6"
			}
			out = append(out, OwnedSocket{Network: network, LocalIP: ip, LocalPort: uint16(c.Laddr.Port), Listening: true})
		case syscall.SOCK_DGRAM:
			if c.Laddr.Port == 0 {
				continue
			}
			ip, err := netip.ParseAddr(c.Laddr.IP)
			if err != nil {
				continue
			}
			network := "udp"
			if ip.Is6() {
				network = "udp6"
			}
			out = append(out, OwnedSocket{Network: network, LocalIP: ip, LocalPort: uint16(c.Laddr.Port), Listening: true})
		}
	}
	return out, nil
}
