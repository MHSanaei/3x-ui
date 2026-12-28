package tsubasa

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RelayLinkOptions advertises an authorized first relay only to assigned roster members.
// Chain, carry and peer credentials are distinct.
type RelayLinkOptions struct {
	Enabled   bool     `json:"enabled"`
	Endpoint  string   `json:"endpoint"`
	Password  string   `json:"password"`
	Transport string   `json:"transport,omitempty"`
	Mode      string   `json:"mode,omitempty"`
	Hostname  string   `json:"hostname,omitempty"`
	Clients   []string `json:"clients,omitempty"`
}

func (o *RelayLinkOptions) UnmarshalJSON(data []byte) error {
	bad := errors.New("invalid Tsubasa relay link settings")
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return bad
	}
	seen := make(map[string]bool, 7)
	for decoder.More() {
		token, err = decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return bad
		}
		switch key {
		case "enabled", "endpoint", "password", "transport", "mode", "hostname", "clients":
		default:
			return bad
		}
		seen[key] = true
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return bad
		}
	}
	token, err = decoder.Token()
	if err != nil || token != json.Delim('}') || !seen["enabled"] || !seen["endpoint"] || !seen["password"] {
		return bad
	}
	if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
		return bad
	}
	type options RelayLinkOptions
	var decoded options
	if json.Unmarshal(data, &decoded) != nil {
		return bad
	}
	*o = RelayLinkOptions(decoded)
	return nil
}

func canonicalRelayEndpoint(endpoint string) (string, error) {
	bad := errors.New("Tsubasa relay endpoint requires an authorized public host and port")
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || host == "" {
		return "", bad
	}
	value, err := strconv.Atoi(port)
	if err != nil || value < 1 || value > 65535 || strconv.Itoa(value) != port {
		return "", bad
	}
	if a, err := netip.ParseAddr(host); err == nil {
		canonical, ok := canonicalAlternate(a.String())
		if !ok {
			return "", bad
		}
		host = canonical
	} else if !validLookHostname(host) {
		return "", bad
	} else {
		host = strings.ToLower(host)
	}
	return net.JoinHostPort(host, port), nil
}

func validRelaySecret(value string) bool {
	return len(value) >= 16 && len(value) <= 256 && utf8.ValidString(value) &&
		strings.IndexFunc(value, func(r rune) bool { return unicode.IsControl(r) || !unicode.IsPrint(r) }) < 0
}

func (o *RelayLinkOptions) Validate() error {
	if o == nil {
		return nil
	}
	if _, err := canonicalRelayEndpoint(o.Endpoint); err != nil {
		return err
	}
	if !validRelaySecret(o.Password) {
		return errors.New("Tsubasa relay chain credential must be printable and 16 to 256 bytes")
	}
	switch o.Transport {
	case "", "udp", "auto", "faketcp":
	default:
		return errors.New("invalid Tsubasa relay transport")
	}
	switch o.Mode {
	case "", "obfs", "none":
		if o.Hostname != "" {
			return errors.New("Tsubasa relay obfuscation profile does not accept a look hostname")
		}
	case "quic":
		if o.Transport == "faketcp" || !validLookHostname(o.Hostname) {
			return errors.New("Tsubasa relay QUIC look requires UDP or auto and an authorized hostname")
		}
	case "tls":
		if o.Transport != "faketcp" || !validLookHostname(o.Hostname) {
			return errors.New("Tsubasa relay TLS look requires FakeTCP and an authorized hostname")
		}
	default:
		return errors.New("invalid Tsubasa relay link mode")
	}
	if len(o.Clients) > 64 || o.Enabled && len(o.Clients) == 0 {
		return errors.New("enabled Tsubasa relay links require explicitly assigned clients")
	}
	seen := make(map[string]bool, len(o.Clients))
	for _, email := range o.Clients {
		key := strings.ToLower(email)
		if email == "" || email != strings.TrimSpace(email) || seen[key] {
			return errors.New("invalid or duplicate Tsubasa relay client assignment")
		}
		seen[key] = true
	}
	return nil
}

func (o *RelayLinkOptions) ValidateRoster(carryPassword string, carryEnabled bool, clients []RosterClient) error {
	if err := o.Validate(); err != nil || o == nil {
		return err
	}
	if o.Enabled && !carryEnabled {
		return errors.New("Tsubasa carried links require an enabled carry listener")
	}
	if o.Password == carryPassword {
		return errors.New("Tsubasa first-hop and carry credentials must be distinct")
	}
	known := make(map[string]bool, len(clients))
	for _, client := range clients {
		if o.Password == client.Password {
			return errors.New("Tsubasa relay chain and end-user credentials must be distinct")
		}
		known[client.Email] = true
	}
	for _, email := range o.Clients {
		if !known[email] {
			return errors.New("Tsubasa relay assignment does not match the normalized roster")
		}
	}
	return nil
}

func (o *RelayLinkOptions) Assigned(email string) bool {
	if o == nil || !o.Enabled {
		return false
	}
	for _, assigned := range o.Clients {
		if assigned == email {
			return true
		}
	}
	return false
}

// LinkProfile returns the assigned carried peer's authority and query.
// The caller must authorize the end peer and verify the matching carry runtime.
func (o *RelayLinkOptions) LinkProfile(email string) (string, url.Values, error) {
	if err := o.Validate(); err != nil {
		return "", nil, err
	}
	if !o.Assigned(email) {
		return "", nil, errors.New("Tsubasa relay link is not assigned")
	}
	authority, err := canonicalRelayEndpoint(o.Endpoint)
	if err != nil {
		return "", nil, err
	}
	query := url.Values{"via": {o.Password}}
	switch o.Transport {
	case "auto":
		query.Set("transport", "faketcp-auto")
	case "faketcp":
		query.Set("transport", "faketcp")
	}
	switch o.Mode {
	case "", "obfs":
		query.Set("obfs", "tls")
	case "none":
		query.Set("obfs", "none")
	case "quic", "tls":
		query.Set("look", o.Mode)
		query.Set("hello", "browser")
		query.Set("sni", o.Hostname)
	}
	return authority, query, nil
}
