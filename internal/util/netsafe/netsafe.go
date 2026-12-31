package netsafe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ErrPrivateAddressBlocked marks a failed dial where the guard refused at least
// one resolved address, so a caller offering an opt-in can tell it apart from an
// ordinary connection failure.
var ErrPrivateAddressBlocked = errors.New("blocked private/internal address")

// Ranges Go's net.IP predicates do not treat as internal. The transition
// mechanisms here are deprecated (RFC 7526) or local-use, so none carry public traffic.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),  // CGNAT (RFC 6598)
	netip.MustParsePrefix("2002::/16"),      // 6to4 (RFC 3056)
	netip.MustParsePrefix("2001::/32"),      // Teredo (RFC 4380)
	netip.MustParsePrefix("64:ff9b:1::/48"), // NAT64 local-use (RFC 8215)
	netip.MustParsePrefix("fec0::/10"),      // site-local (RFC 3879)
}

// Judged by the IPv4 it embeds rather than blocked outright: on a DNS64 network
// every public IPv4 host resolves into this prefix (RFC 6052 mandates /96 here).
var nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")

func IsBlockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	if nat64WellKnown.Contains(addr) {
		embedded := addr.As16()
		return IsBlockedIP(net.IP(embedded[12:16]))
	}
	return false
}

// The ranges that IsBlockedIP takes from Go's predicates, for questions about a whole network.
var goInternalPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/32"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/24"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff02::/16"),
}

// Networks that carry an IPv4 address in their last 32 bits.
var embeddedIPv4Prefixes = []netip.Prefix{netip.MustParsePrefix("::ffff:0:0/96"), nat64WellKnown}

// HoldsBlockedIP reports whether any address of network is one that IsBlockedIP refuses.
func HoldsBlockedIP(network netip.Prefix) bool {
	network = network.Masked()
	if IsBlockedIP(network.Addr().AsSlice()) {
		return true
	}
	for _, prefix := range embeddedIPv4Prefixes {
		if !prefix.Overlaps(network) {
			continue
		}
		if network.Bits() < prefix.Bits() {
			return true
		}
		embedded := network.Addr().As16()
		return HoldsBlockedIP(netip.PrefixFrom(netip.AddrFrom4([4]byte(embedded[12:])), network.Bits()-prefix.Bits()))
	}
	return slices.ContainsFunc(slices.Concat(goInternalPrefixes, blockedPrefixes), network.Overlaps)
}

type allowPrivateCtxKey struct{}

func ContextWithAllowPrivate(ctx context.Context, allow bool) context.Context {
	return context.WithValue(ctx, allowPrivateCtxKey{}, allow)
}

func AllowPrivateFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(allowPrivateCtxKey{}).(bool)
	return v
}

var defaultDialer = &net.Dialer{Timeout: 10 * time.Second}

// minDialAttempt is net.Dialer's floor for one address of a name.
const minDialAttempt = 2 * time.Second

func SSRFGuardedDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	// One budget for the whole call, shared by the addresses as net.Dialer does: a name the
	// peer controls may resolve to thousands of addresses that never answer.
	ctx, cancel := context.WithTimeout(ctx, defaultDialer.Timeout)
	defer cancel()
	allowPrivate := AllowPrivateFromContext(ctx)
	ips, err := resolveHost(ctx, host)
	if err != nil {
		return nil, err
	}
	var lastErr, blockedErr error
	for i, ipAddr := range ips {
		if !allowPrivate && IsBlockedIP(ipAddr.IP) {
			blockedErr = fmt.Errorf("%w %s", ErrPrivateAddressBlocked, ipAddr.IP)
			continue
		}
		deadline, _ := ctx.Deadline()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		attempt := max(remaining/time.Duration(len(ips)-i), min(minDialAttempt, remaining))
		attemptCtx, attemptCancel := context.WithTimeout(ctx, attempt)
		conn, derr := defaultDialer.DialContext(attemptCtx, network, net.JoinHostPort(ipAddr.IP.String(), port))
		attemptCancel()
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	// A dual-stack name can mix refused and merely unreachable addresses, so the
	// refusal is reported alongside instead of being lost to the last failure.
	if blockedErr != nil {
		if lastErr != nil {
			return nil, fmt.Errorf("%w; %w", blockedErr, lastErr)
		}
		return nil, blockedErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no usable address for %s", host)
	}
	return nil, lastErr
}

func resolveHost(ctx context.Context, host string) ([]net.IPAddr, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IPAddr{{IP: ip}}, nil
	}
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

// GuardProxyDial holds a proxy that connects from this host to the rule of SSRFGuardedDialContext:
// it is asked for an address checked here. With private addresses allowed it gets the name.
func GuardProxyDial(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if AllowPrivateFromContext(ctx) {
			return dial(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := resolveHost(ctx, host)
		if err != nil {
			return nil, err
		}
		allowed := slices.DeleteFunc(slices.Clone(ips), func(ip net.IPAddr) bool { return IsBlockedIP(ip.IP) })
		if len(allowed) == 0 {
			if len(ips) == 0 {
				return nil, fmt.Errorf("no usable address for %s", host)
			}
			return nil, fmt.Errorf("%w %s", ErrPrivateAddressBlocked, ips[0].IP)
		}
		return dial(ctx, network, net.JoinHostPort(proxiedAddress(ctx, allowed).String(), port))
	}
}

// proxiedAddress picks the one address to ask for. A proxy reports success before it connects, so
// no other can be tried, and a host's IPv6 is the one more often set up without working.
func proxiedAddress(ctx context.Context, ips []net.IPAddr) net.IP {
	for _, ip := range ips {
		if ip.IP.To4() == nil {
			continue
		}
		// Connecting a UDP socket sends nothing; it fails without a route.
		if conn, err := defaultDialer.DialContext(ctx, "udp4", net.JoinHostPort(ip.IP.String(), "9")); err == nil {
			_ = conn.Close()
			return ip.IP
		}
	}
	return ips[0].IP
}

var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

func NormalizeHost(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", fmt.Errorf("address is required")
	}
	if strings.HasPrefix(addr, "[") && strings.HasSuffix(addr, "]") {
		addr = addr[1 : len(addr)-1]
	}
	if ip := net.ParseIP(addr); ip != nil {
		return ip.String(), nil
	}
	if len(addr) > 253 || !hostnamePattern.MatchString(addr) {
		return "", fmt.Errorf("invalid host %q", addr)
	}
	return addr, nil
}

// WithoutRequestURL keeps only the host of the URL net/url and net/http quote in their
// errors: a subscription URL or the path of a panel is a secret, and these errors are logged and stored.
func WithoutRequestURL(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	if u, parseErr := url.Parse(urlErr.URL); parseErr == nil && u.Host != "" {
		return fmt.Errorf("%s %s: %w", urlErr.Op, u.Host, urlErr.Err)
	}
	return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
}
