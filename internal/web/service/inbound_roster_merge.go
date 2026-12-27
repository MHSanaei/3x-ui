package service

import (
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"gorm.io/gorm"
)

// rosterCredential is what a renamed client keeps: the protocol's own secret.
func rosterCredential(protocol model.Protocol, c model.Client) string {
	switch protocol {
	case model.Trojan, model.Shadowsocks, model.MASQUE:
		return c.Password
	case model.Hysteria:
		return c.Auth
	case model.WireGuard, model.AmneziaWG:
		return c.PublicKey
	case model.MTProto:
		return c.Secret
	default:
		return c.ID
	}
}

// keepUnremovedClients adds back to a master's scoped push the stored clients of
// other owners that it neither lists nor removed, and names them as retained.
func (s *InboundService) keepUnremovedClients(tx *gorm.DB, inbound, stored *model.Inbound, fields map[string]any,
	storedClients, pushed []model.Client,
) ([]model.Client, map[string]struct{}, error) {
	listed := make(map[string]struct{}, len(pushed)+len(inbound.RemovedClients))
	credentials := make(map[string]struct{}, len(pushed))
	for _, c := range pushed {
		listed[strings.TrimSpace(c.Email)] = struct{}{}
		credentials[rosterCredential(inbound.Protocol, c)] = struct{}{}
	}
	for _, email := range inbound.RemovedClients {
		listed[email] = struct{}{}
	}
	delete(credentials, "")
	retained := make(map[string]struct{})
	for _, c := range storedClients {
		email := strings.TrimSpace(c.Email)
		if _, ok := listed[email]; ok || email == "" {
			continue
		}
		if _, renamed := credentials[rosterCredential(inbound.Protocol, c)]; !renamed {
			retained[email] = struct{}{}
		}
	}
	if len(retained) == 0 {
		return pushed, nil, nil
	}

	if guid := strings.TrimSpace(s.MasterGuid); guid != "" {
		for _, batch := range chunkStrings(slices.Collect(maps.Keys(retained)), sqlInChunk) {
			var own []string
			if err := tx.Model(&model.ClientRecord{}).Where("email IN ? AND replica_owner_guid = ?", batch, guid).
				Pluck("email", &own).Error; err != nil {
				return nil, nil, err
			}
			for _, email := range own {
				delete(retained, email)
			}
		}
	}
	if len(retained) == 0 {
		return pushed, nil, nil
	}

	storedFields, _ := settingsObject(stored.Settings)
	storedEntries, _ := storedFields["clients"].([]any)
	kept := make([]any, 0, len(retained))
	added := make(map[string]struct{}, len(retained))
	for _, entry := range storedEntries {
		_, email := clientEntryEmail(entry)
		email = strings.TrimSpace(email)
		if _, ok := retained[email]; !ok {
			continue
		}
		if _, dup := added[email]; !dup {
			added[email] = struct{}{}
			kept = append(kept, entry)
		}
	}
	// The push's own clients were fitted to its method and flow setting before this.
	method, _ := fields["method"].(string)
	regenerateMismatchedShadowsocksKeys(method, kept)
	if inbound.DisableFlow {
		clearClientFlows(kept)
	}
	entries, _ := fields["clients"].([]any)
	entries = dropOtherSpellings(inbound.Id, entries, retained)
	entries, err := s.moveOffKeptAddresses(tx, inbound, entries, kept, storedClients)
	if err != nil {
		return nil, nil, err
	}
	fields["clients"] = append(slices.Clip(entries), kept...)
	settings, err := encodeSettings(fields)
	if err != nil {
		return nil, nil, err
	}
	inbound.Settings = settings
	merged, err := ParseInboundSettingsClients(settings)
	return merged, retained, err
}

// dropOtherSpellings leaves out pushed clients whose email a kept one holds in another case:
// Xray's user index ignores case, and a second spelling stops the whole core.
func dropOtherSpellings(inboundID int, entries []any, retained map[string]struct{}) []any {
	held := make(map[string]string, len(retained))
	for email := range retained {
		held[strings.ToLower(email)] = email
	}
	return slices.DeleteFunc(slices.Clone(entries), func(entry any) bool {
		_, email := clientEntryEmail(entry)
		stored, taken := held[strings.ToLower(strings.TrimSpace(email))]
		if taken {
			logger.Warningf("inbound %d: pushed client %.64q left out: %.64q is another master's client", inboundID, email, stored)
		}
		return taken
	})
}

