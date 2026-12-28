package service

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// NodeConflictError refuses a server that answered but may not be used through this entry: clients
// synced over it would be counted more than once.
type NodeConflictError struct{ reason string }

func (e *NodeConflictError) Error() string { return e.reason }

var (
	ErrNodeIsThisPanel      error = &NodeConflictError{"this address is this panel itself; a panel cannot be its own node"}
	ErrNodeManagesThisPanel error = &NodeConflictError{"that panel already has this panel as a node; two panels that are each other's node would count the same usage again and again"}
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

// refuseOlderEntry rejects a server that is this panel, or that an older entry already holds. Of two
// saved entries for one server the older keeps it: they would import each other's inbounds and usage.
func (r *nodeInstanceRegistry) refuseOlderEntry(nodeID int, instance string, now time.Time) error {
	return r.refuse(instance, now, func(other int) bool { return nodeID <= 0 || other < nodeID })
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
	if managesThisPanel(patch.Guid, below) {
		return ErrNodeManagesThisPanel
	}
	return nil
}

// managesThisPanel reports that the panel guid has this one among its enabled nodes.
func managesThisPanel(guid string, below []model.NodeSummary) bool {
	own, err := (&SettingService{}).GetPanelGuid()
	if err != nil || own == "" || guid == own {
		return false
	}
	return slices.ContainsFunc(below, func(node model.NodeSummary) bool {
		return node.Guid == own && (node.Enabled == nil || *node.Enabled)
	})
}
