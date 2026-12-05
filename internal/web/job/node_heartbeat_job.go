package job

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
)

const (
	nodeHeartbeatConcurrency     = 32
	nodeHeartbeatRequestTimeout  = 4 * time.Second
	nodeHeartbeatPresenceTimeout = 1500 * time.Millisecond
	// Past this many same-direction transitions in one tick, one summary event goes out:
	// per-node events overflow the notifier queues and every chat's rate limit.
	nodeTransitionBurst      = 5
	nodeTransitionBurstNames = 10
)

type NodeHeartbeatJob struct {
	nodeService    service.NodeService
	inboundService service.InboundService
	settingService service.SettingService

	ctx         context.Context
	cancel      context.CancelFunc
	dispatch    sync.Mutex
	workers     sync.WaitGroup
	closed      bool
	generation  uint64
	limit       int
	nodes       map[int]*model.Node
	probes      heartbeatLane
	descendants heartbeatLane
	results     map[int]nodeProbe
	publishing  bool
	broadcast   bool
	health      map[int]nodeHealth
}

type heartbeatFlight struct {
	node   *model.Node
	cancel context.CancelFunc
}

// Each lane has a fleet-sized FIFO with at most one entry per node and a fixed
// number of workers. Only the dispatcher accesses these fields.
type heartbeatLane struct {
	queue   []int
	pending map[int]*model.Node
	active  map[int]heartbeatFlight
}

func (l *heartbeatLane) enqueue(node *model.Node) {
	if _, active := l.active[node.Id]; active {
		return
	}
	if l.pending[node.Id] == nil {
		l.queue = append(l.queue, node.Id)
	}
	l.pending[node.Id] = node
}

func (l *heartbeatLane) reconcile(nodes map[int]*model.Node, restored bool) {
	for id, flight := range l.active {
		if n := nodes[id]; restored || n == nil || !runtime.SameNodeSnapshotScope(flight.node, n) {
			flight.cancel()
		}
	}
	l.queue = slices.DeleteFunc(l.queue, func(id int) bool {
		if n := nodes[id]; !restored && n != nil && runtime.SameNodeSnapshotScope(l.pending[id], n) {
			return false
		}
		delete(l.pending, id)
		return true
	})
}

func newHeartbeatLane() heartbeatLane {
	return heartbeatLane{pending: make(map[int]*model.Node), active: make(map[int]heartbeatFlight)}
}

type nodeHealth struct {
	failStreak int
	notified   bool
}

type nodeProbe struct {
	node  *model.Node
	patch service.HeartbeatPatch
}

func NewNodeHeartbeatJob() *NodeHeartbeatJob {
	ctx, cancel := context.WithCancel(context.Background())
	return &NodeHeartbeatJob{
		ctx: ctx, cancel: cancel, limit: nodeHeartbeatConcurrency,
		probes: newHeartbeatLane(), descendants: newHeartbeatLane(),
		results: make(map[int]nodeProbe), health: make(map[int]nodeHealth),
	}
}

// Close cancels polling before the panel shuts down its database writers.
func (j *NodeHeartbeatJob) Close() {
	j.dispatch.Lock()
	j.closed = true
	j.cancel()
	j.dispatch.Unlock()
	j.workers.Wait()
}

func (j *NodeHeartbeatJob) Run() {
	j.dispatch.Lock()
	defer j.dispatch.Unlock()
	if j.closed {
		return
	}
	end, ok := service.BeginDatabaseWork()
	if !ok {
		return
	}
	defer end()

	nodes, err := j.nodeService.ListOperational()
	if err != nil {
		logger.Warning("node heartbeat: load nodes failed:", err)
		return
	}
	generation := database.ConnectionGeneration()
	restored := j.generation != generation
	j.generation = generation
	j.nodes = make(map[int]*model.Node, len(nodes))
	for _, n := range nodes {
		if n.Enable {
			j.nodes[n.Id] = n
		}
	}
	j.probes.reconcile(j.nodes, restored)
	j.descendants.reconcile(j.nodes, restored)
	j.nodeService.PruneNodeDescendants(nodes)
	if restored {
		clear(j.results)
	}
	j.broadcast = true
	j.startPublisher()
	for _, n := range nodes {
		if n.Enable {
			j.probes.enqueue(n)
		}
	}
	j.startLane(&j.probes, j.runProbe)
}