// moveOffKeptAddresses gives pushed clients that claim a kept client's tunnel address a free one:
// masters that allocate while apart hand out the same address, and only one peer can hold it.
func (s *InboundService) moveOffKeptAddresses(tx *gorm.DB, inbound *model.Inbound, entries, kept []any, stored []model.Client) ([]any, error) {
	if inbound.Protocol != model.WireGuard && inbound.Protocol != model.AmneziaWG {
		return entries, nil
	}
	keptClients, err := settingsEntriesToClients(kept)
	if err != nil {
		return nil, err
	}
	clients, err := settingsEntriesToClients(entries)
	if err != nil {
		return nil, err
	}
	claimed, pushed := tunnelClaims(keptClients...), tunnelClaims(clients...)
	if !tunnelAddressTaken(pushed, claimed) {
		return entries, nil
	}
	elsewhere, err := s.clientService.otherTunnelAllowedIPs(tx, s, inbound.Id, nil)
	if err != nil {
		return nil, err
	}
	pool, err := newTunnelAddressPool(inbound, slices.Concat(pushed, claimed, slices.Collect(maps.Keys(elsewhere))))
	if err != nil {
		return nil, err
	}
	storedByEmail := make(map[string]model.Client, len(stored))
	for _, c := range stored {
		storedByEmail[c.Email] = c
	}

	out := make([]any, 0, len(entries))
	for i, entry := range entries {
		c := &clients[i]
		if !tunnelAddressTaken(tunnelClaims(*c), claimed) {
			out = append(out, entry)
			continue
		}
		// An address this node already moved the client to stays, until the master adopts it.
		others := slices.Concat(claimed, tunnelClaims(clients[:i]...), tunnelClaims(clients[i+1:]...))
		before := storedByEmail[c.Email]
		if c.AllowedIPs, err = pool.move(c.AllowedIPs, before.AllowedIPs, claimed, others); err == nil {
			for d := range c.WireguardDevices {
				device := &c.WireguardDevices[d]
				var was []string
				if at := slices.IndexFunc(before.WireguardDevices, func(b model.WireguardDevice) bool { return b.Id == device.Id }); at >= 0 {
					was = before.WireguardDevices[at].AllowedIPs
				}
				if device.AllowedIPs, err = pool.move(device.AllowedIPs, was, claimed, others); err != nil {
					break
				}
			}
		}
		if err != nil {
			logger.Warningf("inbound %d: pushed client %.64q left out: another master's client holds its address: %v", inbound.Id, c.Email, err)
			*c = model.Client{}
			continue
		}
		m, _ := clientEntryEmail(entry)
		m["allowedIPs"] = c.AllowedIPs
		if len(c.WireguardDevices) > 0 {
			m["wireguardDevices"] = c.WireguardDevices
		}
		out = append(out, entry)
	}
	return out, nil
}

// tunnelClaims lists the addresses clients hold; a legacy peer's default route claims none.
func tunnelClaims(clients ...model.Client) []string {
	var claims []string
	for _, c := range clients {
		claims = append(claims, model.WireguardAllowedIPs(c)...)
	}
	return slices.DeleteFunc(claims, isWireguardDefaultRoute)
}

func tunnelAddressTaken(entries, claimed []string) bool {
	_, taken := wireguardAllowedIPsOverlap(entries, claimed)
	return taken != ""
}

type tunnelAddressPool struct {
	used           []string
	v4Base, v6Base string
	widen          bool
}

func newTunnelAddressPool(inbound *model.Inbound, used []string) (*tunnelAddressPool, error) {
	if inbound.Protocol == model.AmneziaWG {
		v4Base, v6Base, err := defaultAmneziaWGSubnetBases(inbound.Settings)
		return &tunnelAddressPool{used: used, v4Base: v4Base, v6Base: v6Base}, err
	}
	v4Base := explicitWireguardSubnetBase(inbound.Settings)
	if v4Base == "" {
		v4Base = wireguardAllocationBase(used, defaultWireguardBase)
	}
	return &tunnelAddressPool{used: used, v4Base: v4Base, widen: true}, nil
}

func (p *tunnelAddressPool) take(like netip.Addr) (string, error) {
	base, widen := p.v4Base, p.widen
	if like.Is6() {
		if base, widen = p.v6Base, false; base == "" {
			base = netip.PrefixFrom(like, 64).Masked().String()
		}
	}
	addr, err := allocateWireguardAddress(p.used, base, widen)
	if err == nil {
		p.used = append(p.used, addr)
	}
	return addr, err
}

// move replaces the host addresses a kept client claims and drops a claimed range: a routed
// network belongs to its first holder, and no free one could stand in for it.
func (p *tunnelAddressPool) move(addrs, before, claimed, others []string) ([]string, error) {
	taken := func(entry string) bool {
		return !isWireguardDefaultRoute(entry) && tunnelAddressTaken([]string{entry}, claimed)
	}
	if !slices.ContainsFunc(addrs, taken) {
		return addrs, nil
	}
	if len(before) > 0 && !tunnelAddressTaken(before, others) {
		return before, nil
	}
	out := make([]string, 0, len(addrs))
	for _, entry := range addrs {
		if !taken(entry) {
			out = append(out, entry)
			continue
		}
		claim, _ := parseWireguardAllowedIP(entry)
		if !claim.IsSingleIP() {
			continue
		}
		addr, err := p.take(claim.Addr())
		if err != nil {
			return nil, err
		}
		out = append(out, addr)
	}
	if len(out) == 0 {
		addr, err := p.take(netip.IPv4Unspecified())
		if err != nil {
			return nil, err
		}
		out = append(out, addr)
	}
	return out, nil
}
