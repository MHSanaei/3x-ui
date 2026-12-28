package tsubasa

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// InboundDraft separates panel data from the administrator-supplied executable path.
type InboundDraft struct {
	ID               int
	NodeID           *int
	Enable           bool
	ExpiryTime       int64 // Unix milliseconds; negative/first-use expiry is not supported.
	Total            int64
	Binary, ListenIP string
	Port             int
	Settings         string
}

type RosterClient struct {
	Email        string   `json:"email"`
	Password     string   `json:"password"`
	AllowedIPs   []string `json:"allowedIPs"`
	Enable       bool     `json:"enable"`
	ExpiryTime   int64    `json:"expiryTime"`
	TotalGB      int64    `json:"totalGB"`
	LimitIP      int      `json:"limitIp"`
	Reset        int      `json:"reset"`
	ResetMax     int      `json:"resetMax"`
	ResetDay     int      `json:"resetDay"`
	ResetWeekday int      `json:"resetWeekday"`
	TrafficReset string   `json:"trafficReset"`
}

type InboundSettings struct {
	TunnelAddress   string            `json:"tunnelAddress"`
	TunnelAddressV6 string            `json:"tunnelAddressV6,omitempty"`
	Clients         []RosterClient    `json:"clients"`
	Server          *ServerOptions    `json:"server,omitempty"`
	Link            *LinkOptions      `json:"link,omitempty"`
	Carry           *CarryOptions     `json:"carry,omitempty"`
	Relay           *RelayLinkOptions `json:"relay,omitempty"`
}

// UnmarshalJSON preserves existing fields but rejects ambiguous carry/relay objects.
// Stored ports and credentials must agree with collision and subscription validation.
func (s *InboundSettings) UnmarshalJSON(raw []byte) error {
	type settings InboundSettings
	dec := json.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return errors.New("invalid Tsubasa inbound settings")
	}
	seen := make(map[string]bool, 2)
	for dec.More() {
		token, err = dec.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return errors.New("invalid Tsubasa inbound settings")
		}
		var value json.RawMessage
		if err = dec.Decode(&value); err != nil {
			return errors.New("invalid Tsubasa inbound settings")
		}
		canonical := strings.ToLower(key)
		if canonical == "carry" || canonical == "relay" {
			if seen[canonical] || key != canonical || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return errors.New("invalid or ambiguous Tsubasa carry/relay settings")
			}
			seen[canonical] = true
		}
	}
	var decoded settings
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	*s = InboundSettings(decoded)
	return nil
}

func stablePeerName(email string) string {
	h := sha256.Sum256([]byte(email))
	return "peer_" + hex.EncodeToString(h[:16])
}

// ConfigForInbound validates the entire roster, including disabled peers.
// An empty active set is a stop request.
func ConfigForInbound(d InboundDraft, now time.Time) (Config, bool, error) {
	if !filepath.IsAbs(d.Binary) {
		return Config{}, false, errors.New("binary must be an explicit absolute path")
	}
	return activeRoster(d, now)
}

// ActivePeer returns the same password and address the server accepts, without running a binary.
func ActivePeer(d InboundDraft, now time.Time, email string) (Client, int, bool) {
	cfg, on, err := activeRoster(d, now)
	if err != nil || !on {
		return Client{}, 0, false
	}
	name := stablePeerName(email)
	for _, peer := range cfg.Clients {
		if peer.Name == name {
			prefix, _ := netip.ParsePrefix(cfg.TunnelAddress)
			return peer, prefix.Bits(), true
		}
	}
	return Client{}, 0, false
}

func activeRoster(d InboundDraft, now time.Time) (Config, bool, error) {
	if d.NodeID != nil {
		return Config{}, false, errors.New("Tsubasa is local only")
	}
	if d.Total != 0 || d.ExpiryTime < 0 {
		return Config{}, false, errors.New("Tsubasa does not support quotas or first-use expiry")
	}
	var s InboundSettings
	if err := json.Unmarshal([]byte(d.Settings), &s); err != nil {
		return Config{}, false, errors.New("invalid Tsubasa settings JSON")
	}
	c := Config{Binary: d.Binary, ListenIP: d.ListenIP, Port: d.Port, TunnelAddress: s.TunnelAddress, TunnelAddressV6: s.TunnelAddressV6, Gateway: true, Server: s.Server, Link: s.Link, Carry: s.Carry}
	v6, err := parseTunnelIPv6(c.TunnelAddressV6)
	if err != nil {
		return Config{}, false, err
	}
	if v6.IsValid() {
		c.TunnelAddressV6 = v6.String()
	}
	c.Server.normalizeModes(&c.Gateway)
	if c.Server != nil && c.Server.Transport == "udp" {
		c.Server.Transport = ""
	}
	if c.Server != nil && c.Server.PortEnd != nil && *c.Server.PortEnd == c.Port {
		c.Server.PortEnd = nil
	}
	if c.Server.empty() {
		c.Server = nil
	}
	active := make([]Client, 0, len(s.Clients))
	all := make([]Client, 0, len(s.Clients))
	emails := map[string]bool{}
	for _, cl := range s.Clients {
		if cl.Email == "" || cl.Email != strings.TrimSpace(cl.Email) || emails[strings.ToLower(cl.Email)] {
			return Config{}, false, errors.New("empty or duplicate Tsubasa client identity")
		}
		emails[strings.ToLower(cl.Email)] = true
		if cl.ExpiryTime < 0 || cl.TotalGB != 0 || cl.LimitIP != 0 || cl.Reset != 0 || cl.ResetMax != 0 || cl.ResetDay != 0 || cl.ResetWeekday != 0 || (cl.TrafficReset != "" && cl.TrafficReset != "never") {
			return Config{}, false, errors.New("Tsubasa does not support quotas, IP limits, recurring reset or first-use expiry")
		}
		ipv4, ipv6, err := ParseClientAddresses(cl.AllowedIPs, v6.IsValid())
		if err != nil {
			return Config{}, false, err
		}
		peer := Client{Name: stablePeerName(cl.Email), Password: cl.Password, IP: ipv4, IPv6: ipv6}
		all = append(all, peer)
		if cl.Enable && (cl.ExpiryTime == 0 || cl.ExpiryTime > now.UnixMilli()) {
			active = append(active, peer)
		}
	}
	// Validate server/address fields, even if a panel draft has no clients.
	c.Clients = all
	if err := c.validateRoster(false); err != nil {
		return Config{}, false, err
	}
	carryPassword, carryEnabled := "", false
	if s.Carry != nil {
		carryPassword, carryEnabled = s.Carry.Password, s.Carry.Enabled
	}
	if err := s.Relay.ValidateRoster(carryPassword, carryEnabled, s.Clients); err != nil {
		return Config{}, false, err
	}
	c.Carry = c.Carry.RuntimeOptions()
	c.Link = c.Link.RuntimeOptions()
	if c.Link.IsDefault() {
		c.Link = nil
	}
	c.Clients = active
	sort.Slice(c.Clients, func(i, j int) bool { return c.Clients[i].Name < c.Clients[j].Name })
	shouldRun := d.Enable && (d.ExpiryTime == 0 || d.ExpiryTime > now.UnixMilli()) && len(c.Clients) > 0
	if !shouldRun {
		c.Clients = nil
	}
	return c, shouldRun, nil
}
