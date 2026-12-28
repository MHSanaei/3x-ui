package tsubasa

import (
	"errors"
	"net/netip"
	"strconv"
)

// The optional dual-stack panel integration deliberately uses one locally
// assigned ULA /64 alongside the existing private IPv4 network. It does not
// accept public IPv6 routes, delegated prefixes, or arbitrary client subnets.
func parseTunnelIPv6(text string) (netip.Prefix, error) {
	if text == "" {
		return netip.Prefix{}, nil
	}
	p, err := netip.ParsePrefix(text)
	if err != nil || !p.Addr().Is6() || p.Addr().Is4In6() || p.Bits() != 64 || !p.Addr().IsPrivate() || p.Addr().As16()[0] != 0xfd || p.Addr() == p.Masked().Addr() {
		return netip.Prefix{}, errors.New("Tsubasa IPv6 tunnel address must be a usable fd00::/8 ULA host in a /64")
	}
	return p, nil
}

func parseFixedTunnelIP(raw string) (netip.Addr, error) {
	a, err := netip.ParseAddr(raw)
	if err != nil {
		p, e := netip.ParsePrefix(raw)
		if e != nil || !p.IsSingleIP() {
			return netip.Addr{}, errors.New("invalid Tsubasa fixed client address")
		}
		a = p.Addr()
	}
	if a.Zone() != "" || a.Is4In6() || (!a.Is4() && !a.Is6()) {
		return netip.Addr{}, errors.New("invalid Tsubasa fixed client address")
	}
	return a, nil
}

// ParseClientAddresses normalizes a roster peer's fixed address list without
// changing its configured family set. The caller validates network membership.
func ParseClientAddresses(allowedIPs []string, dualStack bool) (ipv4, ipv6 string, err error) {
	required := 1
	if dualStack {
		required = 2
	}
	if len(allowedIPs) != required {
		return "", "", errors.New("Tsubasa requires one fixed IPv4 and, with a dual-stack tunnel, one fixed IPv6 per client")
	}
	for _, raw := range allowedIPs {
		a, err := parseFixedTunnelIP(raw)
		if err != nil {
			return "", "", err
		}
		switch {
		case a.Is4() && ipv4 == "":
			ipv4 = a.String()
		case a.Is6() && dualStack && ipv6 == "":
			ipv6 = a.String()
		default:
			return "", "", errors.New("Tsubasa requires exactly one fixed address of each configured family")
		}
	}
	return ipv4, ipv6, nil
}

// AddressQuery is the ordered fixed address list emitted in the official share
// URI. Callers should use a roster-validated Client (ActivePeer returns one).
func (c Client) AddressQuery(v4Bits int) string {
	value := c.IP + "/" + strconv.Itoa(v4Bits)
	if c.IPv6 != "" {
		if a, err := netip.ParseAddr(c.IPv6); err == nil {
			value += "," + netip.PrefixFrom(a, 64).String()
		}
	}
	return value
}