// Refill on completion so a multi-wave fleet need not wait for another tick.
func (j *NodeHeartbeatJob) startLane(lane *heartbeatLane, run func(context.Context, *model.Node, uint64)) {
	for !j.closed && j.generation == database.ConnectionGeneration() && len(lane.active) < j.limit && len(lane.queue) != 0 {
		id := lane.queue[0]
		lane.queue = lane.queue[1:]
		node := lane.pending[id]
		delete(lane.pending, id)
		ctx, cancel := context.WithCancel(j.ctx)
		lane.active[id] = heartbeatFlight{node, cancel}
		generation := j.generation
		j.workers.Add(1)
		common.GoRecover("node-heartbeat:"+node.Name, func() {
			defer j.workers.Done()
			defer func() {
				cancel()
				j.dispatch.Lock()
				defer j.dispatch.Unlock()
				delete(lane.active, id)
				j.startLane(lane, run)
				if len(j.probes.active) == 0 {
					j.startPublisher()
				}
			}()
			run(ctx, node, generation)
		})
	}
}

func (j *NodeHeartbeatJob) runProbe(ctx context.Context, node *model.Node, generation uint64) {
	j.probe(ctx, node, generation, func(patch service.HeartbeatPatch) {
		j.dispatch.Lock()
		defer j.dispatch.Unlock()
		if ctx.Err() != nil || generation != j.generation {
			return
		}
		j.results[node.Id] = nodeProbe{node, patch}
		j.broadcast = true
		if patch.Status == "online" {
			updated := *node
			if patch.Guid != "" {
				updated.Guid = patch.Guid
			}
			updated.UptimeSecs = patch.UptimeSecs
			j.descendants.enqueue(&updated)
			j.startLane(&j.descendants, j.refreshDescendants)
		} else {
			if f, exists := j.descendants.active[node.Id]; exists {
				f.cancel()
			}
			j.descendants.queue = slices.DeleteFunc(j.descendants.queue, func(id int) bool { return id == node.Id })
			delete(j.descendants.pending, node.Id)
			j.nodeService.MarkDescendantsUnreachable(node.Id)
		}
	})
}

func (j *NodeHeartbeatJob) refreshDescendants(ctx context.Context, node *model.Node, generation uint64) {
	if generation != database.ConnectionGeneration() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, nodeHeartbeatRequestTimeout)
	defer cancel()
	j.nodeService.RefreshDescendants(ctx, node)
	j.dispatch.Lock()
	j.broadcast = true
	j.dispatch.Unlock()
}

// Broadcast and fold health transitions independently from dispatch.
func (j *NodeHeartbeatJob) startPublisher() {
	if j.closed || j.publishing || (len(j.results) == 0 && (!j.broadcast || !websocket.HasClients())) {
		return
	}
	j.publishing = true
	j.broadcast = false
	results, nodes, generation := j.results, j.nodes, j.generation
	j.results = make(map[int]nodeProbe)
	j.workers.Add(1)
	common.GoRecover("node-heartbeat-publish", func() {
		defer j.workers.Done()
		defer func() {
			j.dispatch.Lock()
			defer j.dispatch.Unlock()
			j.publishing = false
			if len(j.probes.active) == 0 {
				j.startPublisher()
			}
		}()
		end, ok := service.BeginDatabaseWork()
		if !ok {
			return
		}
		defer end()
		if j.ctx.Err() != nil || generation != database.ConnectionGeneration() {
			return
		}
		publishNodeTransitions(j.healthTransitions(results, nodes))
		j.broadcastNodes()
	})
}

func (j *NodeHeartbeatJob) broadcastNodes() {
	if !websocket.HasClients() {
		return
	}
	updated, err := j.nodeService.GetNodeTreeView()
	if err != nil {
		logger.Warning("node heartbeat: load nodes for broadcast failed:", err)
		return
	}
	websocket.BroadcastNodes(updated)
}

func (j *NodeHeartbeatJob) probe(parent context.Context, n *model.Node, generation uint64, status func(service.HeartbeatPatch)) service.HeartbeatPatch {
	if parent.Err() != nil || generation != database.ConnectionGeneration() {
		return service.HeartbeatPatch{}
	}
	ctx, cancel := context.WithTimeout(parent, nodeHeartbeatPresenceTimeout)
	source, presenceErr := j.inboundService.CaptureNodePresenceSource(ctx, n.Id)
	cancel()
	if parent.Err() != nil || generation != database.ConnectionGeneration() {
		return service.HeartbeatPatch{}
	}
	ctx, cancel = context.WithTimeout(parent, nodeHeartbeatRequestTimeout)
	patch, err := j.nodeService.Probe(ctx, n)
	cancel()
	if err != nil {
		patch.Status = "offline"
	} else {
		patch.Status = "online"
	}
	end, ok := service.BeginDatabaseWork()
	if !ok {
		return patch
	}
	if parent.Err() != nil || generation != database.ConnectionGeneration() {
		end()
		return patch
	}
	updErr := j.nodeService.UpdateHeartbeat(n.Id, patch)
	end()
	if updErr != nil {
		logger.Warning("node heartbeat: update node", n.Id, "failed:", updErr)
		return patch
	}
	if status != nil {
		status(patch)
	}
	if err == nil {
		if patch.SupportsOnline {
			presenceErr = j.pollPresence(parent, n, generation)
		} else if presenceErr == nil {
			ctx, cancel = context.WithTimeout(parent, nodeHeartbeatPresenceTimeout)
			presenceErr = j.inboundService.AllowLegacyNodePresence(ctx, n, source, patch.Guid)
			cancel()
		}
		if presenceErr != nil {
			logger.Debugf("node heartbeat: online observation omitted for node %d", n.Id)
		}
	}
	return patch
}

