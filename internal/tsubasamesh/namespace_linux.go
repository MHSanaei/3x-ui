//go:build linux

package tsubasamesh

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

type namespaceIdentity struct{ dev, ino uint64 }

func namespaceID(fd int) (namespaceIdentity, error) {
	var st unix.Stat_t
	var fs unix.Statfs_t
	if unix.Fstat(fd, &st) != nil || unix.Fstatfs(fd, &fs) != nil || fs.Type != unix.NSFS_MAGIC {
		return namespaceIdentity{}, errors.New("mesh namespace descriptor is not nsfs")
	}
	kind, err := unix.IoctlRetInt(fd, unix.NS_GET_NSTYPE)
	if err != nil || kind != unix.CLONE_NEWNET || st.Ino == 0 {
		return namespaceIdentity{}, errors.New("mesh requires a network namespace descriptor")
	}
	//nolint:unconvert // Stat_t.Dev is uint32 on Linux MIPS and uint64 on other targets.
	return namespaceIdentity{uint64(st.Dev), st.Ino}, nil
}

func processNamespace(path string) (namespaceIdentity, error) {
	f, err := os.Open(path)
	if err != nil {
		return namespaceIdentity{}, errors.New("cannot inspect mesh process network namespace")
	}
	defer f.Close()
	return namespaceID(int(f.Fd()))
}

func openNamespace(path string) (*os.File, namespaceIdentity, error) {
	bad := errors.New("mesh requires a trusted dedicated network namespace")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, namespaceIdentity{}, bad
	}
	for current := filepath.Dir(path); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || !info.IsDir() || !meshOwner(info) || info.Mode().Perm()&0o022 != 0 {
			return nil, namespaceIdentity{}, bad
		}
		if current == "/" {
			break
		}
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, namespaceIdentity{}, bad
	}
	f := os.NewFile(uintptr(fd), "mesh-netns")
	id, err := namespaceID(fd)
	st, statErr := f.Stat()
	host, hostErr := processNamespace("/proc/self/ns/net")
	if err != nil || statErr != nil || !meshOwner(st) || hostErr != nil || id == host {
		_ = f.Close()
		return nil, namespaceIdentity{}, bad
	}
	return f, id, nil
}

func asPrefix(n *net.IPNet) netip.Prefix {
	if n == nil {
		return netip.Prefix{}
	}
	p, _ := netip.ParsePrefix(n.String())
	return p
}

// verifyNamespaceNetwork inspects all link addresses, routing tables and
// policy rules before core startup; it does not create routes or enable forwarding.
func verifyNamespaceNetwork(p Profile) error {
	bad := errors.New("mesh namespace has unexpected interfaces, routes or forwarding policy")
	wire, _ := netip.ParsePrefix(p.WireAddress)
	h, err := netlink.NewHandle(unix.NETLINK_ROUTE)
	if err != nil {
		return bad
	}
	defer h.Close()
	links, err := h.LinkList()
	if err != nil || len(links) != 2 {
		return bad
	}
	var wireIndex, loIndex int
	for _, l := range links {
		a := l.Attrs()
		if a == nil || a.Flags&net.FlagUp == 0 {
			return bad
		}
		switch {
		case a.Name == "lo" && l.Type() == "device":
			loIndex = a.Index
		case a.Name == p.WireInterface && l.Type() == "veth":
			wireIndex = a.Index
		default:
			return bad
		}
		addresses, err := h.AddrList(l, netlink.FAMILY_ALL)
		if err != nil {
			return bad
		}
		if a.Name == "lo" {
			for _, row := range addresses {
				addr := asPrefix(row.IPNet)
				if !addr.IsValid() || !addr.Addr().IsLoopback() {
					return bad
				}
			}
		} else if len(addresses) != 1 || asPrefix(addresses[0].IPNet) != wire {
			return bad
		}
	}
	if wireIndex == 0 || loIndex == 0 {
		return bad
	}
	routes, err := h.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return bad
	}
	connected := false
	for _, r := range routes {
		dst := asPrefix(r.Dst)
		if !dst.IsValid() || dst.Bits() == 0 || r.Gw != nil || len(r.MultiPath) != 0 || r.Via != nil || r.NewDst != nil || r.MPLSDst != nil || r.Encap != nil {
			return bad
		}
		switch {
		case r.Table == unix.RT_TABLE_MAIN && r.LinkIndex == wireIndex && dst == wire.Masked() && r.Type == unix.RTN_UNICAST && !connected:
			connected = true
		case r.Table == unix.RT_TABLE_LOCAL && r.LinkIndex == wireIndex && dst.Addr().Is4() &&
			wire.Contains(dst.Addr()) && dst.Bits() == 32 && (r.Type == unix.RTN_LOCAL || r.Type == unix.RTN_BROADCAST):
			// Only address-local or broadcast routes on the fixed wire subnet.
		case r.Table == unix.RT_TABLE_LOCAL && r.LinkIndex == loIndex && dst.Addr().IsLoopback() &&
			(r.Type == unix.RTN_LOCAL || r.Type == unix.RTN_BROADCAST):
		default:
			return bad
		}
	}
	if !connected {
		return bad
	}
	for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		rules, err := h.RuleList(family)
		if err != nil {
			return bad
		}
		seen := map[int]bool{}
		for _, r := range rules {
			if seen[r.Priority] || r.Src != nil || r.Dst != nil || r.IifName != "" || r.OifName != "" ||
				r.Mark != 0 || r.Mask != nil || r.Invert || r.Tos != 0 || r.TunID != 0 || r.Goto >= 0 ||
				r.Flow >= 0 || r.SuppressIfgroup >= 0 || r.SuppressPrefixlen >= 0 || r.Dport != nil || r.Sport != nil ||
				r.IPProto != 0 || r.UIDRange != nil || r.Type != unix.FR_ACT_TO_TBL {
				return bad
			}
			switch {
			case r.Priority == 0 && r.Table == unix.RT_TABLE_LOCAL:
			case r.Priority == 32766 && r.Table == unix.RT_TABLE_MAIN:
			case r.Priority == 32767 && r.Table == unix.RT_TABLE_DEFAULT:
			default:
				return bad
			}
			seen[r.Priority] = true
		}
		if !seen[0] || !seen[32766] {
			return bad
		}
	}
	for _, path := range []string{"/proc/sys/net/ipv4/ip_forward", "/proc/sys/net/ipv6/conf/all/forwarding"} {
		data, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(data)) != "0" {
			return bad
		}
	}
	return nil
}
