package service

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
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

// holder is the oldest entry but nodeID that heard from this very process lately, or 0.
func (r *nodeInstanceRegistry) holder(nodeID int, instance string, now time.Time) (other int) {
	if instance == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, seen := range r.seen {
		if id != nodeID && seen.id == instance && now.Sub(seen.at) < nodeInstanceTTL && (other == 0 || id < other) {
			other = id
		}
	}
	return other
}

func nodeHasServer(other int) error {
	return &NodeConflictError{fmt.Sprintf("this server is already connected as node %d; two entries for one server would count its clients twice", other)}
}

// admitServer rejects a server that is this panel, or one that another entry has and n was not on before. Two
// entries saved for one server before that was refused both go on. apart is what claimServer returns.
func (s *NodeService) admitServer(ctx context.Context, n *model.Node, server model.ServerRef, proxyURL string) (apart []int, err error) {
	if server.Instance == global.PanelInstance {
		return nil, ErrNodeIsThisPanel
	}
	if !keepsItsServer(n.Id, model.ServerRef{Guid: server.Guid}) {
		return s.claimServer(ctx, n, server, nil, proxyURL)
	}
	if other := nodeInstances.holder(n.Id, server.Instance, time.Now()); other != 0 && other < n.Id {
		warnNodeOnce(&warnedDuplicateNodes, n, nodeHasServer(other))
	}
	return nil, nil
}

// claimServer refuses n a server that another enabled entry has. After a restart of either panel its process is
// not known by that entry yet, which is asked then. apart are the entries that are known to have a clone of it.
func (s *NodeService) claimServer(ctx context.Context, n *model.Node, server model.ServerRef, apart []int, proxyURL string) ([]int, error) {
	if other := nodeInstances.holder(n.Id, server.Instance, time.Now()); other != 0 {
		return nil, nodeHasServer(other)
	}
	holders, err := otherEntriesOf(database.GetDB().WithContext(ctx), n.Id, server, apart)
	if err != nil || len(holders) == 0 {
		return apart, err
	}
	for i := range holders {
		holder := &holders[i]
		there, err := s.serverAt(ctx, holder)
		if err != nil {
			return nil, mayBeTheServerOf(holder)
		}
		if there == server {
			return nil, nodeHasServer(holder.Id)
		}
		apart = append(apart, holder.Id)
	}
	// The other entries were asked later: only if n's server is still the same process are theirs others.
	again, err := s.askNode(ctx, n, proxyURL, false)
	if err != nil {
		return nil, err
	}
	if again.instance != server.Instance {
		return nil, &NodeConflictError{"this server restarted while it was checked whether another entry has it; try again"}
	}
	return apart, nil
}

// otherEntriesOf lists the enabled entries but nodeID, and those in apart, that have a server with this GUID. A
// server too old to name its process cannot be told from its clone, and is taken for one.
func otherEntriesOf(db *gorm.DB, nodeID int, server model.ServerRef, apart []int) ([]model.Node, error) {
	if server.Guid == "" || server.Instance == "" {
		return nil, nil
	}
	return enabledEntriesOf(db, nodeID, server.Guid, apart)
}

func enabledEntriesOf(db *gorm.DB, nodeID int, guid string, apart []int) ([]model.Node, error) {
	var holders []model.Node
	err := db.Where("enable = ? AND guid = ? AND id NOT IN ?", true, guid, append([]int{nodeID}, apart...)).Order("id").Find(&holders).Error
	return holders, err
}

func mayBeTheServerOf(holder *model.Node) error {
	return &NodeConflictError{fmt.Sprintf("node %d (%s) has a server with the same panel ID, and as there is no answer this may be that server, whose clients would be counted twice; switch that entry off or delete it first", holder.Id, holder.Name)}
}

// serverAt asks which server answers for a saved entry now.
func (s *NodeService) serverAt(ctx context.Context, n *model.Node) (model.ServerRef, error) {
	proxyURL, err := nodeEgressProxy(n)
	if err != nil {
		return model.ServerRef{}, err
	}
	answer, err := s.askNode(ctx, n, proxyURL, false)
	return model.ServerRef{Guid: answer.Guid, Instance: answer.instance}, err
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
	server := model.ServerRef{Guid: patch.Guid, Instance: patch.instance}
	if _, err := s.claimServer(ctx, n, server, patch.apart, proxyURL); err != nil {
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
	conflict, err := nodeLinkConflict(n, server, below)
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
