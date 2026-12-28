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

// LinkOptions controls the advertised client profile and matching fallback; default is obfuscated UDP.
// Browser-look is opt-in and requires authorization for its hostname and public IPv4 endpoint.
type LinkOptions struct {
	Mode         string   `json:"mode,omitempty"`
	Hostname     string   `json:"hostname,omitempty"`
	FallbackIPv4 string   `json:"fallbackIPv4,omitempty"`
	Also         []string `json:"also,omitempty"`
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
	return o == nil || (o.isObfs() && o.Hostname == "" && o.FallbackIPv4 == "" && len(o.Also) == 0)
}

func (o *LinkOptions) isObfs() bool {
	return o == nil || o.Mode == "" || o.Mode == "obfs"
}

// RuntimeOptions drops client-only alternate UDP endpoint hints. Callers
// validate the complete requested link profile before selecting runtime options.
func (o *LinkOptions) RuntimeOptions() *LinkOptions {
	if o == nil {
		return nil
	}
	runtime := *o
	runtime.Also = nil
	if runtime.Mode == "none" {
		runtime.Mode = ""
	}
	if runtime.IsDefault() {
		return nil
	}
	return &runtime
}

// netip global-unicast includes special-use ranges; exclude private, documentation,
// benchmarking, carrier-grade NAT and other non-public blocks explicitly.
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

var nonPublicAlternateV6 = []netip.Prefix{
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func canonicalAlternate(text string) (string, bool) {
	a, err := netip.ParseAddr(text)
	var port uint16
	if err != nil {
		endpoint, err := netip.ParseAddrPort(text)
		if err != nil || endpoint.Port() == 0 {
			return "", false
		}
		a, port = endpoint.Addr(), endpoint.Port()
	}
	if a.Zone() != "" || a.Is4In6() {
		return "", false
	}
	if a.Is4() {
		if _, ok := publicFallbackIPv4(a.String()); !ok {
			return "", false
		}
	} else if a.Is6() && netip.MustParsePrefix("2000::/3").Contains(a) {
		for _, prefix := range nonPublicAlternateV6 {
			if prefix.Contains(a) {
				return "", false
			}
		}
	} else {
		return "", false
	}
	if port != 0 {
		return netip.AddrPortFrom(a, port).String(), true
	}
	return a.String(), true
}

func (o *LinkOptions) alternateEndpoints() ([]string, error) {
	if o == nil {
		return nil, nil
	}
	if len(o.Also) > 4 {
		return nil, errors.New("Tsubasa allows at most four additional UDP endpoints")
	}
	seen := make(map[string]bool, len(o.Also))
	alternate := make([]string, 0, len(o.Also))
	for _, text := range o.Also {
		endpoint, ok := canonicalAlternate(text)
		if !ok || seen[endpoint] {
			return nil, errors.New("Tsubasa additional endpoints must be distinct authorized public IP addresses or IP:port")
		}
		seen[endpoint] = true
		alternate = append(alternate, endpoint)
	}
	return alternate, nil
}

// Validate rejects incompatible modes and dynamic or special-use fallback targets.
// Runtime preflight also rejects local interface addresses.
func (o *LinkOptions) Validate() error {
	if o == nil {
		return nil
	}
	if _, err := o.alternateEndpoints(); err != nil {
		return err
	}
	if o.isObfs() || o.Mode == "none" {
		if o.Hostname != "" || o.FallbackIPv4 != "" {
			return errors.New("Tsubasa obfs profile does not accept browser-look fallback settings")
		}
		return nil
	}
	if o.Mode != "quic" && o.Mode != "tls" {
		return errors.New("Tsubasa link mode must be obfs, none, quic, or tls")
	}
	if !validLookHostname(o.Hostname) {
		return errors.New("Tsubasa browser-look link requires an authorized DNS hostname")
	}
	if _, ok := publicFallbackIPv4(o.FallbackIPv4); !ok {
		return errors.New("Tsubasa browser-look fallback requires an authorized public IPv4 address")
	}
	return nil
}

// PinnedIPv4 identifies the single fallback destination for runtime preflight.
func (o *LinkOptions) PinnedIPv4() (netip.Addr, bool) {
	if o.isObfs() || o.Mode == "none" || o.Validate() != nil {
		return netip.Addr{}, false
	}
	return publicFallbackIPv4(o.FallbackIPv4)
}

// ValidateTransport requires QUIC and alternates on UDP/auto, TLS on FakeTCP.
// Auto maps to the client's faketcp-auto spelling.
func (o *LinkOptions) ValidateTransport(transport string) error {
	if err := o.Validate(); err != nil {
		return err
	}
	switch transport {
	case "", "udp", "auto":
		if o != nil && o.Mode == "tls" {
			return errors.New("Tsubasa TLS look requires FakeTCP transport")
		}
		return nil
	case "faketcp":
		if o != nil && o.Mode == "quic" {
			return errors.New("Tsubasa QUIC link requires UDP or auto transport")
		}
		if o != nil && len(o.Also) != 0 {
			return errors.New("Tsubasa additional endpoints require UDP or auto transport")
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
	if o.isObfs() {
		params = url.Values{"obfs": {"tls"}}
	} else if o.Mode == "none" {
		params = url.Values{"obfs": {"none"}}
	} else {
		params = url.Values{"look": {o.Mode}, "hello": {"browser"}, "sni": {o.Hostname}}
	}
	switch transport {
	case "auto":
		params.Set("transport", "faketcp-auto")
	case "faketcp":
		params.Set("transport", "faketcp")
	}
	if alternates, _ := o.alternateEndpoints(); len(alternates) != 0 {
		params.Set("also", strings.Join(alternates, ","))
	}
	return params, nil
}

// ServerTOML pins look-site to a literal address, disabling dynamic fallback and DNS rebinding.
// Upstream cannot learn the site's response shape from an IP literal.
func (o *LinkOptions) ServerTOML() (string, error) {
	if err := o.Validate(); err != nil {
		return "", err
	}
	if o.isObfs() || o.Mode == "none" {
		return "", nil
	}
	return "look = " + strconv.Quote(o.Mode) + "\nlook-site = " + strconv.Quote(net.JoinHostPort(o.FallbackIPv4, "443")) + "\n", nil
}
