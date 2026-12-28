package service

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// LocalDescendants returns this panel's read-only summaries of the nodes it
// directly manages, so a parent panel can surface them as transitive sub-nodes
// (#4983). Only nodes with a known GUID are included — a stable identity is
// required to attribute them one hop up. Not recursive: each panel reports its
// own direct nodes, and a master walks one level via each direct node's
// endpoint, which covers the Node1 -> Node2 -> Node3 case.
func (s *NodeService) LocalDescendants() ([]model.NodeSummary, error) {
	selfGuid, _ := (&SettingService{}).GetPanelGuid()
	self := model.ServerRef{Guid: selfGuid, Instance: global.PanelInstance}
	db := database.GetDB()
	var nodes []*model.Node
	if err := db.Model(model.Node{}).Order("id asc").Find(&nodes).Error; err != nil {
		return nil, err
	}
	nodeDescendantsMu.RLock()
	defer nodeDescendantsMu.RUnlock()
	out := make([]model.NodeSummary, 0, len(nodes))
	for _, n := range nodes {
		if n.Guid == "" {
			continue
		}
		var below []model.ServerRef
		if n.Enable {
			below = serversBelow(nodeDescendantsCache[n.Id], self)
		}
		out = append(out, model.NodeSummary{
			Guid:          n.Guid,
			ParentGuid:    selfGuid,
			Name:          n.Name,
			Address:       n.Address,
			Scheme:        n.Scheme,
			Port:          n.Port,
			Status:        n.Status,
			LastHeartbeat: n.LastHeartbeat,
			LatencyMs:     n.LatencyMs,
			PanelVersion:  n.PanelVersion,
			XrayVersion:   n.XrayVersion,
			XrayState:     n.XrayState,
			XrayError:     n.XrayError,
			BasePath:      n.BasePath,
			Enabled:       &n.Enable,
			Telemetry:     liveNodeTelemetry(n, time.Now()),
			Instance:      nodeInstances.current(n.Id, time.Now()),
			Below:         below,
		})
	}
	return out, nil
}

var (
	nodeDescendantsMu    sync.RWMutex
	nodeDescendantsCache = map[int][]model.NodeSummary{}
)

// warnedNodeLinks holds what was last logged about each node, so a standing conflict is logged once.
var warnedNodeLinks sync.Map

// warnOnLinkConflict logs what a save would refuse now: such nodes were saved before, or the node was given
// the server afterwards. They keep running, as only the operator knows which entry to remove.
func warnOnLinkConflict(n *model.Node, below []model.NodeSummary) {
	if len(below) == 0 {
		warnedNodeLinks.Delete(n.Id)
		return
	}
	conflict, err := nodeLinkConflict(n, model.ServerRef{Guid: n.Guid, Instance: nodeInstances.current(n.Id, time.Now())}, below)
	if err != nil {
		return
	}
	if conflict == nil {
		warnedNodeLinks.Delete(n.Id)
		return
	}
	warnNodeOnce(&warnedNodeLinks, n, conflict)
}

// RefreshDescendants pulls a direct node's published sub-node summaries and
// caches them keyed by node id. Best-effort: a fetch error keeps the last good
// set (the node may be briefly unreachable). Called from the heartbeat job.
func (s *NodeService) RefreshDescendants(ctx context.Context, n *model.Node) {
	if n == nil {
		return
	}
	generation := database.ConnectionGeneration()
	mgr := runtime.GetManager()
	if mgr == nil {
		return
	}
	rt, err := mgr.RemoteFor(n)
	if err != nil {
		return
	}
	summaries, err := rt.GetDescendants(ctx)
	if err != nil {
		return
	}
	now := time.Now().UnixMilli()
	for i := range summaries {
		if sample := summaries[i].Telemetry; sample != nil && sample.SampleAgeMillis != nil {
			sample.SampledAt = now - min(max(0, *sample.SampleAgeMillis), nodeTelemetryFreshness.Milliseconds())
		}
	}
	warnOnLinkConflict(n, summaries)
	nodeDescendantsMu.Lock()
	defer nodeDescendantsMu.Unlock()
	if ctx.Err() != nil || generation != database.ConnectionGeneration() {
		return
	}
	if len(summaries) == 0 {
		delete(nodeDescendantsCache, n.Id)
	} else {
		nodeDescendantsCache[n.Id] = summaries
	}
}

// MarkDescendantsUnreachable keeps host identities while invalidating the last observations.
func (s *NodeService) MarkDescendantsUnreachable(nodeID int) {
	nodeDescendantsMu.Lock()
	for i := range nodeDescendantsCache[nodeID] {
		nodeDescendantsCache[nodeID][i] = unavailableDescendant(nodeDescendantsCache[nodeID][i])
	}
	nodeDescendantsMu.Unlock()
}

func unavailableDescendant(summary model.NodeSummary) model.NodeSummary {
	summary.Status = "unknown"
	summary.Telemetry = nil
	summary.XrayState = ""
	summary.XrayError = ""
	summary.Instance = ""
	summary.Below = slices.Clone(summary.Below)
	for i := range summary.Below {
		summary.Below[i].Instance = ""
	}
	return summary
}

