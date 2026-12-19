package common

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

var subMetadataPlaceholderTokens = map[string]struct{}{
	"EMAIL":       {},
	"ID":          {},
	"SHORT_ID":    {},
	"TELEGRAM_ID": {},
	"SUB_ID":      {},
}

var subMetadataVarRe = regexp.MustCompile(`\{\{([A-Z_]+)\}\}`)

var reservedOpaqueSchemes = map[string]struct{}{
	"about":      {},
	"blob":       {},
	"data":       {},
	"file":       {},
	"ftp":        {},
	"http":       {},
	"https":      {},
	"javascript": {},
	"mailto":     {},
	"tel":        {},
	"vbscript":   {},
}

type happURLError struct {
	reason string
	msg    string
}

func (e *happURLError) Error() string {
	return e.msg
}

func newHappURLError(reason, msg string) error {
	return &happURLError{reason: reason, msg: msg}
}

// IsSubMetadataPlaceholderToken reports whether token is one of the five
// client-identity {{TOKEN}} names allowed in subscription metadata and Happ URLs.
func IsSubMetadataPlaceholderToken(token string) bool {
	_, ok := subMetadataPlaceholderTokens[token]
	return ok
}

// HappMigrationURLReason maps a Happ migration URL validation error to a safe,
// low-cardinality diagnostic category without exposing raw URLs or credentials.
func HappMigrationURLReason(err error) string {
	if err == nil {
		return ""
	}
	var he *happURLError
	if errors.As(err, &he) && he.reason != "" {
		return he.reason
	}
	return "invalid_url"
}

// NormalizeHappNewDomain validates Happ's New-Domain setting as a bare public DNS
// domain (including IDN normalized via UTS #46) or IPv4 address.
func NormalizeHappNewDomain(raw string) (string, error) {
	invalid := func() error {
		return NewErrorf("Happ new domain must be a bare domain name without scheme, port or path: %s", raw)
	}
	if !utf8.ValidString(raw) || hasControlChar(raw) {
		return "", invalid()
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return "", nil
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 || strings.ContainsAny(trimmed, ":/@[]?#\\%") {
		return "", invalid()
	}
	if ip, err := netip.ParseAddr(trimmed); err == nil && ip.Is4() && ip.Zone() == "" {
		return ip.String(), nil
	}
	ascii, err := idna.Lookup.ToASCII(trimmed)
	if err != nil {
		return "", invalid()
	}
	domain := strings.TrimSuffix(strings.ToLower(ascii), ".")
	if !isValidPublicDNSDomain(domain) {
		return "", invalid()
	}
	return domain, nil
}

// EnsureHappMigrationURLScheme applies EnsureURLScheme to a schemeless Happ URL
// while rejecting control chars, whitespace, unbracketed IPv6, and opaque schemes.
func EnsureHappMigrationURLScheme(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", newHappURLError("invalid_url", "must be valid UTF-8")
	}
	if hasControlChar(raw) {
		return "", newHappURLError("control_character", "must not contain control characters")
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return "", nil
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", newHappURLError("whitespace", "must not contain whitespace")
	}
	if !strings.Contains(trimmed, "://") {
		beforeSep := trimmed
		if sep := strings.IndexAny(trimmed, "/?#"); sep >= 0 {
			beforeSep = trimmed[:sep]
		}
		if colon := strings.IndexByte(beforeSep, ':'); colon >= 0 && !strings.HasPrefix(beforeSep, "[") {
			afterColon := beforeSep[colon+1:]
			if strings.ContainsRune(afterColon, ':') {
				return "", newHappURLError("invalid_host", "must enclose IPv6 host in brackets")
			}
			prefix := strings.ToLower(beforeSep[:colon])
			_, portOK := normalizeDecimalPort(afterColon)
			if _, reserved := reservedOpaqueSchemes[prefix]; reserved || !portOK {
				return "", newHappURLError("invalid_scheme", "must use http:// or https:// scheme")
			}
		}
	}
	return EnsureURLScheme(trimmed), nil
}

