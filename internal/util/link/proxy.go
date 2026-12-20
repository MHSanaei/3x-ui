package link

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

type proxyScheme struct {
	protocol       string
	defaultPort    int
	targetStrategy string
}

// Xray's default forwards hostnames: plain socks5 resolves them locally (ForceIP, no fallback
// to proxy DNS), socks5h hands them to the proxy (AsIs).
var proxySchemes = map[string]proxyScheme{
	"socks5":  {protocol: "socks", defaultPort: 1080, targetStrategy: "ForceIP"},
	"socks5h": {protocol: "socks", defaultPort: 1080, targetStrategy: "AsIs"},
	"http":    {protocol: "http", defaultPort: 80},
}

var (
	proxySchemePrefix = regexp.MustCompile(`(?i)^(socks5h?|http)://`)
	// An authority and an optional tag, checked as written: a path, query or backslash is refused.
	proxyURLPattern  = regexp.MustCompile(`(?i)^(socks5h?|http)://([^\s/?#\\]+)/?(?:#(.*))?$`)
	proxyHostPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*\.?$`)
)

// Errors never quote the link: a proxy URL may carry a password.
var (
	errProxyLink        = errors.New("unsupported proxy link")
	errProxyHost        = errors.New("invalid proxy host")
	errProxyPort        = errors.New("invalid proxy port")
	errProxyCredentials = errors.New("invalid proxy credentials")
)

// ParseProxyLink reads a socks5://, socks5h:// or http:// URL into a socks or http outbound.
// Only the outbound form imports these; ParseLink, behind external links and subscriptions, refuses them.
func ParseProxyLink(raw string) (*ParseResult, error) {
	m := proxyURLPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return nil, errProxyLink
	}
	scheme, authority := strings.ToLower(m[1]), m[2]
	spec := proxySchemes[scheme]
	if strings.HasSuffix(authority, ":") {
		return nil, errProxyPort
	}
	rawCredentials, hostPort, hasCredentials := cutLast(authority, "@")
	// The credentials are unescaped on their own below, so net/url sees only the host.
	u, err := url.Parse(scheme + "://" + hostPort)
	if err != nil {
		return nil, errProxyLink
	}
	host := u.Hostname()
	if !validProxyHost(host) {
		return nil, errProxyHost
	}
	port := spec.defaultPort
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return nil, errProxyPort
		}
	}
	users := []any{}
	if hasCredentials {
		rawUser, rawPass, _ := strings.Cut(rawCredentials, ":")
		user, userErr := url.PathUnescape(rawUser)
		pass, passErr := url.PathUnescape(rawPass)
		if userErr != nil || passErr != nil || user == "" || pass == "" ||
			!utf8.ValidString(user) || !utf8.ValidString(pass) {
			return nil, errProxyCredentials
		}
		users = []any{map[string]any{"user": user, "pass": pass}}
	}
	ob := Outbound{
		"protocol": spec.protocol,
		"tag":      decodeHash(m[3]),
		"settings": map[string]any{
			"servers": []any{map[string]any{"address": host, "port": port, "users": users}},
		},
	}
	if spec.targetStrategy != "" {
		ob["targetStrategy"] = spec.targetStrategy
	}
	return &ParseResult{Outbound: ob}, nil
}

// ParseOutboundImport reads what the outbound form imports: a proxy URL or a share link.
func ParseOutboundImport(raw string) (*ParseResult, error) {
	if proxySchemePrefix.MatchString(strings.TrimSpace(raw)) {
		return ParseProxyLink(raw)
	}
	return ParseLink(raw)
}

// cutLast splits s around the last sep; without sep it returns "", s, false.
func cutLast(s, sep string) (before, after string, found bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return "", s, false
	}
	return s[:i], s[i+len(sep):], true
}

// validProxyHost takes a DNS name or an IP address; an IPv6 zone is refused.
func validProxyHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	return len(host) <= 253 && proxyHostPattern.MatchString(host)
}
