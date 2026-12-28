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
	if conflict == nil || errors.Is(conflict, ErrNodeIsThisPanel) || guid == "" || guid != n.Guid {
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
	if err != nil {
		return nil
	}
	conflict, err := nodeLinkConflict(n, patch.Guid, below)
	if err != nil {
		return err
	}
	return conflict
}

// nodeLinkConflict says why the panel guid, with the servers below it, may not be n next to this panel's
// other nodes: a server reached over two ways has its clients counted twice, and in a ring without end.
func nodeLinkConflict(n *model.Node, guid string, below []model.NodeSummary) (conflict, err error) {
	if managesThisPanel(guid, below) {
		return ErrNodeManagesThisPanel, nil
	}
	var others []model.Node
	if err := database.GetDB().Select("id", "name", "guid").Where("enable = ? AND id <> ?", true, n.Id).Order("id").Find(&others).Error; err != nil {
		return nil, err
	}
	brought := serversBelow(below, guid)
	twice := func(format string, args ...any) error {
		return &NodeConflictError{fmt.Sprintf(format, args...) + "; a client there would be counted twice"}
	}
	nodeDescendantsMu.RLock()
	defer nodeDescendantsMu.RUnlock()
	for _, other := range others {
		if other.Guid != "" && slices.Contains(brought, other.Guid) {
			return twice("that panel already has node %d (%s) below it", other.Id, other.Name), nil
		}
		held := serversBelow(nodeDescendantsCache[other.Id], other.Guid)
		if guid != "" && slices.Contains(held, guid) {
			return twice("node %d (%s) already has that server below it", other.Id, other.Name), nil
		}
		if slices.ContainsFunc(brought, func(server string) bool { return slices.Contains(held, server) }) {
			return twice("that panel and node %d (%s) have a server in common below them", other.Id, other.Name), nil
		}
	}
	return nil, nil
}

// serversBelow lists the GUIDs of the enabled servers in below and under them. What is reported under the
// panel at itself is left out: in a ring it would come around for as long as the ring stands.
func serversBelow(below []model.NodeSummary, itself string) []string {
	var guids []string
	seen := map[string]bool{"": true, itself: true}
	for _, node := range below {
		if node.Guid == itself || node.Enabled != nil && !*node.Enabled {
			continue
		}
		for _, guid := range append([]string{node.Guid}, node.Below...) {
			if !seen[guid] {
				seen[guid] = true
				guids = append(guids, guid)
			}
		}
	}
	return guids
}

// managesThisPanel reports that the panel guid has this one below it, at any depth.
func managesThisPanel(guid string, below []model.NodeSummary) bool {
	own, err := (&SettingService{}).GetPanelGuid()
	if err != nil || own == "" || guid == own {
		return false
	}
	return slices.Contains(serversBelow(below, guid), own)
}