// ValidateHappMigrationURL verifies a final Happ New-Url or Fallback-Url is an
// absolute http(s) URL, normalizing IDN hosts to ASCII Punycode and failing closed.
func ValidateHappMigrationURL(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", newHappURLError("invalid_url", "must be valid UTF-8")
	}
	if hasControlChar(raw) {
		return "", newHappURLError("control_character", "must not contain control characters")
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return "", nil
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", newHappURLError("whitespace", "must not contain whitespace")
	}
	if strings.ContainsAny(trimmed, "{}") {
		return "", newHappURLError("invalid_braces", "contains unresolved or invalid template braces")
	}
	if strings.ContainsRune(trimmed, '\\') {
		return "", newHappURLError("invalid_url", "must not contain backslashes")
	}
	if hasMalformedPercentEncoding(trimmed) {
		return "", newHappURLError("malformed_percent_encoding", "contains malformed percent-encoding")
	}
	lower := strings.ToLower(trimmed)
	var scheme, afterScheme string
	switch {
	case strings.HasPrefix(lower, "https://"):
		scheme = "https"
		afterScheme = trimmed[len("https://"):]
	case strings.HasPrefix(lower, "http://"):
		scheme = "http"
		afterScheme = trimmed[len("http://"):]
	default:
		return "", newHappURLError("invalid_scheme", "must use http:// or https:// scheme")
	}
	rawAuth, rawSuffix := splitRawAuthorityAndSuffix(afterScheme)
	if rawAuth == "" {
		return "", newHappURLError("invalid_host", "must include a valid host")
	}
	if strings.ContainsRune(rawAuth, '@') {
		return "", newHappURLError("credentials_not_allowed", "must not contain URL credentials")
	}
	if strings.ContainsRune(rawAuth, '%') {
		return "", newHappURLError("invalid_host", "must include a valid host")
	}
	normalizedAuth, err := normalizeHappMigrationAuthority(rawAuth)
	if err != nil {
		return "", err
	}
	candidate := scheme + "://" + normalizedAuth + escapeNonASCII(rawSuffix)
	u, err := url.Parse(candidate)
	if err != nil || u.Scheme != scheme || u.Opaque != "" || u.User != nil || u.Host != normalizedAuth {
		return "", newHappURLError("invalid_url", "must be a valid absolute http(s) URL")
	}
	return candidate, nil
}

// ValidateHappMigrationURLTemplate normalizes a saved Happ New-Url or Fallback-Url
// template non-destructively and rejects unsupported tokens, stray braces or malformed URLs.
func ValidateHappMigrationURLTemplate(raw string) (string, error) {
	normalized, err := EnsureHappMigrationURLScheme(raw)
	if err != nil || normalized == "" {
		return "", err
	}
	if hasBracesInSchemeOrAuthority(normalized) {
		return "", newHappURLError("invalid_braces", "template variables are not allowed in URL scheme or host")
	}
	var unknownToken string
	substituted := subMetadataVarRe.ReplaceAllStringFunc(normalized, func(match string) string {
		token := match[2 : len(match)-2]
		if !IsSubMetadataPlaceholderToken(token) {
			if unknownToken == "" {
				unknownToken = match
			}
			return match
		}
		return "placeholder"
	})
	if unknownToken != "" {
		return "", newHappURLError("unsupported_token", "unsupported template variable: "+unknownToken)
	}
	if _, err := ValidateHappMigrationURL(substituted); err != nil {
		return "", err
	}
	return normalized, nil
}

// HasBracesInURLAuthority reports whether raw (after scheme normalization) contains
// template braces inside its scheme or authority component.
func HasBracesInURLAuthority(normalized string) bool {
	return hasBracesInSchemeOrAuthority(normalized)
}

func hasBracesInSchemeOrAuthority(normalized string) bool {
	idx := strings.Index(normalized, "://")
	if idx < 0 {
		return strings.ContainsAny(normalized, "{}")
	}
	if strings.ContainsAny(normalized[:idx], "{}") {
		return true
	}
	rawAuth, _ := splitRawAuthorityAndSuffix(normalized[idx+3:])
	return strings.ContainsAny(rawAuth, "{}")
}

func splitRawAuthorityAndSuffix(afterScheme string) (string, string) {
	if sep := strings.IndexAny(afterScheme, "/?#"); sep >= 0 {
		return afterScheme[:sep], afterScheme[sep:]
	}
	return afterScheme, ""
}

