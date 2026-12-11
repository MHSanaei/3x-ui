package job

import (
	"context"
	"errors"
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
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	nodeHeartbeatConcurrency            = 32
	nodeHeartbeatRequestTimeout         = 4 * time.Second
	nodeHeartbeatPresenceTimeout        = 1500 * time.Millisecond
	nodeHeartbeatPresencePublishTimeout = 4 * time.Second
	// Past this many same-direction transitions in one tick, one summary event goes out:
	// per-node events overflow the notifier queues and every chat's rate limit.
	nodeTransitionBurst      = 5
	nodeTransitionBurstNames = 10
	// Defer new probes for a saturated node until its pending transitions can drain.
	nodeHealthPendingLimit = 8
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
	transitions []nodeHealthTransition
	tick        uint64
	threshold   int
	publishing  bool
	broadcast   bool
	health      map[int]*nodeHealth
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
	enrollment *model.Node
	ctx        context.Context
	cancel     context.CancelFunc
	failStreak int
	notified   bool
	pending    int
	presence   presenceLogState
}

type nodeHealthTransition struct {
	health *nodeHealth
	event  eventbus.Event
	tick   uint64
}

func (j *NodeHeartbeatJob) reconcileHealth(restored bool) {
	for id, h := range j.health {
		if restored || h.ctx.Err() != nil || !runtime.SameNodeEnrollment(h.enrollment, j.nodes[id]) {
			h.cancel()
			delete(j.health, id)
		}
	}
	j.transitions = slices.DeleteFunc(j.transitions, func(t nodeHealthTransition) bool {
		return j.health[t.health.enrollment.Id] != t.health
	})
	for id, n := range j.nodes {
		if j.health[id] == nil {
			ctx, cancel := service.WatchNodeHealthEnrollment(j.ctx, id)
			j.health[id] = &nodeHealth{enrollment: n, ctx: ctx, cancel: cancel, notified: n.DownNotified}
		}
	}
}

func NewNodeHeartbeatJob() *NodeHeartbeatJob {
	ctx, cancel := context.WithCancel(context.Background())
	return &NodeHeartbeatJob{
		ctx: ctx, cancel: cancel, limit: nodeHeartbeatConcurrency,
		probes: newHeartbeatLane(), descendants: newHeartbeatLane(),
		health: make(map[int]*nodeHealth),
	}
}

