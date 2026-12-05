package job

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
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
	running        sync.Mutex
	health         map[int]nodeHealth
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
	return &NodeHeartbeatJob{}
}

func (j *NodeHeartbeatJob) Run() {
	if !j.running.TryLock() {
		return
	}
	defer j.running.Unlock()

	nodes, err := j.nodeService.ListOperational()
	if err != nil {
		logger.Warning("node heartbeat: load nodes failed:", err)
		return
	}
	j.nodeService.PruneNodeDescendants(nodes)

	sem := make(chan struct{}, nodeHeartbeatConcurrency)
	var wg sync.WaitGroup
	var probesMu sync.Mutex
	var probes []nodeProbe
	for _, n := range nodes {
		if !n.Enable {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		n := n
		common.GoRecover("node-heartbeat:"+n.Name, func() {
			defer wg.Done()
			defer func() { <-sem }()
			patch := j.probeOne(n)
			probesMu.Lock()
			probes = append(probes, nodeProbe{node: n, patch: patch})
			probesMu.Unlock()
		})
	}
	wg.Wait()
	publishNodeTransitions(j.healthTransitions(probes))

	if !websocket.HasClients() {
		return
	}
	if len(nodes) == 0 {
		websocket.BroadcastNodes([]*service.NodeView{})
		return
	}
	updated, err := j.nodeService.GetNodeTreeView()
	if err != nil {
		logger.Warning("node heartbeat: load nodes for broadcast failed:", err)
		return
	}
	websocket.BroadcastNodes(updated)
}

func (j *NodeHeartbeatJob) probeOne(n *model.Node) service.HeartbeatPatch {
	ctx, cancel := context.WithTimeout(context.Background(), nodeHeartbeatPresenceTimeout)
	source, presenceErr := j.inboundService.CaptureNodePresenceSource(ctx, n.Id)
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), nodeHeartbeatRequestTimeout)
	patch, err := j.nodeService.Probe(ctx, n)
	cancel()
	if err != nil {
		patch.Status = "offline"
	} else {
		patch.Status = "online"
	}
	if updErr := j.nodeService.UpdateHeartbeat(n.Id, patch); updErr != nil {
		logger.Warning("node heartbeat: update node", n.Id, "failed:", updErr)
	} else if err == nil {
		if patch.SupportsOnline {
			presenceErr = j.pollPresence(n)
		} else if presenceErr == nil {
			ctx, cancel = context.WithTimeout(context.Background(), nodeHeartbeatPresenceTimeout)
			presenceErr = j.inboundService.AllowLegacyNodePresence(ctx, n, source, patch.Guid)
			cancel()
		}
		if presenceErr != nil {
			logger.Debugf("node heartbeat: online observation omitted for node %d", n.Id)
		}
	}
	// Learn the nodes this node manages so the panel can surface them as
	// transitive sub-nodes (#4983). Use a fresh context after the status probe.
	if patch.Status == "online" {
		dctx, dcancel := context.WithTimeout(context.Background(), nodeHeartbeatRequestTimeout)
		j.nodeService.RefreshDescendants(dctx, n)
		dcancel()
	} else {
		j.nodeService.MarkDescendantsUnreachable(n.Id)
	}
	return patch
}

func (j *NodeHeartbeatJob) pollPresence(node *model.Node) error {
	ctx, cancel := context.WithTimeout(context.Background(), nodeHeartbeatPresenceTimeout)
	defer cancel()
	poll, err := j.inboundService.BeginNodePresencePoll(ctx, node.Id)
	if err != nil {
		return err
	}
	sent := time.Now()
	patch, err := j.nodeService.ProbePresence(ctx, node)
	if err != nil {
		return err
	}
	return j.inboundService.PublishNodePresence(ctx, node, poll, patch.Guid, patch.Online, sent)
}

func (j *NodeHeartbeatJob) healthTransitions(probes []nodeProbe) []eventbus.Event {
	threshold := 1
	if v, err := j.settingService.GetNodeDownThreshold(); err == nil && v > 0 {
		threshold = v
	}
	prev := j.health
	j.health = make(map[int]nodeHealth, len(probes))
	var events []eventbus.Event
	for _, p := range probes {
		h, seen := prev[p.node.Id]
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
