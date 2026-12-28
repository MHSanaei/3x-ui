package tsubasa

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// LinkOptions controls only the advertised client profile and its matching
// server fallback. The default retains the original obfuscated UDP link.
// A QUIC look is opt-in: the administrator must own or be authorized to use
// both the hostname and the fixed public IPv4 endpoint.
type LinkOptions struct {
	Mode         string `json:"mode,omitempty"`
	Hostname     string `json:"hostname,omitempty"`
	FallbackIPv4 string `json:"fallbackIPv4,omitempty"`
}

// UnmarshalJSON rejects arbitrary fields instead of pretending the core
// supports custom client configuration or an arbitrary fallback socket.
func (o *LinkOptions) UnmarshalJSON(data []byte) error {
	type options LinkOptions
	var decoded options
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*o = LinkOptions(decoded)
	return nil
}

// IsDefault allows absent and explicit default objects to have the same
// runtime fingerprint and exactly the same links as before.
func (o *LinkOptions) IsDefault() bool {
	return o == nil || ((o.Mode == "" || o.Mode == "obfs") && o.Hostname == "" && o.FallbackIPv4 == "")
}

// The standard netip global-unicast check also accepts several special-use
// ranges, so explicitly exclude private, documentation, benchmarking,
// carrier-grade NAT, and other non-public/special-purpose IPv4 blocks.
var nonPublicFallbackV4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"),
	netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func publicFallbackIPv4(text string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(text)
	if err != nil || !a.Is4() || !a.IsGlobalUnicast() || a.IsPrivate() {
		return netip.Addr{}, false
	}
	for _, prefix := range nonPublicFallbackV4 {
		if prefix.Contains(a) {
			return netip.Addr{}, false
		}
	}
	return a, true
}

// validLookHostname checks only DNS syntax and rejects obvious local/special
// names. It deliberately makes no DNS request or ownership claim.
func validLookHostname(name string) bool {
	if len(name) > 253 || strings.HasSuffix(name, ".") {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	top := strings.ToLower(labels[len(labels)-1])
	switch top {
	case "localhost", "local", "internal", "home", "lan", "test", "invalid", "example", "onion", "arpa":
		return false
	}
	return strings.ContainsAny(top, "abcdefghijklmnopqrstuvwxyz")
}

// Validate rejects mode combinations and destination syntax that could
// accidentally permit dynamic fallback or forwarding to special-use ranges.
// Runtime preflight must additionally reject addresses of local interfaces.
func (o *LinkOptions) Validate() error {
	if o.IsDefault() {
		return nil
	}
	if o.Mode != "quic" {
		return errors.New("Tsubasa link must be default obfs or opt-in quic")
	}
	if !validLookHostname(o.Hostname) {
		return errors.New("Tsubasa QUIC link requires an authorized DNS hostname")
	}
	if _, ok := publicFallbackIPv4(o.FallbackIPv4); !ok {
		return errors.New("Tsubasa QUIC fallback requires an authorized public IPv4 address")
	}
	return nil
}

// PinnedIPv4 identifies the single fallback destination for runtime preflight.
func (o *LinkOptions) PinnedIPv4() (netip.Addr, bool) {
	if o.IsDefault() || o.Validate() != nil {
		return netip.Addr{}, false
	}
	return publicFallbackIPv4(o.FallbackIPv4)
}

// ValidateTransport checks the advertised mode against the server transport.
// Upstream's URI parser accepts QUIC look for UDP and faketcp-auto, not
// faketcp alone. Server auto maps to the client's faketcp-auto spelling.
func (o *LinkOptions) ValidateTransport(transport string) error {
	if err := o.Validate(); err != nil {
		return err
	}
	switch transport {
	case "", "udp", "auto":
		return nil
	case "faketcp":
		if !o.IsDefault() {
			return errors.New("Tsubasa QUIC link requires UDP or auto transport")
		}
		return nil
	default:
		return errors.New("invalid Tsubasa server transport")
	}
}

// QueryValues contains only options supported by the upstream share-link
// format, using the default UDP transport.
func (o *LinkOptions) QueryValues() (url.Values, error) {
	return o.QueryValuesForTransport("")
}

func (o *LinkOptions) QueryValuesForTransport(transport string) (url.Values, error) {
	if err := o.ValidateTransport(transport); err != nil {
		return nil, err
	}
	var params url.Values
	if o.IsDefault() {
		params = url.Values{"obfs": {"tls"}}
	} else {
		params = url.Values{"look": {"quic"}, "hello": {"browser"}, "sni": {o.Hostname}}
	}
	switch transport {
	case "auto":
		params.Set("transport", "faketcp-auto")
	case "faketcp":
		params.Set("transport", "faketcp")
	}
	return params, nil
}

// ServerTOML matches the link without relying on client-chosen fallback
// destinations. Upstream's fixed look-site is resolved once and disables
// following client-selected sites; a literal IP prevents DNS rebinding.
// Upstream does not learn a site's response shape from an IP literal.
func (o *LinkOptions) ServerTOML() (string, error) {
	if err := o.Validate(); err != nil {
		return "", err
	}
	if o.IsDefault() {
		return "", nil
	}
	return "look = \"quic\"\nlook-site = " + strconv.Quote(net.JoinHostPort(o.FallbackIPv4, "443")) + "\n", nil
}
