package tsubasa

import (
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
	TunnelAddress string         `json:"tunnelAddress"`
	Clients       []RosterClient `json:"clients"`
	Server        *ServerOptions `json:"server,omitempty"`
	Link          *LinkOptions   `json:"link,omitempty"`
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
	c := Config{Binary: d.Binary, ListenIP: d.ListenIP, Port: d.Port, TunnelAddress: s.TunnelAddress, Gateway: true, Server: s.Server, Link: s.Link}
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
		if len(cl.AllowedIPs) != 1 {
			return Config{}, false, errors.New("Tsubasa requires exactly one fixed IPv4 per client")
		}
		a, err := netip.ParseAddr(cl.AllowedIPs[0])
		if err != nil {
			p, e := netip.ParsePrefix(cl.AllowedIPs[0])
			if e != nil || p.Bits() != 32 {
				return Config{}, false, errors.New("invalid Tsubasa client address")
			}
			a = p.Addr()
		}
		if !a.Is4() {
			return Config{}, false, errors.New("Tsubasa supports IPv4 only")
		}
		peer := Client{Name: stablePeerName(cl.Email), Password: cl.Password, IP: a.String()}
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
