package service

import (
	"cmp"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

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

var errPushOutrun = common.NewError("the inbound changed on this node while the push was checked, send it again")

// keepUnclaimedParts puts what a push does not name as changed back to what this node has. Clients that were
// changed for one protocol are of no use in another, so they claim theirs.
func keepUnclaimedParts(push, stored *model.Inbound) error {
	if stored.Protocol != push.Protocol && len(push.ChangedClients) > 0 {
		push.ChangedFields = append(slices.Clip(push.ChangedFields), runtime.InboundPartProtocol)
	}
	for part, keep := range map[string]func() error{
		runtime.InboundPartProtocol: func() error {
			settings, err := settingsWithClientsOf(stored.Settings, push.Settings)
			push.Protocol, push.Settings = stored.Protocol, settings
			push.StreamSettings, push.Sniffing = stored.StreamSettings, stored.Sniffing
			return err
		},
		runtime.InboundPartAddress: func() error {
			push.Tag, push.Listen, push.Port = stored.Tag, stored.Listen, stored.Port
			return nil
		},
		runtime.InboundPartShare: func() error {
			push.ShareAddrStrategy, push.ShareAddr = stored.ShareAddrStrategy, stored.ShareAddr
			return nil
		},
		runtime.InboundPartReset: func() error {
			push.TrafficReset, push.TrafficResetDay = stored.TrafficReset, stored.TrafficResetDay
			push.TrafficResetZone, push.PreserveClientTraffic = stored.TrafficResetZone, stored.PreserveClientTraffic
			return nil
		},
		runtime.InboundPartRemark:      func() error { push.Remark = stored.Remark; return nil },
		runtime.InboundPartEnable:      func() error { push.Enable = stored.Enable; return nil },
		runtime.InboundPartTotal:       func() error { push.Total = stored.Total; return nil },
		runtime.InboundPartExpiry:      func() error { push.ExpiryTime = stored.ExpiryTime; return nil },
		runtime.InboundPartSubSort:     func() error { push.SubSortIndex = stored.SubSortIndex; return nil },
		runtime.InboundPartSubExclude:  func() error { push.ExcludeFromSub = stored.ExcludeFromSub; return nil },
		runtime.InboundPartDisableFlow: func() error { push.DisableFlow = stored.DisableFlow; return nil },
	} {
		if !slices.Contains(push.ChangedFields, part) {
			if err := keep(); err != nil {
				return err
			}
		}
	}
	return nil
}

func settingsWithClientsOf(settings, other string) (string, error) {
	from, _ := settingsObject(other)
	clients, listed := from["clients"]
	fields, readable := settingsObject(settings)
	if !readable && !listed {
		return settings, nil
	}
	if !readable {
		return "", common.NewError("the stored inbound settings cannot be read")
	}
	delete(fields, "clients")
	if listed {
		fields["clients"] = clients
	}
	return encodeSettings(fields)
}

// samePushedParts reports that nothing a push can leave as the node has it differs between two reads.
func samePushedParts(a, b model.Inbound) (bool, error) {
	if a.Settings == b.Settings {
		a.Settings, b.Settings = "", ""
	}
	before, err := runtime.NewInboundBase(&a, 0, []model.Client{})
	if err != nil {
		return false, err
	}
	now, err := runtime.NewInboundBase(&b, 0, []model.Client{})
	return err == nil && maps.Equal(before.Fields, now.Fields), err
}

// removalSlack makes up for the time a push is under way and for clocks that are a little apart.
const removalSlack = time.Minute

// clientsMadeSinceRemoval names the stored clients that a push calls removed but does not mean: they were made
// under the email of a removed client after that one was removed.
func clientsMadeSinceRemoval(inbound *model.Inbound, stored []model.Client, now time.Time) map[string]struct{} {
	if len(inbound.RemovedStamps) != len(inbound.RemovedClients) || len(inbound.RemovedAgo) != len(inbound.RemovedClients) {
		return nil
	}
	madeAt := make(map[string]int64, len(stored))
	for _, c := range stored {
		madeAt[strings.TrimSpace(c.Email)] = c.CreatedAt
	}
	since := make(map[string]struct{})
	for i, email := range inbound.RemovedClients {
		removedAt := now.UnixMilli() - inbound.RemovedAgo[i]
		known, made := inbound.RemovedStamps[i], madeAt[email]
		if known != 0 && made != known && made > removedAt-removalSlack.Milliseconds() {
			since[email] = struct{}{}
		}
	}
	return since
}

// keepUnremovedClients adds back to a master's scoped push the stored clients it neither changed nor
// removed, and names them as retained. A push that does not name its changes claims every client it lists.
func (s *InboundService) keepUnremovedClients(tx *gorm.DB, inbound, stored *model.Inbound, fields map[string]any,
	storedClients, pushed []model.Client,
) ([]model.Client, map[string]struct{}, error) {
	listing, _ := fields["clients"].([]any)
	entries := listing
	if inbound.NamesChanges {
		changed := make(map[string]struct{}, len(inbound.ChangedClients))
		for _, email := range inbound.ChangedClients {
			changed[email] = struct{}{}
		}
		unclaimed := func(email string) bool {
			_, ok := changed[strings.TrimSpace(email)]
			return !ok
		}
		entries = slices.DeleteFunc(slices.Clone(entries), func(entry any) bool {
			_, email := clientEntryEmail(entry)
			return unclaimed(email)
		})
		pushed = slices.DeleteFunc(slices.Clone(pushed), func(c model.Client) bool { return unclaimed(c.Email) })
	}
	listed := make(map[string]struct{}, len(pushed)+len(inbound.RemovedClients))
	credentials := make(map[string]struct{}, len(pushed))
	for _, c := range pushed {
		listed[strings.TrimSpace(c.Email)] = struct{}{}
		credentials[rosterCredential(inbound.Protocol, c)] = struct{}{}
	}
	madeSince := clientsMadeSinceRemoval(inbound, storedClients, time.Now())
	for _, email := range inbound.RemovedClients {
		if _, another := madeSince[email]; !another {
			listed[email] = struct{}{}
		}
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
	// A push with named changes and removals is complete; an older one can lack a removal of its own client.
	if guid := strings.TrimSpace(s.MasterGuid); guid != "" && !inbound.NamesChanges {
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
	if len(retained) == 0 && len(entries) == len(listing) {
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
	entries = dropOtherSpellings(inbound.Id, entries, retained)
	entries, err := s.moveOffKeptAddresses(tx, inbound, entries, kept, storedClients)
	if err != nil {
		return nil, nil, err
	}
	fields["clients"] = inOrderOf(listing, entries, kept)
	settings, err := encodeSettings(fields)
	if err != nil {
		return nil, nil, err
	}
	inbound.Settings = settings
	merged, err := ParseInboundSettingsClients(settings)
	return merged, retained, err
}

// inOrderOf lists changed and kept entries in the order the master has them, then the ones it does not have.
func inOrderOf(listing, changed, kept []any) []any {
	places := make(map[string]int, len(listing))
	for i, entry := range listing {
		_, email := clientEntryEmail(entry)
		places[strings.TrimSpace(email)] = i
	}
	place := func(entry any) int {
		_, email := clientEntryEmail(entry)
		if at, ok := places[strings.TrimSpace(email)]; ok {
			return at
		}
		return len(listing)
	}
	out := slices.Concat(changed, kept)
	slices.SortStableFunc(out, func(a, b any) int { return cmp.Compare(place(a), place(b)) })
	return out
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