func normalizeHappMigrationAuthority(rawAuth string) (string, error) {
	if strings.HasPrefix(rawAuth, "[") {
		closeIdx := strings.IndexByte(rawAuth, ']')
		if closeIdx <= 1 {
			return "", newHappURLError("invalid_host", "must include a valid IPv6 host")
		}
		rawHost := rawAuth[1:closeIdx]
		rem := rawAuth[closeIdx+1:]
		port := ""
		if rem != "" {
			if !strings.HasPrefix(rem, ":") {
				return "", newHappURLError("invalid_host", "must include a valid IPv6 host")
			}
			var ok bool
			port, ok = normalizeDecimalPort(rem[1:])
			if !ok {
				return "", newHappURLError("invalid_port", "must include a valid port")
			}
		}
		ip, err := netip.ParseAddr(rawHost)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", newHappURLError("invalid_host", "must include a valid IPv6 host")
		}
		if port != "" {
			return "[" + rawHost + "]:" + port, nil
		}
		return "[" + rawHost + "]", nil
	}
	if strings.ContainsAny(rawAuth, "[]") {
		return "", newHappURLError("invalid_host", "must include a valid host")
	}
	rawHost := rawAuth
	port := ""
	switch strings.Count(rawAuth, ":") {
	case 0:
	case 1:
		var rawPort string
		var ok bool
		rawHost, rawPort, ok = strings.Cut(rawAuth, ":")
		if !ok {
			return "", newHappURLError("invalid_port", "must include a valid port")
		}
		port, ok = normalizeDecimalPort(rawPort)
		if !ok {
			return "", newHappURLError("invalid_port", "must include a valid port")
		}
	default:
		return "", newHappURLError("invalid_host", "must enclose IPv6 host in brackets")
	}
	if rawHost == "" {
		return "", newHappURLError("invalid_host", "must include a valid host")
	}
	var normalizedHost string
	if ip, err := netip.ParseAddr(rawHost); err == nil {
		if !ip.Is4() || ip.Zone() != "" {
			return "", newHappURLError("invalid_host", "must enclose IPv6 host in brackets")
		}
		normalizedHost = ip.String()
	} else {
		ascii, err := idna.Lookup.ToASCII(rawHost)
		if err != nil {
			return "", newHappURLError("invalid_host", "must include a valid host")
		}
		host, hasTrailingDot := strings.CutSuffix(strings.ToLower(ascii), ".")
		if !isValidMigrationASCIIHostname(host) {
			return "", newHappURLError("invalid_host", "must include a valid host")
		}
		if hasTrailingDot {
			normalizedHost = host + "."
		} else {
			normalizedHost = host
		}
	}
	if port != "" {
		return normalizedHost + ":" + port, nil
	}
	return normalizedHost, nil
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

func normalizeDecimalPort(port string) (string, bool) {
	if port == "" {
		return "", false
	}
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return "", false
		}
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p < 1 || p > math.MaxUint16 {
		return "", false
	}
	return strconv.FormatUint(p, 10), true
}

func escapeNonASCII(s string) string {
	hasNonASCII := false
	for i := range len(s) {
		if s[i] >= 0x80 {
			hasNonASCII = true
			break
		}
	}
	if !hasNonASCII {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) * 2)
	for i := range len(s) {
		c := s[i]
		if c >= 0x80 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isValidDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := range len(label) {
		c := label[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func hasASCIILetter(s string) bool {
	for i := range len(s) {
		if s[i] >= 'a' && s[i] <= 'z' {
			return true
		}
	}
	return false
}

// endsInWHATWGNumber matches WHATWG URL "ends in a number" semantics on the
// final DNS label (all non-letter/digits, or "0x" plus zero or more hex digits).
func endsInWHATWGNumber(label string) bool {
	if label == "" {
		return false
	}
	if !hasASCIILetter(label) {
		return true
	}
	if !strings.HasPrefix(label, "0x") {
		return false
	}
	for i := 2; i < len(label); i++ {
		if !isHexDigit(label[i]) {
			return false
		}
	}
	return true
}

// isValidMigrationASCIIHostname allows valid single-label internal DNS hostnames,
// localhost, multi-label DNS names, and Punycode while blocking WHATWG IPv4 forms.
func isValidMigrationASCIIHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !isValidDNSLabel(label) {
			return false
		}
	}
	return !endsInWHATWGNumber(labels[len(labels)-1])
}

// isValidPublicDNSDomain enforces the stricter public bare-domain policy for New-Domain.
func isValidPublicDNSDomain(domain string) bool {
	if len(domain) == 0 || len(domain) > 253 {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if !isValidDNSLabel(label) {
			return false
		}
	}
	tld := labels[len(labels)-1]
	return len(tld) >= 2 && !endsInWHATWGNumber(tld)
}