// PruneNodeDescendants removes deleted branches and invalidates disabled branches' samples.
func (s *NodeService) PruneNodeDescendants(nodes []*model.Node) {
	enabled := make(map[int]bool, len(nodes))
	for _, n := range nodes {
		enabled[n.Id] = n.Enable
	}
	nodeDescendantsMu.Lock()
	for nodeID := range nodeDescendantsCache {
		if active, registered := enabled[nodeID]; !registered {
			delete(nodeDescendantsCache, nodeID)
		} else if !active {
			for i, summary := range nodeDescendantsCache[nodeID] {
				nodeDescendantsCache[nodeID][i] = unavailableDescendant(summary)
			}
		}
	}
	nodeDescendantsMu.Unlock()
}

func cachedDescendants(nodes []*model.Node) []model.NodeSummary {
	nodeDescendantsMu.RLock()
	defer nodeDescendantsMu.RUnlock()
	out := make([]model.NodeSummary, 0)
	for _, parent := range nodes {
		for _, summary := range nodeDescendantsCache[parent.Id] {
			if !parent.Enable || parent.Status == "offline" {
				summary = unavailableDescendant(summary)
			}
			out = append(out, summary)
		}
	}
	return out
}

func preferDescendantObservation(candidate, current *model.Node, now time.Time) bool {
	next, previous := liveNodeTelemetry(candidate, now), liveNodeTelemetry(current, now)
	if next != nil {
		return previous == nil || next.SampledAt > previous.SampledAt
	}
	if previous != nil {
		return false
	}
	candidateOnline := candidate.Enable && candidate.Status == "online"
	currentOnline := current.Enable && current.Status == "online"
	if candidateOnline != currentOnline {
		return candidateOnline
	}
	// A known state is more informative than the placeholder from a lost branch.
	return current.Status == "unknown" && candidate.Status != "unknown"
}

// GetNodeTree returns the direct nodes plus any transitive sub-nodes learned
// from them, with per-GUID counts so each node shows only the inbounds/online
// it physically hosts (#4983). Direct nodes carry the master's own GUID as
// ParentGuid; a transitive node carries its parent node's GUID. Transitive
// nodes are read-only projections (Id == 0). Used by the Nodes page and the
// heartbeat broadcast — never for probing/syncing, which stay on ListOperational.
func (s *NodeService) GetNodeTree() ([]*model.Node, error) {
	nodes, _, _, err := s.getNodeTreeWithCounts(false)
	return nodes, err
}

func (s *NodeService) getNodeTreeWithCounts(overview bool) ([]*model.Node, NodeFleetCounts, NodeFleetCounts, error) {
	nodes, err := s.ListOperational()
	if err != nil || len(nodes) == 0 {
		return nodes, NodeFleetCounts{}, NodeFleetCounts{}, err
	}
	selfGuid, _ := (&SettingService{}).GetPanelGuid()
	directGuids := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		n.ParentGuid = selfGuid
		if n.Guid != "" {
			directGuids[n.Guid] = struct{}{}
		}
	}

	now := time.Now()
	indexByGUID := make(map[string]int)
	var transitive []*model.Node
	for _, sum := range cachedDescendants(nodes) {
		if sum.Guid == "" || sum.Guid == selfGuid {
			continue
		}
		if _, ok := directGuids[sum.Guid]; ok {
			continue // already shown as a direct node
		}
		descendant := &model.Node{
			Guid:          sum.Guid,
			ParentGuid:    sum.ParentGuid,
			Name:          sum.Name,
			Address:       sum.Address,
			Scheme:        sum.Scheme,
			Port:          sum.Port,
			Status:        sum.Status,
			LastHeartbeat: sum.LastHeartbeat,
			LatencyMs:     sum.LatencyMs,
			PanelVersion:  sum.PanelVersion,
			XrayVersion:   sum.XrayVersion,
			XrayState:     sum.XrayState,
			XrayError:     sum.XrayError,
			Transitive:    true,
			Enable:        sum.Enabled == nil || *sum.Enabled,
			BasePath:      sum.BasePath,
			Telemetry:     sum.Telemetry,
		}
		if index, ok := indexByGUID[sum.Guid]; ok {
			// Replace in place to preserve row order. Equal observations keep
			// the first parent (ListOperational orders parents by ascending ID).
			if preferDescendantObservation(descendant, transitive[index], now) {
				transitive[index] = descendant
			}
			continue
		}
		indexByGUID[sum.Guid] = len(transitive)
		transitive = append(transitive, descendant)
	}
	all := append(nodes, transitive...)
	master, fleet, err := s.countNodeFleet(all, selfGuid, overview)
	return all, master, fleet, err
}

func (s *NodeService) GetNodeTreeView() ([]*NodeView, error) {
	nodes, err := s.GetNodeTree()
	if err != nil {
		return nil, err
	}
	return nodeTreeViews(nodes), nil
}

func nodeTreeViews(nodes []*model.Node) []*NodeView {
	views := toNodeViews(nodes)
	now := time.Now()
	for _, view := range views {
		if view.LastHeartbeat > 0 && !view.Transitive {
			view.HeartbeatAgeMillis = new(max(0, now.Sub(time.Unix(view.LastHeartbeat, 0)).Milliseconds()))
		}
	}
	return views
}
