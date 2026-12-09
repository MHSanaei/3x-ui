package common

import (
	"errors"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// SubMetadataPlaceholderTokens lists the client-identity {{TOKEN}} names
// accepted in subscription metadata and Happ migration URL templates.
var SubMetadataPlaceholderTokens = map[string]bool{
	"EMAIL":       true,
	"ID":          true,
	"SHORT_ID":    true,
	"TELEGRAM_ID": true,
	"SUB_ID":      true,
}

var subMetadataVarRe = regexp.MustCompile(`\{\{([A-Z_]+)\}\}`)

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

// NormalizeHappNewDomain validates Happ's New-Domain setting as a bare DNS domain
// or IPv4 address (no scheme, port, path, whitespace or control characters).
func NormalizeHappNewDomain(raw string) (string, error) {
	invalid := func() error {
		return NewErrorf("Happ new domain must be a bare domain name without scheme, port or path: %s", raw)
	}
	if hasControlChar(raw) {
		return "", invalid()
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return "", nil
	}
	lower := strings.ToLower(trimmed)
	if ip, err := netip.ParseAddr(lower); err == nil && ip.Is4() {
		return ip.String(), nil
	}
	domain := strings.TrimSuffix(lower, ".")
	if !isValidDNSDomain(domain) {
		return "", invalid()
	}
	return domain, nil
}

// ValidateHappMigrationURL verifies a final Happ New-Url or Fallback-Url is an
// absolute http(s) URL without control chars, whitespace, credentials or braces.
func ValidateHappMigrationURL(raw string) (string, error) {
	if hasControlChar(raw) {
		return "", errors.New("must not contain control characters")
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return "", nil
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", errors.New("must not contain whitespace")
	}
	if strings.ContainsAny(trimmed, "{}") {
		return "", errors.New("contains unresolved or invalid template braces")
	}
	if hasMalformedPercentEncoding(trimmed) {
		return "", errors.New("contains malformed percent-encoding")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("must be a valid absolute http(s) URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Opaque != "" {
		return "", errors.New("must use http:// or https:// scheme")
	}
	if u.User != nil {
		return "", errors.New("must not contain URL credentials")
	}
	host := u.Hostname()
	if u.Host == "" || host == "" || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("must include a valid host")
	}
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", errors.New("must include a valid IPv6 host")
		}
	} else if strings.Contains(host, ":") {
		return "", errors.New("must enclose IPv6 host in brackets")
	}
	if port := u.Port(); port != "" && !validDecimalPort(port) {
		return "", errors.New("must include a valid port")
	}
	if !isValidURLHost(host) {
		return "", errors.New("must include a valid host")
	}
	return trimmed, nil
}

// ValidateHappMigrationURLTemplate normalizes a saved Happ New-Url or Fallback-Url
// template and rejects unsupported tokens, stray braces or malformed URLs.
func ValidateHappMigrationURLTemplate(raw string) (string, error) {
	if hasControlChar(raw) {
		return "", errors.New("must not contain control characters")
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return "", nil
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", errors.New("must not contain whitespace")
	}
	normalized := EnsureURLScheme(trimmed)
	var unknownToken string
	substituted := subMetadataVarRe.ReplaceAllStringFunc(normalized, func(match string) string {
		token := match[2 : len(match)-2]
		if !SubMetadataPlaceholderTokens[token] {
			if unknownToken == "" {
				unknownToken = match
			}
			return match
		}
		return "placeholder"
	})
	if unknownToken != "" {
		return "", NewError("unsupported template variable:", unknownToken)
	}
	if _, err := ValidateHappMigrationURL(substituted); err != nil {
		return "", err
	}
	return normalized, nil
}

func hasControlChar(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

func hasMalformedPercentEncoding(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		if i+2 >= len(s) || !isHexDigit(s[i+1]) || !isHexDigit(s[i+2]) {
			return true
		}
		i += 2
	}
	return false
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func validDecimalPort(port string) bool {
	p, err := strconv.Atoi(port)
	return err == nil && p >= 1 && p <= math.MaxUint16 && strconv.Itoa(p) == port
}

func isValidURLHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
		return true
	}
	lower := strings.TrimSuffix(strings.ToLower(host), ".")
	return lower == "localhost" || isValidDNSDomain(lower)
}

func isValidDNSDomain(domain string) bool {
	if len(domain) == 0 || len(domain) > 253 {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	tld := labels[len(labels)-1]
	if len(tld) < 2 {
		return false
	}
	for i := range len(tld) {
		if tld[i] >= 'a' && tld[i] <= 'z' {
			return true
		}
	}
	return false
}
