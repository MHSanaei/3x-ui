//go:build linux

package tsubasa

import (
	"net"
	"net/netip"
	"testing"
)

func TestIPv6RouteConflicts(t *testing.T) {
	p := netip.MustParsePrefix("fd09::1/64")
	addr := func(s string) net.Addr {
		t.Helper()
		a, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = a
		return n
	}
	defaultRoute := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 00000000 00000000 00000000 00000000 lo\n"
	otherRoute := "fd0a0000000000000000000000000000 40"
	overlappingRoute := "fd090000000000000000000000000042 80"
	if err := checkIPv6NetworkConflicts(p, []net.Addr{addr("fd0a::1/64"), addr("10.253.0.1/24")}, defaultRoute+otherRoute); err != nil {
		t.Fatal(err)
	}
	if err := checkIPv6NetworkConflicts(p, []net.Addr{addr("fd09::2/128")}, defaultRoute); err == nil {
		t.Fatal("overlapping IPv6 interface accepted")
	}
	if err := checkIPv6NetworkConflicts(p, nil, defaultRoute+overlappingRoute); err == nil {
		t.Fatal("overlapping nondefault IPv6 route accepted")
	}
	if err := checkIPv6NetworkConflicts(p, nil, "garbage"); err == nil {
		t.Fatal("malformed route table accepted")
	}
}
