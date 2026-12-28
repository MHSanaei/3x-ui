package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// NodeConflictError refuses a server that answered but may not be used through this entry: clients
// synced over it would be counted more than once.
type NodeConflictError struct{ reason string }

func (e *NodeConflictError) Error() string { return e.reason }

var (
	ErrNodeIsThisPanel      error = &NodeConflictError{"this address is this panel itself; a panel cannot be its own node"}
	ErrNodeManagesThisPanel error = &NodeConflictError{"that panel already has this panel as a node, directly or through its own nodes; panels that are each other's node would count the same usage again and again"}
)

// nodeInstanceTTL outlives several missed heartbeats, so a disabled or removed node stops counting.
const nodeInstanceTTL = time.Minute

type nodeInstance struct {
	id string
	at time.Time
}

// nodeInstanceRegistry holds which panel process last answered for each node.
type nodeInstanceRegistry struct {
	mu   sync.Mutex
	seen map[int]nodeInstance
}

var nodeInstances = &nodeInstanceRegistry{seen: make(map[int]nodeInstance)}

func (r *nodeInstanceRegistry) record(nodeID int, instance string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if instance == "" {
		delete(r.seen, nodeID)
		return
	}
	r.seen[nodeID] = nodeInstance{id: instance, at: now}
}

// current is the process that answers for the node, or empty when it has not lately.
func (r *nodeInstanceRegistry) current(nodeID int, now time.Time) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if seen := r.seen[nodeID]; now.Sub(seen.at) < nodeInstanceTTL {
		return seen.id
	}
	return ""
}

func (r *nodeInstanceRegistry) forget(nodeID int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.seen, nodeID)
}

var warnedDuplicateNodes sync.Map

// admitHeartbeat rejects a server that is this panel, or one an older entry holds and n has not used before:
// its address leads elsewhere now. Two entries saved for one server before that was refused both go on.
func (r *nodeInstanceRegistry) admitHeartbeat(n *model.Node, instance, guid string, now time.Time) error {
	conflict := r.refuse(instance, now, func(other int) bool { return n.Id <= 0 || other < n.Id })
	if conflict == nil || errors.Is(conflict, ErrNodeIsThisPanel) || !keepsItsServer(n.Id, model.ServerRef{Guid: guid}) {
		return conflict
	}
	warnNodeOnce(&warnedDuplicateNodes, n, conflict)
	return nil
}

// refuseAnyEntry rejects a server that is this panel or that any other entry holds: a save or a switch
// must not take it away from an entry that is running.
func (r *nodeInstanceRegistry) refuseAnyEntry(nodeID int, instance string, now time.Time) error {
	return r.refuse(instance, now, func(other int) bool { return other != nodeID })
}

func (r *nodeInstanceRegistry) refuse(instance string, now time.Time, wins func(other int) bool) error {
	if instance == "" {
		return nil
	}
	if instance == global.PanelInstance {
		return ErrNodeIsThisPanel
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for other, seen := range r.seen {
		if wins(other) && seen.id == instance && now.Sub(seen.at) < nodeInstanceTTL {
			return &NodeConflictError{fmt.Sprintf("this server is already connected as node %d; two entries for one server would count its clients twice", other)}
		}
	}
	return nil
}

// warnNodeOnce logs a conflict of a running node when it is new to seen, so a standing one is logged once.
func warnNodeOnce(seen *sync.Map, n *model.Node, conflict error) {
	if last, _ := seen.Swap(n.Id, conflict.Error()); last != conflict.Error() {
		logger.Warningf("node %d (%s): %v; remove one of the entries", n.Id, n.Name, conflict)
	}
}

// nodeConflict says why the server that answered patch may not be used through n. A node too old to
// list its own nodes, or to name its process, is taken at its word.
func (s *NodeService) nodeConflict(ctx context.Context, n *model.Node, patch HeartbeatPatch, proxyURL string) error {
	if err := nodeInstances.refuseAnyEntry(n.Id, patch.instance, time.Now()); err != nil {
		return err
	}
	var egress runtime.NodeEgressResolver
	if proxyURL != "" {
		egress = staticEgressResolver(proxyURL)
	} else if mgr := runtime.GetManager(); mgr != nil {
		egress = mgr
	}
	below, err := runtime.NewRemote(n, egress).GetDescendants(ctx)
	if runtime.NodeEndpointUnsupported(err) {
		return nil
	}
	if err != nil {
		return &NodeConflictError{fmt.Sprintf("could not read which nodes that panel has, so whether its clients would be counted twice is not known; try again: %v", err)}
	}
	conflict, err := nodeLinkConflict(n, model.ServerRef{Guid: patch.Guid, Instance: patch.instance}, below)
	if err != nil {
		return err
	}
	return conflict
}

// keepsItsServer reports that the entry is running on server already. A conflict it has there is logged and does
// not stop it, so it must not keep the operator from changing its token or address either.
func keepsItsServer(nodeID int, server model.ServerRef) bool {
	var stored model.Node
	if err := database.GetDB().Select("guid", "enable").Where("id = ?", nodeID).Take(&stored).Error; err != nil || !stored.Enable || stored.Guid == "" {
		return false
	}
	return server.Same(model.ServerRef{Guid: stored.Guid, Instance: nodeInstances.current(nodeID, time.Now())})
}

// nodeLinkConflict says why the server panel, with the servers below it, may not be n next to this panel's
// other nodes: a server reached over two ways has its clients counted twice, and in a ring without end.
func nodeLinkConflict(n *model.Node, panel model.ServerRef, below []model.NodeSummary) (conflict, err error) {
	own, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		return nil, err
	}
	brought := serversBelow(below, panel)
	// A clone that is n itself shares this GUID with what may be this panel below it.
	if match := matchThisPanel(brought, own); match == isThisPanel || match == mayBeThisPanel && panel.Guid != own {
		return ErrNodeManagesThisPanel, nil
	}
	var others []model.Node
	if err := database.GetDB().Select("id", "name", "guid").Where("enable = ? AND id <> ?", true, n.Id).Order("id").Find(&others).Error; err != nil {
		return nil, err
	}
	twice := func(format string, args ...any) error {
		return &NodeConflictError{fmt.Sprintf(format, args...) + "; a client there would be counted twice"}
	}
	nodeDescendantsMu.RLock()
	defer nodeDescendantsMu.RUnlock()
	for _, other := range others {
		server := model.ServerRef{Guid: other.Guid, Instance: nodeInstances.current(other.Id, time.Now())}
		if other.Guid != "" && slices.ContainsFunc(brought, server.Same) {
			return twice("that panel already has node %d (%s) below it", other.Id, other.Name), nil
		}
		held := serversBelow(nodeDescendantsCache[other.Id], server)
		if panel.Guid != "" && slices.ContainsFunc(held, panel.Same) {
			return twice("node %d (%s) already has that server below it", other.Id, other.Name), nil
		}
		if slices.ContainsFunc(brought, func(server model.ServerRef) bool { return slices.ContainsFunc(held, server.Same) }) {
			return twice("that panel and node %d (%s) have a server in common below them", other.Id, other.Name), nil
		}
	}
	return nil, nil
}

