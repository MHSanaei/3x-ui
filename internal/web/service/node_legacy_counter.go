package service

import (
	"hash/maphash"
	"maps"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

var legacyCounterSeed = maphash.MakeSeed()

type legacyCounterDomain struct {
	fingerprint uint64
	membership  uint64
	counter     nodeTrafficCounter
	copies      int
}

type legacyCounterMembership struct {
	InboundID, ClientID int
	Incarnation         string
}

func (m legacyCounterMembership) fingerprint() uint64 {
	return maphash.Comparable(legacyCounterSeed, m)
}

type legacyCounterObservation struct {
	node       model.Node
	move       NodeMovePollStamp
	resetEpoch uint64
	domains    map[string]legacyCounterDomain
}

// legacyCounterDomains records uniform counters and their exact contributing
// bindings. One unordered fingerprint per email avoids retaining credentials
// or individual attachment lists across polls.
func legacyCounterDomains(snap *runtime.TrafficSnapshot, configured [][]model.Client) map[string]legacyCounterDomain {
	type sample struct {
		legacyCounterDomain
		slot    int
		invalid bool
	}
	type binding struct {
		inboundID, port                                 int
		tag, listen, origin                             string
		protocol                                        model.Protocol
		createdAt                                       int64
		id, password, auth, secret, public, shared, sub string
	}
	samples := make(map[string]sample)
	for slot, inbound := range snap.Inbounds {
		if inbound == nil {
			continue
		}
		bindings := make(map[string]uint64, len(configured[slot]))
		for _, client := range configured[slot] {
			if _, duplicate := bindings[client.Email]; duplicate || len(client.WireguardDevices) != 0 {
				bindings[client.Email] = 0
				continue
			}
			bindings[client.Email] = maphash.Comparable(legacyCounterSeed, binding{
				inboundID: inbound.Id, port: inbound.Port, tag: inbound.Tag, listen: strings.TrimSpace(inbound.Listen),
				origin: inbound.OriginNodeGuid, protocol: inbound.Protocol, createdAt: client.CreatedAt,
				id: client.ID, password: client.Password, auth: client.Auth, secret: client.Secret,
				public: client.PublicKey, shared: client.PreSharedKey, sub: client.SubID,
			})
		}
		for _, stat := range inbound.ClientStats {
			current := samples[stat.Email]
			counter := nodeTrafficCounter{Up: stat.Up, Down: stat.Down}
			key := bindings[stat.Email]
			current.invalid = current.invalid || key == 0 || stat.Up < 0 || stat.Down < 0 ||
				current.copies != 0 && (current.slot == slot || current.counter != counter)
			current.fingerprint ^= key
			current.counter = counter
			current.copies++
			current.slot = slot
			samples[stat.Email] = current
		}
	}
	domains := make(map[string]legacyCounterDomain, len(samples))
	for email, current := range samples {
		if !current.invalid {
			domains[email] = current.legacyCounterDomain
		}
	}
	return domains
}

// Bind counter domains to the local membership incarnations in the same
// transaction as the authoritative accounting commit.
func bindLegacyCounterDomains(tx *gorm.DB, nodeID int, domains map[string]legacyCounterDomain) (map[string]legacyCounterDomain, error) {
	if len(domains) == 0 {
		return nil, nil
	}
	var links []struct {
		Membership legacyCounterMembership `gorm:"embedded"`
		Email      string
	}
	if err := tx.Table("client_inbounds ci").
		Select("ci.inbound_id, ci.client_id, ci.incarnation, c.email").
		Joins("JOIN inbounds i ON i.id = ci.inbound_id").
		Joins("JOIN clients c ON c.id = ci.client_id").
		Where("i.node_id = ?", nodeID).Scan(&links).Error; err != nil {
		return nil, err
	}
	bound := maps.Clone(domains)
	counts := make(map[string]int, len(bound))
	for _, link := range links {
		if domain, ok := bound[link.Email]; ok {
			domain.membership ^= link.Membership.fingerprint()
			bound[link.Email] = domain
			counts[link.Email]++
		}
	}
	for email, domain := range bound {
		if counts[email] != domain.copies {
			delete(bound, email)
		}
	}
	return bound, nil
}

// Both accessors run under nodeSnapshotMergeMu. The next observation replaces
// the previous one, so an incomplete sample invalidates evidence for its email.
func (a *NodeSnapshotAuthority) previousLegacyCounters(node model.Node) map[string]legacyCounterDomain {
	prior := a.fence.legacy
	if prior == nil || prior.resetEpoch != a.resetEpoch ||
		prior.move.generation != a.move.generation || !slices.Equal(prior.move.jobs, a.move.jobs) ||
		!runtime.SameNodeEnrollment(&prior.node, &node) || prior.node.Guid != node.Guid ||
		prior.node.InboundsAdoptedAt != node.InboundsAdoptedAt ||
		prior.node.InboundSyncMode != node.InboundSyncMode || !slices.Equal(prior.node.InboundTags, node.InboundTags) {
		return nil
	}
	return prior.domains
}

func (a *NodeSnapshotAuthority) rememberLegacyCounters(node model.Node, domains map[string]legacyCounterDomain) {
	a.fence.legacy = nil
	if len(domains) != 0 {
		a.fence.legacy = &legacyCounterObservation{node: node, move: a.move, resetEpoch: a.resetEpoch, domains: domains}
	}
}

func sameLegacyCounterDomain(prior, current legacyCounterDomain, baseline model.NodeClientTraffic) bool {
	return current.copies != 0 && current.copies == prior.copies && current.fingerprint == prior.fingerprint &&
		current.membership == prior.membership &&
		prior.counter.Up == baseline.Up && prior.counter.Down == baseline.Down
}