// Close cancels polling before the panel shuts down its database writers.
func (j *NodeHeartbeatJob) Close() {
	j.dispatch.Lock()
	j.closed = true
	j.cancel()
	for _, h := range j.health {
		h.cancel()
	}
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
	j.reconcileHealth(restored)
	j.tick++
	j.threshold = 1
	if v, err := j.settingService.GetNodeDownThreshold(); err == nil && v > 0 {
		j.threshold = v
	}
	j.broadcast = true
	j.startPublisher()
	for _, n := range nodes {
		if h := j.health[n.Id]; h != nil && h.pending < nodeHealthPendingLimit {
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
		parent := j.ctx
		if lane == &j.probes {
			parent = j.health[id].ctx
		}
		ctx, cancel := context.WithCancel(parent)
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
		if ctx.Err() != nil || generation != j.generation || generation != database.ConnectionGeneration() || !runtime.SameNodeEnrollment(node, j.nodes[node.Id]) {
			return
		}
		j.recordHealth(node, patch)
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
	if j.closed || j.publishing || (len(j.transitions) == 0 && (!j.broadcast || !websocket.HasClients())) {
		return
	}
	end, ok := service.BeginDatabaseWork()
	if !ok {
		return
	}
	j.publishing = true
	j.broadcast = false
	transitions, generation := j.transitions, j.generation
	j.transitions = nil
	for _, t := range transitions {
		t.health.pending--
	}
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
		defer end()
		if j.ctx.Err() != nil || generation != database.ConnectionGeneration() {
			return
		}
		j.publishHealth(transitions, generation)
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
	sourceStarted := time.Now()
	source, presenceErr := j.inboundService.CaptureNodePresenceSource(ctx, n.Id)
	sourceTime := time.Since(sourceStarted)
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
	writeCtx, cancelWrite := context.WithTimeout(parent, nodeHeartbeatRequestTimeout)
	updated, updErr := j.nodeService.UpdateHeartbeatForEnrollment(writeCtx, n, patch)
	cancelWrite()
	end()
	if updErr != nil {
		if parent.Err() == nil {
			logger.Warning("node heartbeat: update node", n.Id, "failed:", updErr)
		}
		return patch
	}
	if !updated {
		return patch
	}
	if status != nil {
		status(patch)
	}
	if err == nil {
		if patch.SupportsOnline {
			j.recordPresenceAttempt(n, generation, j.pollPresence(parent, n, generation))
		} else {
			attempt := service.NodePresenceAttempt{Phase: "legacy_scope", Outcome: "db_read"}
			if presenceErr != nil {
				attempt.ClassifyContextError(presenceErr)
			} else {
				ctx, cancel = context.WithTimeout(parent, nodeHeartbeatPresencePublishTimeout)
				attempt = j.inboundService.AllowLegacyNodePresence(ctx, n, source, patch.Guid)
				cancel()
			}
			attempt.Scope = sourceTime
			j.recordPresenceAttempt(n, generation, attempt)
		}
	}
	return patch
}

func (j *NodeHeartbeatJob) pollPresence(parent context.Context, node *model.Node, generation uint64) service.NodePresenceAttempt {
	scopeCtx, cancelScope := context.WithTimeout(parent, nodeHeartbeatPresenceTimeout)
	start := time.Now()
	poll, err := j.inboundService.BeginNodePresencePoll(scopeCtx, node.Id)
	cancelScope()
	attempt := service.NodePresenceAttempt{Phase: "scope", Outcome: "db_read", Scope: time.Since(start)}
	if err != nil {
		attempt.ClassifyContextError(err)
		return attempt
	}
	if generation != database.ConnectionGeneration() {
		attempt.Outcome = "restoring"
		return attempt
	}
	httpCtx, cancelHTTP := context.WithTimeout(parent, nodeHeartbeatPresenceTimeout)
	sent := time.Now()
	patch, err := j.nodeService.ProbePresence(httpCtx, node)
	cancelHTTP()
	httpTime := time.Since(sent)
	if err != nil {
		attempt.Phase, attempt.Outcome = "http", "request_failed"
		attempt.HTTP, attempt.ReportBytes = httpTime, patch.OnlineReportBytes
		switch {
		case errors.Is(err, service.ErrNodePresenceReportTooLarge):
			attempt.Outcome = "report_too_large"
		case errors.Is(err, service.ErrNodePresenceReportMalformed):
			attempt.Outcome = "report_malformed"
		case errors.Is(err, service.ErrNodePresenceReportUnavailable):
			attempt.Outcome = xray.PresenceUnavailable
		}
		attempt.ClassifyContextError(err)
		return attempt
	}
	if generation != database.ConnectionGeneration() {
		attempt.Phase, attempt.Outcome = "prepare", "restoring"
		attempt.HTTP, attempt.ReportBytes = httpTime, patch.OnlineReportBytes
		return attempt
	}
	publishCtx, cancelPublish := presencePublishContext(parent, sent, patch.Online, nodeHeartbeatPresencePublishTimeout)
	defer cancelPublish()
	scopeTime := attempt.Scope
	attempt, _ = j.inboundService.PublishNodePresence(publishCtx, node, poll, patch.Guid, patch.Online, sent)
	attempt.Scope, attempt.HTTP, attempt.ReportBytes = scopeTime, httpTime, patch.OnlineReportBytes
	return attempt
}

// presencePublishContext gives validation and publication its own budget while
// capped by reported ages; validated hosts still expire independently at publication.
func presencePublishContext(parent context.Context, sent time.Time, report *xray.NodeOnlineReport, maxBudget time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(maxBudget)
	if report != nil {
		sourceCeiling := sent.Add(xray.NodeOnlineMaxAge)
		if sourceCeiling.Before(deadline) {
			deadline = sourceCeiling
		}
		var freshestExpiry time.Time
		for _, host := range report.Hosts {
			if host.AgeMs < 0 || host.AgeMs >= xray.NodeOnlineMaxAge.Milliseconds() {
				continue
			}
			expiry := sent.Add(xray.NodeOnlineMaxAge - time.Duration(host.AgeMs)*time.Millisecond)
			if expiry.After(freshestExpiry) {
				freshestExpiry = expiry
			}
		}
		if !freshestExpiry.IsZero() && freshestExpiry.Before(deadline) {
			deadline = freshestExpiry
		}
	}
	return context.WithDeadline(parent, deadline)
}

// recordHealth runs at probe completion under dispatch, even if delivery is blocked.
func (j *NodeHeartbeatJob) recordHealth(node *model.Node, patch service.HeartbeatPatch) {
	h := j.health[node.Id]
	var eventType eventbus.EventType
	if patch.Status == "online" {
		h.failStreak = 0
		if h.notified {
			eventType = eventbus.EventNodeUp
			h.notified = false
		}
	} else if !h.notified {
		h.failStreak++
		if h.failStreak >= j.threshold {
			eventType = eventbus.EventNodeDown
			h.notified = true
		}
	}
	if eventType != "" {
		h.pending++
		j.transitions = append(j.transitions, nodeHealthTransition{h, nodeHealthEvent(eventType, node, patch), j.tick})
	}
}

func (j *NodeHeartbeatJob) publishHealth(transitions []nodeHealthTransition, generation uint64) {
	var events []eventbus.Event
	var tick uint64
	for _, t := range transitions {
		if t.tick != tick {
			publishNodeTransitions(events)
			events, tick = events[:0], t.tick
		}
		n := t.health.enrollment
		j.dispatch.Lock()
		current := j.health[n.Id] == t.health && j.generation == generation
		j.dispatch.Unlock()
		if !current || j.ctx.Err() != nil || generation != database.ConnectionGeneration() {
			continue
		}
		saved, err := j.nodeService.SetDownNotified(t.health.ctx, n, t.event.Type == eventbus.EventNodeDown)
		if t.health.ctx.Err() != nil {
			continue
		}
		if err != nil {
			logger.Warning("node heartbeat: save down-notified flag for node", n.Id, "failed:", err)
		}
		if saved || err != nil {
			events = append(events, t.event)
		}
	}
	publishNodeTransitions(events)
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
