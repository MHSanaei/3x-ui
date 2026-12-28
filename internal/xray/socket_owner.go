package xray

import (
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
)

// ErrXrayEndpointOwnership reports that an API or listener endpoint is owned by a different process.
var (
	ErrXrayEndpointOwnership      = errors.New("Xray endpoint is not owned by the expected child process")
	ErrSocketOwnershipUnavailable = errors.New("process socket ownership inspection is unavailable")
	peerOwnershipScans            atomic.Uint64
)

// PeerOwnershipScanCount reports total peer-ownership kernel scans performed.
func PeerOwnershipScanCount() uint64 {
	return peerOwnershipScans.Load()
}

// OwnedSocket describes one socket owned by a running OS process.
type OwnedSocket struct {
	Network    string
	LocalIP    netip.Addr
	LocalPort  uint16
	RemoteIP   netip.Addr
	RemotePort uint16
	UnixPath   string
	Listening  bool
}

func tcpAddrToIPPort(addr *net.TCPAddr) (netip.Addr, uint16, bool) {
	if addr == nil || addr.Port <= 0 || addr.Port > 65535 {
		return netip.Addr{}, 0, false
	}
	ip, ok := netip.AddrFromSlice(addr.IP)
	if !ok {
		return netip.Addr{}, 0, false
	}
	return ip.Unmap(), uint16(addr.Port), true
}
