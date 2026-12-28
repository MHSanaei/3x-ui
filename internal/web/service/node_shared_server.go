package service

import (
	"slices"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// serverPair is a server with one GUID that two entries of this panel report.
type serverPair struct {
	node, other int
	guid        string
}

// apartServers holds since when two entries name different processes for a server: at once after a restart of
// it, as one of them has not heard yet, and for good when one is a clone.
type apartServers struct {
	mu    sync.Mutex
	since map[serverPair]time.Time
}

var serversApart = &apartServers{since: make(map[serverPair]time.Time)}

// areClones takes what the two entries say now, and reports whether it has shown long enough that they differ.
func (a *apartServers) areClones(pair serverPair, one, two model.ServerRef, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if one.Same(two) {
		if one.Instance != "" && two.Instance != "" {
			delete(a.since, pair)
		}
		return false
	}
	first, known := a.since[pair]
	if !known {
		a.since[pair] = now
	}
	return known && now.Sub(first) >= ownInstanceSettled
}

func (a *apartServers) forget(nodeID int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for pair := range a.since {
		if pair.node == nodeID || pair.other == nodeID {
			delete(a.since, pair)
		}
	}
}

// sharedServer is a server below a node that this panel has through another entry too.
type sharedServer struct {
	other int
	guid  string
	// direct is that the other entry is this server, not a node above it.
	direct bool
	// certain is that both entries name the same process.
	certain bool
}

// holdBackSharedInbounds takes out what n reports of a server that another enabled entry already brings: its
// clients would be counted twice. What was taken over from n before stays, as the operator has to say which entry goes.
func holdBackSharedInbounds(db *gorm.DB, n *model.Node, snap *runtime.TrafficSnapshot) error {
	below := make(map[string]struct{})
	for _, ib := range snap.Inbounds {
		if ib != nil && n.ServerBelow(ib.OriginNodeGuid) != "" {
			below[ib.OriginNodeGuid] = struct{}{}
		}
	}
	if len(below) == 0 {
		return nil
	}
	shared, err := serversSharedWithOthers(db, n, below)
	if err != nil || len(shared) == 0 {
		return err
	}
	links, err := loadNodeInboundLinks(db, n.Id)
	if err != nil {
		return err
	}
	var rows []model.Inbound
	if err := db.Select("id", "tag", "port", "protocol", "listen", "origin_node_guid").Where("node_id = ?", n.Id).Find(&rows).Error; err != nil {
		return err
	}
	taken := links.pair(rows, snap.Inbounds)
	for _, server := range shared {
		var there []model.Inbound
		if !server.direct || !server.certain {
			if err := db.Where("node_id = ?", server.other).Find(&there).Error; err != nil {
				return err
			}
			there = slices.DeleteFunc(there, func(ib model.Inbound) bool { return !server.direct && ib.OriginNodeGuid != server.guid })
			if len(there) == 0 {
				continue
			}
		}
		snap.Inbounds = slices.DeleteFunc(slices.Clone(snap.Inbounds), func(ib *model.Inbound) bool {
			if ib == nil || ib.OriginNodeGuid != server.guid || taken[ib.Tag] != nil {
				return false
			}
			return server.certain || slices.ContainsFunc(there, func(known model.Inbound) bool { return sharesInboundIdentity(&known, ib) })
		})
	}
	return nil
}

// serversSharedWithOthers picks from the servers below n those that another enabled entry is or has below it,
// clones left out.
func serversSharedWithOthers(db *gorm.DB, n *model.Node, below map[string]struct{}) ([]sharedServer, error) {
	var others []model.Node
	if err := db.Select("id", "guid").Where("enable = ? AND id <> ? AND guid <> ''", true, n.Id).Order("id").Find(&others).Error; err != nil {
		return nil, err
	}
	now := time.Now()
	nodeDescendantsMu.RLock()
	defer nodeDescendantsMu.RUnlock()
	reported := make(map[string]model.ServerRef, len(below))
	for guid := range below {
		reported[guid] = model.ServerRef{Guid: guid}
	}
	for _, server := range serversBelow(nodeDescendantsCache[n.Id], model.ServerRef{Guid: n.Guid}) {
		if _, listed := reported[server.Guid]; listed {
			reported[server.Guid] = server
		}
	}
	var shared []sharedServer
	for _, other := range others {
		itself := model.ServerRef{Guid: other.Guid, Instance: nodeInstances.current(other.Id, now)}
		for _, server := range append([]model.ServerRef{itself}, serversBelow(nodeDescendantsCache[other.Id], itself)...) {
			seen, listed := reported[server.Guid]
			if !listed || serversApart.areClones(serverPair{n.Id, other.Id, server.Guid}, seen, server, now) {
				continue
			}
			shared = append(shared, sharedServer{
				other: other.Id, guid: server.Guid, direct: server == itself,
				certain: seen.Instance != "" && seen.Instance == server.Instance,
			})
		}
	}
	return shared, nil
}