func (j *NodeHeartbeatJob) pollPresence(parent context.Context, node *model.Node, generation uint64) error {
	ctx, cancel := context.WithTimeout(parent, nodeHeartbeatPresenceTimeout)
	defer cancel()
	poll, err := j.inboundService.BeginNodePresencePoll(ctx, node.Id)
	if err != nil {
		return err
	}
	if generation != database.ConnectionGeneration() {
		return service.ErrDatabaseRestoring
	}
	sent := time.Now()
	patch, err := j.nodeService.ProbePresence(ctx, node)
	if err != nil {
		return err
	}
	return j.inboundService.PublishNodePresence(ctx, node, poll, patch.Guid, patch.Online, sent)
}

func (j *NodeHeartbeatJob) healthTransitions(probes map[int]nodeProbe, nodes map[int]*model.Node) []eventbus.Event {
	threshold := 1
	if v, err := j.settingService.GetNodeDownThreshold(); err == nil && v > 0 {
		threshold = v
	}
	for id := range j.health {
		if nodes[id] == nil {
			delete(j.health, id)
		}
	}
	var events []eventbus.Event
	for _, p := range probes {
		if nodes[p.node.Id] == nil {
			continue
		}
		h, seen := j.health[p.node.Id]
		if !seen {
			h.notified = p.node.DownNotified
		}
		if p.patch.Status == "online" {
			if h.notified {
				events = append(events, nodeHealthEvent(eventbus.EventNodeUp, p.node, p.patch))
				j.saveDownNotified(p.node.Id, false)
			}
			h = nodeHealth{}
		} else {
			h.failStreak++
			if h.failStreak >= threshold && !h.notified {
				events = append(events, nodeHealthEvent(eventbus.EventNodeDown, p.node, p.patch))
				h.notified = true
				j.saveDownNotified(p.node.Id, true)
			}
		}
		j.health[p.node.Id] = h
	}
	return events
}

func (j *NodeHeartbeatJob) saveDownNotified(id int, notified bool) {
	if err := j.nodeService.SetDownNotified(id, notified); err != nil {
		logger.Warning("node heartbeat: save down-notified flag for node", id, "failed:", err)
	}
}

func nodeHealthEvent(eventType eventbus.EventType, n *model.Node, patch service.HeartbeatPatch) eventbus.Event {
	source := n.Name
	if source == "" {
		source = "node-" + strconv.Itoa(n.Id)
	}
	return eventbus.Event{
		Type:   eventType,
		Source: source,
		Data: &eventbus.NodeHealthData{
			NodeId:    n.Id,
			LatencyMs: patch.LatencyMs,
			CpuPct:    patch.CpuPct,
			MemPct:    patch.MemPct,
			XrayState: patch.XrayState,
			XrayError: patch.XrayError,
		},
	}
}

// publishNodeTransitions sends one tick's transitions, folding a same-direction burst
// (a master-side blip flips every node at once) into one event naming the nodes.
func publishNodeTransitions(events []eventbus.Event) {
	if EventBus == nil {
		return
	}
	namesByType := make(map[eventbus.EventType][]string)
	for _, e := range events {
		namesByType[e.Type] = append(namesByType[e.Type], e.Source)
	}
	for _, e := range events {
		if len(namesByType[e.Type]) <= nodeTransitionBurst {
			EventBus.Publish(e)
		}
	}
	for _, eventType := range []eventbus.EventType{eventbus.EventNodeDown, eventbus.EventNodeUp} {
		names := namesByType[eventType]
		if len(names) <= nodeTransitionBurst {
			continue
		}
		sort.Strings(names)
		source := strings.Join(names[:min(len(names), nodeTransitionBurstNames)], ", ")
		if extra := len(names) - nodeTransitionBurstNames; extra > 0 {
			source += fmt.Sprintf(" (+%d)", extra)
		}
		EventBus.Publish(eventbus.Event{Type: eventType, Source: source})
	}
}
