package common

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// EnsureURLScheme prepends https:// to a URL that carries no scheme, so
// subscription apps and browsers don't resolve it relative to the panel's own
// domain (e.g. "t.me/support" turning into "https://panel.example/t.me/support").
// Values with an explicit scheme (https://, tg://, mailto:, tel:) and empty
// strings pass through untouched.
func EnsureURLScheme(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	// Schemes are case-insensitive (RFC 3986), and phone keyboards often
	// capitalize the first letter ("Mailto:", "Tel:").
	lower := strings.ToLower(trimmed)
	if strings.Contains(trimmed, "://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") {
		return trimmed
	}
	return "https://" + trimmed
}

// ParseRemoteRoutingURL classifies a routing settings value: one single-line
// absolute HTTPS URL is a remote source (canonicalized); anything else is inline.
func ParseRemoteRoutingURL(raw string) (string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
		return "", false, nil
	}
	if !strings.HasPrefix(strings.ToLower(trimmed), "https://") {
		return "", false, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", true, errors.New("must be an absolute HTTPS URL")
	}
	if u.User != nil {
		return "", true, errors.New("must not contain URL credentials")
	}
	u.Scheme = "https"
	u.Fragment = ""
	return u.String(), true, nil
}

// NormalizeHostForCompare trims, lowercases and canonicalizes bare IP literals without unmapping IPv4-mapped IPv6.
func NormalizeHostForCompare(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return host
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" {
		return host
	}
	return addr.String()
}

// SubscriptionURL appends subID to base, escaped so that it is valid both as a path
// segment and as the value of a base that ends in a query (".../?token=").
func SubscriptionURL(base, subID string) string {
	if !strings.HasSuffix(base, "/") && !strings.Contains(base, "?") {
		base += "/"
	}
	return base + strings.ReplaceAll(url.QueryEscape(subID), "+", "%20")
}

// FormatAuthority formats a URL host with a port when requested, bracketing IPv6 authority hosts.
func FormatAuthority(host string, port int, includePort bool) string {
	host = strings.TrimSpace(host)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		literal := host[1 : len(host)-1]
		if addr, err := netip.ParseAddr(literal); err == nil && addr.Is6() && addr.Zone() == "" {
			host = literal
		}
	}
	addr, err := netip.ParseAddr(host)
	isIPv6 := err == nil && addr.Is6() && addr.Zone() == ""
	if includePort {
		return net.JoinHostPort(host, strconv.Itoa(port))
	}
	if isIPv6 {
		return "[" + host + "]"
	}
	return host
}