// serversBelow lists the enabled servers in below and under them. What is reported under the panel at itself
// is left out: in a ring it would come around for as long as the ring stands.
func serversBelow(below []model.NodeSummary, itself model.ServerRef) []model.ServerRef {
	var servers []model.ServerRef
	add := func(server model.ServerRef) {
		if server.Guid == "" || itself.Same(server) {
			return
		}
		if at := slices.IndexFunc(servers, server.Same); at < 0 {
			servers = append(servers, server)
		} else if servers[at].Instance == "" {
			servers[at] = server
		}
	}
	reached := make([]model.NodeSummary, 0, len(below))
	for _, node := range below {
		server := model.ServerRef{Guid: node.Guid, Instance: node.Instance}
		if !itself.Same(server) && (node.Enabled == nil || *node.Enabled) {
			add(server)
			reached = append(reached, node)
		}
	}
	for _, node := range reached {
		for _, server := range node.Below {
			add(server)
		}
	}
	return servers
}

// panelMatch says whether servers with this panel's GUID are listed, and are all clones of it or it is among them.
type panelMatch int

const (
	thisPanelNotListed panelMatch = iota
	clonesOfThisPanel
	mayBeThisPanel
	isThisPanel
)

// ownInstanceSettled is how long after a start other panels can still name this panel's process before it.
const ownInstanceSettled = 2 * nodeInstanceTTL

func matchThisPanel(servers []model.ServerRef, own string) panelMatch {
	match := thisPanelNotListed
	for _, server := range servers {
		switch {
		case own == "" || server.Guid != own:
		case server.Instance == global.PanelInstance:
			return isThisPanel
		case server.Instance == "" || time.Since(global.PanelStarted) < ownInstanceSettled:
			match = mayBeThisPanel
		default:
			match = max(match, clonesOfThisPanel)
		}
	}
	return match
}

// holdBackOwnInbounds takes out this panel's own inbounds, which a node with this panel below it reports: their
// usage would come back as new. If they may be those of a clone, only what is here too is taken out.
func holdBackOwnInbounds(n *model.Node, snap *runtime.TrafficSnapshot) error {
	own, err := (&SettingService{}).GetPanelGuid()
	// A cloned node carries this panel's GUID on inbounds of its own.
	if err != nil || own == "" || n.Guid == "" || n.Guid == own ||
		!slices.ContainsFunc(snap.Inbounds, func(ib *model.Inbound) bool { return ib != nil && ib.OriginNodeGuid == own }) {
		return err
	}
	nodeDescendantsMu.RLock()
	match := matchThisPanel(serversBelow(nodeDescendantsCache[n.Id], model.ServerRef{Guid: n.Guid}), own)
	nodeDescendantsMu.RUnlock()
	if match == clonesOfThisPanel {
		return nil
	}
	var local []model.Inbound
	if match != isThisPanel {
		if err := database.GetDB().Where("node_id IS NULL").Find(&local).Error; err != nil {
			return err
		}
	}
	snap.Inbounds = slices.DeleteFunc(slices.Clone(snap.Inbounds), func(ib *model.Inbound) bool {
		if ib == nil || ib.OriginNodeGuid != own {
			return false
		}
		if match == isThisPanel {
			return true
		}
		here := slices.ContainsFunc(local, func(mine model.Inbound) bool { return sharesInboundIdentity(&mine, ib) })
		if here {
			snap.HeldBackOrigin = own
		}
		return here
	})
	return nil
}
