//go:build linux

package tsubasa

import (
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

func checkIPv6Prerequisites(cfg Config, addresses []net.Addr) error {
	if cfg.TunnelAddressV6 == "" {
		return nil
	}
	p, err := parseTunnelIPv6(cfg.TunnelAddressV6)
	if err != nil {
		return err
	}
	// Do not turn IPv6 on or modify sysctls on behalf of the administrator.
	for _, key := range []string{"all", "default"} {
		b, err := os.ReadFile("/proc/sys/net/ipv6/conf/" + key + "/disable_ipv6")
		if err != nil || strings.TrimSpace(string(b)) != "0" {
			return errors.New("Tsubasa dual-stack requires IPv6 enabled for the server and new interfaces")
		}
	}
	routes, err := os.ReadFile("/proc/net/ipv6_route")
	if err != nil {
		return errors.New("cannot inspect existing IPv6 routes for Tsubasa subnet conflicts")
	}
	return checkIPv6NetworkConflicts(p, addresses, string(routes))
}

func checkIPv6NetworkConflicts(p netip.Prefix, addresses []net.Addr, routeTable string) error {
	for _, addr := range addresses {
		q, err := netip.ParsePrefix(addr.String())
		if err == nil && p.Overlaps(q) {
			return errors.New("Tsubasa IPv6 subnet overlaps an existing network interface")
		}
	}
	for _, line := range strings.Split(routeTable, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 2 {
			return errors.New("cannot parse existing IPv6 route table")
		}
		address, err := hex.DecodeString(fields[0])
		if err != nil || len(address) != 16 {
			return errors.New("cannot parse existing IPv6 route address")
		}
		bits, err := strconv.ParseUint(fields[1], 16, 8)
		if err != nil || bits > 128 {
			return errors.New("cannot parse existing IPv6 route prefix")
		}
		if bits == 0 {
			continue
		} // default routes do not reserve specific subnets
		var v6 [16]byte
		copy(v6[:], address)
		q := netip.PrefixFrom(netip.AddrFrom16(v6), int(bits)).Masked()
		if p.Overlaps(q) {
			return errors.New("Tsubasa IPv6 subnet overlaps an existing nondefault IPv6 route")
		}
	}
	return nil
}
