package job

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	// The heartbeat's bound: at 8, 300 nodes 80ms away took 25-30s per 5s tick on SQLite
	// and 6-9s at 32; neither SQLite nor Postgres raised lock or pool errors.
	nodeTrafficSyncConcurrency    = 32
	nodeConfigSyncConcurrency     = 4
	nodeTrafficSyncRequestTimeout = 4 * time.Second
	nodeReconcileTimeout          = 30 * time.Second
	nodeClientIpSyncInterval      = 10 * time.Second
	nodeClientIpSyncTimeout       = 6 * time.Second
	nodeGlobalPushInterval        = 30 * time.Second
	// Match the UI speed expiry: two normal five-second polling windows.
	nodeClientSampleTTL = 10 * time.Second
	// nodeInboundSpeedWindowMs is the poll window node-inbound speed deltas are
	// normalized to; it MUST match the dashboard's TRAFFIC_POLL_INTERVAL_S (5s),
	// the fixed divisor the frontend applies to turn a delta into a rate.
	nodeInboundSpeedWindowMs int64 = 5000
)

// inboundSample is a node inbound's last-seen cumulative up/down and the time
// (unix millis) its counter last changed, used to derive a normalized speed.
type inboundSample struct {
	up, down, at int64
}

type nodePollState struct {
	busy                        bool
	cancel                      context.CancelFunc
	node                        *model.Node
	lastIP, lastGlobals         time.Time
	consecutiveSnapshotFailures int
	lastAccounting              time.Time
	snapshotSampling            snapshotdiag.Sampling
	adoptionProbeFailures       uint64
}

type nodeClientSample struct {
	at     time.Time
	emails []string
	speed  []*xray.ClientTraffic
}

type NodeTrafficSyncJob struct {
	nodeService    service.NodeService
	inboundService service.InboundService
	settingService service.SettingService
	xrayService    service.XrayService

	ctx                        context.Context
	cancel                     context.CancelFunc
	dispatch                   sync.Mutex
	closed                     bool
	workers                    sync.WaitGroup
	polls                      map[int]*nodePollState
	inFlight, nextNode         int
	configs                    map[int]*nodeConfigPollState
	configInFlight, nextConfig int
	retirements                map[int]*nodeReplicaRetireState
	retireInFlight, nextRetire int
	routing                    map[int]*nodeRoutingState
	routingInFlight            int
	nextRouting                int
	fences                     map[int]*service.NodeConfigFence
	sharedFences               bool
	maintaining, publishing    bool
	hadNodes                   bool

	structural       atomicBool
	noGuidIpEndpoint sync.Map
	// Only the publisher touches the inbound speed baseline.
	prevInboundTotals map[string]inboundSample
	clientSpeedMu     sync.Mutex
	prevClientTotals  map[int]map[string]inboundSample
	clientSamples     map[int]nodeClientSample
}

type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (a *atomicBool) set() {
	a.mu.Lock()
	a.v = true
	a.mu.Unlock()
}

func (a *atomicBool) takeAndReset() bool {
	a.mu.Lock()
	v := a.v
	a.v = false
	a.mu.Unlock()
	return v
}

func NewNodeTrafficSyncJob() *NodeTrafficSyncJob {
	ctx, cancel := context.WithCancel(context.Background())
	return &NodeTrafficSyncJob{
		ctx: ctx, cancel: cancel, polls: make(map[int]*nodePollState),
		configs: make(map[int]*nodeConfigPollState), retirements: make(map[int]*nodeReplicaRetireState),
		fences: make(map[int]*service.NodeConfigFence), routing: make(map[int]*nodeRoutingState),
	}
}

// Close drains polls and publication before the panel stops its traffic writer.
func (j *NodeTrafficSyncJob) Close() {
	j.dispatch.Lock()
	j.closed = true
	j.cancel()
	j.dispatch.Unlock()
	j.workers.Wait()
}

func (j *NodeTrafficSyncJob) Run() {
	if !j.dispatch.TryLock() {
		return
	}
	defer j.dispatch.Unlock()
	end, allowed := service.BeginDatabaseWork()
	if !allowed {
		return
	}
	defer end()
	mgr := runtime.GetManager()
	if j.closed || mgr == nil {
		return
	}
	nodes, err := j.nodeService.ListOperational()
	if err != nil {
		logger.Warning("node traffic sync: load nodes failed:", err)
		return
	}
	j.inboundService.RetainSyncedNodeOnlineClients(nodes)

	present := make(map[int]*model.Node, len(nodes))
	for _, node := range nodes {
		present[node.Id] = node
	}
	for id, poll := range j.polls {
		node := present[id]
		if poll.busy && !sameActiveNode(poll.node, node) {
			poll.cancel()
		}
		if !poll.busy && node == nil {
			delete(j.polls, id)
			j.noGuidIpEndpoint.Delete(id)
		}
	}
	for id, config := range j.configs {
		node := present[id]
		if config.busy && !sameActiveNode(config.node, node) {
			config.cancel()
		}
		if !config.busy && node == nil {
			delete(j.configs, id)
		}
	}
	for id, retire := range j.retirements {
		node := present[id]
		if retire.busy && !sameActiveNode(retire.node, node) {
			retire.cancel()
		}
		if !retire.busy && node == nil {
			delete(j.retirements, id)
		}
	}
	for id, routing := range j.routing {
		node := present[id]
		if routing.busy && !sameActiveNode(routing.node, node) {
			routing.cancel()
		}
		if !routing.busy && node == nil {
			delete(j.routing, id)
		}
	}
	if j.sharedFences {
		active := make(map[int]*model.Node, len(present))
		for id, node := range present {
			if node != nil && node.Enable {
				active[id] = node
			}
		}
		for id, poll := range j.polls {
			if _, ok := active[id]; !ok {
				active[id] = poll.node
			}
		}
		for id, config := range j.configs {
			if _, ok := active[id]; !ok {
				active[id] = config.node
			}
		}
		for id, retire := range j.retirements {
			if _, ok := active[id]; !ok {
				active[id] = retire.node
			}
		}
		service.PruneSharedNodeConfigFences(active)
	} else {
		for id := range j.fences {
			if present[id] == nil && j.polls[id] == nil && j.configs[id] == nil && j.retirements[id] == nil {
				delete(j.fences, id)
			}
		}
	}
	j.clientSpeedMu.Lock()
	j.pruneClientSpeedNodes(nodes)
	j.clientSpeedMu.Unlock()
	// Cache pruning waits on the traffic writer, so keep it off the dispatch path.
	j.startPeriodicWorker("node-traffic-maintenance", &j.maintaining, func() {
		j.maintainTraffic(nodes)
	})
	if len(nodes) == 0 {
		if j.hadNodes && !j.publishing {
			j.startPeriodicWorker("node-traffic-publish", &j.publishing, j.publishTraffic)
			j.hadNodes = false
		} else if websocket.HasClients() && !j.inboundService.HasFreshXrayOnlineSample() {
			// Standalone panels also need to refresh attribution while Xray is unpolled.
			j.startPeriodicWorker("local-online-publish", &j.publishing, func() {
				websocket.BroadcastTraffic(map[string]any{
					"nodeTraffics":   []*xray.Traffic{},
					"onlineByGuid":   j.inboundService.GetOnlineClientsByGuid(),
					"activeInbounds": j.inboundService.GetActiveInboundsByGuid(),
				})
			})
		}
		return
	}
	j.hadNodes = true

	fetchTimeout, err := j.settingService.GetNodeTrafficFetchTimeout()
	if err != nil || fetchTimeout < time.Second || fetchTimeout > 30*time.Second {
		fetchTimeout = nodeTrafficSyncRequestTimeout
	}

	now := time.Now()
	j.dispatchConfig(mgr, nodes, now)
	j.dispatchReplicaRetirements(mgr, nodes, now)
	j.dispatchRouting(mgr, nodes, now)
	for remaining := len(nodes); remaining > 0 && j.inFlight < nodeTrafficSyncConcurrency; remaining-- {
		j.nextNode %= len(nodes)
		node := nodes[j.nextNode]
		j.nextNode++
		if !node.Enable || node.Status != "online" {
			continue
		}
		state := j.polls[node.Id]
		if state == nil {
			state = &nodePollState{}
			j.polls[node.Id] = state
		}
		if state.busy {
			continue
		}
		doIPSync := now.Sub(state.lastIP) >= nodeClientIpSyncInterval
		if doIPSync {
			state.lastIP = now
		}
		pushGlobals := now.Sub(state.lastGlobals) >= nodeGlobalPushInterval
		if pushGlobals {
			state.lastGlobals = now
		}
		pollCtx, cancel := context.WithCancel(j.ctx)
		state.busy = true
		state.cancel = cancel
		state.node = node
		fence, releaseFence := j.acquireConfigFence(node)
		j.inFlight++
		onlinePoll := j.inboundService.BeginNodeOnlinePoll(node.Id)
		j.startWorker("node-traffic-sync:"+node.Name, func() {
			defer func() {
				releaseFence()
				cancel()
				j.dispatch.Lock()
				state.busy = false
				state.cancel = nil
				j.inFlight--
				j.dispatch.Unlock()
			}()
			if end, allowed := service.BeginDatabaseWork(); allowed {
				defer end()
				j.syncOne(pollCtx, mgr, node, doIPSync, pushGlobals, fetchTimeout, onlinePoll, state, time.Since(now), fence)
			} else {
				j.inboundService.FailNodeOnlinePoll(onlinePoll, "skipped")
			}
		})
	}

	j.startPeriodicWorker("node-traffic-publish", &j.publishing, j.publishTraffic)
}

// Worker admission is serialized with Close. The cron wrapper only sees dispatch.
func (j *NodeTrafficSyncJob) startWorker(name string, work func()) {
	j.workers.Add(1)
	common.GoRecover(name, func() {
		defer j.workers.Done()
		work()
	})
}

func (j *NodeTrafficSyncJob) startPeriodicWorker(name string, busy *bool, work func()) {
	if *busy {
		return
	}
	*busy = true
	j.startWorker(name, func() {
		defer func() {
			j.dispatch.Lock()
			*busy = false
			j.dispatch.Unlock()
		}()
		if end, allowed := service.BeginDatabaseWork(); allowed {
			defer end()
			work()
		}
	})
}

func (j *NodeTrafficSyncJob) maintainTraffic(nodes []*model.Node) {
	if err := j.inboundService.RetainNodeSnapshotCaches(nodes); err != nil {
		logger.Warning("node traffic sync: prune snapshot caches failed:", err)
	}
	if len(nodes) == 0 {
		return
	}
	_, clientsDisabled, err := j.inboundService.AddTraffic(nil, nil)
	if err != nil {
		logger.Warning("node traffic sync: depletion check failed:", err)
	}
	if clientsDisabled {
		j.xrayService.ApplyPendingDepletionRestart()
		j.structural.set()
	}
}

func (j *NodeTrafficSyncJob) publishTraffic() {
	// Prune stale local-online entries (no local active emails or inbound tags
	// to add here — only the local xray poll feeds those) so a stopped local
	// xray's clients and inbounds still age out between traffic polls.
	j.inboundService.RefreshLocalOnlineClients(nil, nil)

	// Derive per-node-inbound speed every tick (keeps the baseline fresh even
	// with no dashboard open); only broadcast it when someone is watching.
	inboundSpeed := j.nodeInboundSpeed()

	if !websocket.HasClients() {
		return
	}

	activeEmails, clientSpeed := j.clientSpeedSnapshot(time.Now())

	// Same snapshot-vs-delta split as the local traffic job: above the
	// threshold a full snapshot would be dropped by the hub's payload cap, so
	// send only the rows for clients online on the synced nodes this tick.
	snapshot := true
	if total, countErr := j.inboundService.CountClientTraffics(); countErr != nil {
		logger.Warning("node traffic sync: count client traffics failed:", countErr)
	} else if total > clientStatsSnapshotMaxClients {
		snapshot = false
	}

	var stats []*xray.ClientTraffic
	var statsErr error
	if snapshot {
		stats, statsErr = j.inboundService.GetAllClientTraffics()
	} else {
		stats, statsErr = j.inboundService.GetActiveClientTraffics(activeEmails)
	}
	if statsErr != nil {
		logger.Warning("node traffic sync: get client traffics for websocket failed:", statsErr)
	}

	var lastOnline map[string]int64
	if snapshot {
		var loErr error
		if lastOnline, loErr = j.inboundService.GetClientsLastOnline(); loErr != nil {
			logger.Warning("node traffic sync: get last-online failed:", loErr)
		}
	} else {
		lastOnline = make(map[string]int64, len(stats))
		for _, ct := range stats {
			if ct != nil {
				lastOnline[ct.Email] = ct.LastOnline
			}
		}
	}
	if lastOnline == nil {
		lastOnline = map[string]int64{}
	}

	online := j.inboundService.GetOnlineClients()
	if online == nil {
		online = []string{}
	}
	trafficPayload := map[string]any{
		"onlineClients":  online,
		"onlineByGuid":   j.inboundService.GetOnlineClientsByGuid(),
		"activeInbounds": j.inboundService.GetActiveInboundsByGuid(),
		"lastOnlineMap":  lastOnline,
	}
	// Always send the key so the dashboard clears node inbounds that went idle
	// this tick. A nil result (query error) marshals to null and is skipped
	// client-side, leaving the last shown value untouched; an empty (non-nil)
	// slice marshals to [] and clears stale speeds.
	trafficPayload["nodeTraffics"] = inboundSpeed
	websocket.BroadcastTraffic(trafficPayload)

	// Own source so the clients page adds it to local Xray/TUIC speed instead of
	// overwriting it; sent even when empty so idle clients clear.
	websocket.BroadcastTraffic(map[string]any{
		"clientTraffics":          clientSpeed,
		"clientTrafficSource":     "node",
		"clientTrafficIntervalMs": nodeInboundSpeedWindowMs,
	})

	clientStats := map[string]any{"snapshot": snapshot}
	if len(stats) > 0 {
		clientStats["clients"] = stats
	}
	if summary, err := j.inboundService.GetInboundsTrafficSummary(); err != nil {
		logger.Warning("node traffic sync: get inbounds summary for websocket failed:", err)
	} else if len(summary) > 0 {
		clientStats["inbounds"] = summary
	}
	if len(clientStats) > 1 {
		websocket.BroadcastClientStats(clientStats)
	}

	if j.structural.takeAndReset() {
		websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
		websocket.BroadcastInvalidate(websocket.MessageTypeClients)
	}
}

// nodeInboundSpeed derives a per-node-inbound speed delta by diffing the current
// cumulative up/down against the previous poll's, keyed by the central tag the
// dashboard matches. The node's counter keeps climbing while the master can't
// reach it, so the first delta after a gap (node outage, skipped poll, slow
// node) spans more than one poll window; it is normalized to the fixed
// nodeInboundSpeedWindowMs using the real elapsed time so the dashboard's fixed
// divisor yields the true average rate over the gap instead of an impossible
// one-tick spike. The change timestamp only advances when the value actually
// moves, so an idle stretch is averaged correctly when traffic resumes. A reset
// rebaselines to the lower value; a first-seen tag yields no delta until the
// next poll.
func (j *NodeTrafficSyncJob) nodeInboundSpeed() []*xray.Traffic {
	totals, err := j.inboundService.GetNodeInboundTrafficTotals()
	if err != nil {
		return nil
	}
	now := time.Now().UnixMilli()
	deltas := make([]*xray.Traffic, 0, len(totals))
	next := make(map[string]inboundSample, len(totals))
	for tag, cur := range totals {
		prev, ok := j.prevInboundTotals[tag]
		sample, up, down := speedStep(prev, ok, cur, now)
		next[tag] = sample
		if up > 0 || down > 0 {
			deltas = append(deltas, &xray.Traffic{Tag: tag, IsInbound: true, Up: up, Down: down})
		}
	}
	j.prevInboundTotals = next
	return deltas
}

// speedStep advances one counter's baseline and returns its delta normalized to
// nodeInboundSpeedWindowMs; see nodeInboundSpeed for the idle/gap/reset rules.
func speedStep(prev inboundSample, ok bool, cur [2]int64, now int64) (inboundSample, int64, int64) {
	if !ok {
		return inboundSample{up: cur[0], down: cur[1], at: now}, 0, 0
	}
	dUp := cur[0] - prev.up
	dDown := cur[1] - prev.down
	if dUp <= 0 && dDown <= 0 {
		if cur[0] < prev.up || cur[1] < prev.down {
			return inboundSample{up: cur[0], down: cur[1], at: now}, 0, 0
		}
		return prev, 0, 0
	}
	if dUp < 0 {
		dUp = 0
	}
	if dDown < 0 {
		dDown = 0
	}
	elapsed := max(now-prev.at, nodeInboundSpeedWindowMs)
	return inboundSample{up: cur[0], down: cur[1], at: now},
		dUp * nodeInboundSpeedWindowMs / elapsed,
		dDown * nodeInboundSpeedWindowMs / elapsed
}

// A client on several inbounds of one node shares one counter row, so copies are
// never summed; divergent copies fold to the per-field max, as the merge does (#5274).
func nodeClientTotals(snap *runtime.TrafficSnapshot) map[string][2]int64 {
	totals := make(map[string][2]int64)
	if snap == nil {
		return totals
	}
	for _, ib := range snap.Inbounds {
		if ib == nil {
			continue
		}
		for _, cs := range ib.ClientStats {
			if cs.Email == "" {
				continue
			}
			cur := totals[cs.Email]
			totals[cs.Email] = [2]int64{max(cur[0], cs.Up), max(cur[1], cs.Down)}
		}
	}
	return totals
}

func diffClientTotals(prev map[string]inboundSample, cur map[string][2]int64, now int64) (map[string]inboundSample, []*xray.ClientTraffic) {
	next := make(map[string]inboundSample, len(cur))
	var deltas []*xray.ClientTraffic
	for email, c := range cur {
		p, ok := prev[email]
		sample, up, down := speedStep(p, ok, c, now)
		next[email] = sample
		if up > 0 || down > 0 {
			deltas = append(deltas, &xray.ClientTraffic{Email: email, Up: up, Down: down})
		}
	}
	return next, deltas
}

func (j *NodeTrafficSyncJob) recordNodeClientSpeed(ctx context.Context, nodeID int, snap *runtime.TrafficSnapshot, now time.Time) {
	cur := nodeClientTotals(snap)
	j.clientSpeedMu.Lock()
	previous := j.prevClientTotals[nodeID]
	j.clientSpeedMu.Unlock()
	next, deltas := diffClientTotals(previous, cur, now.UnixMilli())
	var emails []string
	if snap != nil {
		emails = append(emails, snap.OnlineEmails...)
		for _, online := range snap.OnlineTree {
			emails = append(emails, online...)
		}
	}
	j.clientSpeedMu.Lock()
	defer j.clientSpeedMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if j.prevClientTotals == nil {
		j.prevClientTotals = make(map[int]map[string]inboundSample)
	}
	j.prevClientTotals[nodeID] = next
	if j.clientSamples == nil {
		j.clientSamples = make(map[int]nodeClientSample)
	}
	j.clientSamples[nodeID] = nodeClientSample{at: now, emails: emails, speed: deltas}
}

func (j *NodeTrafficSyncJob) clientSpeedSnapshot(now time.Time) ([]string, []*xray.ClientTraffic) {
	j.clientSpeedMu.Lock()
	for id, sample := range j.clientSamples {
		if now.Sub(sample.at) >= nodeClientSampleTTL {
			delete(j.clientSamples, id)
		}
	}
	samples := maps.Clone(j.clientSamples)
	j.clientSpeedMu.Unlock()

	var activeEmails []string
	byEmail := make(map[string]*xray.ClientTraffic)
	for _, sample := range samples {
		activeEmails = append(activeEmails, sample.emails...)
		for _, delta := range sample.speed {
			total := byEmail[delta.Email]
			if total == nil {
				total = &xray.ClientTraffic{Email: delta.Email}
				byEmail[delta.Email] = total
			}
			total.Up += delta.Up
			total.Down += delta.Down
		}
	}
	speed := make([]*xray.ClientTraffic, 0, len(byEmail))
	for _, row := range byEmail {
		speed = append(speed, row)
	}
	return activeEmails, speed
}

// Keep the accounting baseline across temporary outages and presentation expiry.
// Caller holds clientSpeedMu.
func (j *NodeTrafficSyncJob) pruneClientSpeedNodes(nodes []*model.Node) {
	alive := make(map[int]struct{}, len(nodes))
	for _, n := range nodes {
		if n != nil {
			alive[n.Id] = struct{}{}
			if !n.Enable || n.Status != "online" {
				delete(j.clientSamples, n.Id)
			}
		}
	}
	for id := range j.prevClientTotals {
		if _, ok := alive[id]; !ok {
			delete(j.prevClientTotals, id)
			delete(j.clientSamples, id)
		}
	}
}

func (j *NodeTrafficSyncJob) pushGlobals(pollCtx context.Context, node *model.Node, remote *runtime.Remote) {
	masterGuid, err := j.settingService.GetPanelGuid()
	if err != nil || masterGuid == "" {
		return
	}
	traffics, err := j.inboundService.GetNodeClientTraffics(node.Id)
	if err != nil {
		logger.Warningf("node traffic sync: load globals for %s failed: %v", node.Name, err)
		return
	}
	if len(traffics) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(pollCtx, nodeTrafficSyncRequestTimeout)
	defer cancel()
	if err := remote.PushGlobalClientTraffics(ctx, masterGuid, traffics); err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			logger.Debugf("node traffic sync: node %s has no global-traffic endpoint (old build)", node.Name)
		} else {
			logger.Warningf("node traffic sync: push globals to %s failed: %v", node.Name, err)
		}
	}
}

func (j *NodeTrafficSyncJob) syncOne(pollCtx context.Context, mgr *runtime.Manager, n *model.Node, doIpSync, pushGlobals bool, fetchTimeout time.Duration, onlinePoll xray.NodeOnlinePoll, state *nodePollState, workerWait time.Duration, fences ...*service.NodeConfigFence) {
	fail := func(reason string) {
		if pollCtx.Err() != nil {
			reason = "canceled"
		}
		j.inboundService.FailNodeOnlinePoll(onlinePoll, reason)
	}
	rt, err := service.ScheduledRemote(pollCtx, mgr, n)
	if err != nil {
		fail("lookup")
		logger.Warningf("node traffic sync: remote lookup failed for %s: %v", n.Name, err)
		return
	}

	if pushGlobals {
		defer func() {
			if current, err := service.ScheduledRemote(pollCtx, mgr, n); err == nil && current == rt {
				j.pushGlobals(pollCtx, n, rt)
			}
		}()
	}

	// Before the snapshot, so counters a reset just zeroed are what gets merged.
	resetCtx, resetCancel := context.WithTimeout(pollCtx, nodeTrafficSyncRequestTimeout)
	if resetErr := j.inboundService.DeliverNodeResets(resetCtx, n.Id, rt); resetErr != nil {
		logger.Warningf("node traffic sync: reset delivery to %s failed, retrying next tick: %v", n.Name, resetErr)
	}
	resetCancel()
	if pollCtx.Err() != nil {
		fail("canceled")
		return
	}

	pollCtx, diagnostic := snapshotdiag.New(pollCtx)
	diagnostic.Worker = snapshotdiag.Measure(workerWait)
	diagnostic.Selected = state.snapshotSampling.Select(time.Now())
	budget := rt.SnapshotFetchBudget(fetchTimeout)
	ctx, cancel := context.WithTimeout(pollCtx, budget)
	defer cancel()
	fetchStarted := time.Now()
	deadline, _ := ctx.Deadline()
	diagnostic.Budget = snapshotdiag.Measure(deadline.Sub(fetchStarted))
	outcome, sqlState := "success", "missing"
	var prepareStarted time.Time
	reported := false
	report := func() {
		if reported {
			return
		}
		reported = true
		if !prepareStarted.IsZero() && diagnostic.Prepare == 0 {
			diagnostic.Prepare = snapshotdiag.Measure(time.Since(prepareStarted))
		}
		acquired := outcome == "success" || outcome == "partial_accounting"
		actionable := !acquired && outcome != "canceled" && outcome != "ineligible" && outcome != "stale_move" && outcome != "cooldown" && outcome != "busy"
		warn := state.snapshotSampling.Finish(acquired, actionable)
		if warn || diagnostic.Selected {
			logNodeSnapshotAttempt(n.Id, outcome, sqlState, diagnostic, state.snapshotSampling.Failures(), warn)
		}
	}
	defer report()

	diagnostic.Stage = "move_stamp"
	stamp, err := service.ReadNodeMovePollStamp(ctx, n.Id)
	diagnostic.MoveStamp = snapshotdiag.Measure(time.Since(fetchStarted))
	if err != nil {
		outcome, sqlState = snapshotDatabaseOutcome(ctx, err)
		diagnostic.Fetch = diagnostic.MoveStamp
		fail("merge")
		return
	}
	fence := &service.NodeConfigFence{}
	if len(fences) > 0 {
		fence = fences[0]
	}
	diagnostic.Stage = "authority"
	authority, err := fence.Capture(ctx, n)
	if err != nil {
		outcome, sqlState = snapshotDatabaseOutcome(ctx, err)
		diagnostic.Fetch = snapshotdiag.Measure(time.Since(fetchStarted))
		fail("merge")
		return
	}
	snap, err := rt.FetchTrafficSnapshot(ctx)
	cancel()
	fetchedAt := time.Now()
	diagnostic.Fetch = snapshotdiag.Measure(fetchedAt.Sub(fetchStarted))
	if err != nil {
		outcome = runtime.SnapshotFetchFailure(err)
		if outcome != "canceled" && outcome != "cooldown" && outcome != "busy" {
			state.consecutiveSnapshotFailures++
		}
		fail("fetch")
		return
	}
	prepareStarted = fetchedAt
	diagnostic.Stage = "prepare_scope"
	snap.ManagedAliases = rt.AdoptedInboundAliases()
	// A narrower scope would read a renamed inbound as deleted, so the poll stops here instead.
	if err := service.ScopeNodeSnapshot(pollCtx, n, snap); err != nil {
		outcome, sqlState = snapshotDatabaseOutcome(pollCtx, err)
		if errors.Is(err, service.ErrAmbiguousNodeRename) {
			outcome = "ambiguous_rename"
			if state.snapshotSampling.Failures() == 0 {
				logger.Warningf("node traffic sync: %s is not synced: %v", n.Name, err)
			}
		}
		fail("merge")
		return
	}
	syncCanAdopt := syncCanAdoptInbounds(n, snap.ManagedAliases)
	if authority.MayAdopt() {
		pending, checkErr := j.inboundService.SnapshotHasUnadoptedInbounds(n.Id, snap)
		if checkErr != nil {
			probeOutcome, probeSQL := snapshotDatabaseOutcome(pollCtx, checkErr)
			if probeOutcome != "canceled" && probeOutcome != "ineligible" {
				state.adoptionProbeFailures++
				if snapshotdiag.Milestone(state.adoptionProbeFailures) {
					logger.Warningf("node snapshot preparation: node_id=%d trace=%s phase=adoption_probe result=%s sqlstate=%s", n.Id, diagnostic.ID, probeOutcome, probeSQL)
				}
			}
		} else {
			state.adoptionProbeFailures = 0
			if pending {
				hostCtx, hostCancel := context.WithTimeout(pollCtx, nodeTrafficSyncRequestTimeout)
				groups, hgErr := rt.FetchHostGroups(hostCtx)
				hostCancel()
				if hgErr != nil {
					logger.Debugf("node snapshot preparation: node_id=%d trace=%s phase=host_groups result=%s", n.Id, diagnostic.ID, runtime.SnapshotFetchFailure(hgErr))
				} else {
					snap.HostGroups = groups
				}
			}
		}
	}
	diagnostic.Prepare = snapshotdiag.Measure(time.Since(prepareStarted))
	diagnostic.Stage = "writer_wait"
	observedAt := fetchedAt
	if !snap.ObservedAt.IsZero() {
		observedAt = snap.ObservedAt
	}
	changed, err := j.inboundService.MergeScheduledNodeTraffic(pollCtx, n, snap, onlinePoll, observedAt, stamp, authority, syncCanAdopt, func(metrics *runtime.TrafficSnapshot) {
		j.recordNodeClientSpeed(pollCtx, n.Id, metrics, time.Now())
	})
	if err != nil {
		if errors.Is(err, service.ErrStaleInboundMovePoll) {
			outcome = "stale_move"
			fail("skipped")
			return
		}
		if errors.Is(err, service.ErrStaleNodeAccountingSnapshot) {
			outcome = "stale_accounting"
			fail("skipped")
			return
		}
		outcome, sqlState = snapshotDatabaseOutcome(pollCtx, err)
		fail("merge")
		return
	}
	if diagnostic.AccountingFenced && (diagnostic.AccountingVerified == 0 || diagnostic.AccountingDeferred > 0) {
		outcome = "partial_accounting"
	}
	report()
	if !diagnostic.AccountingFenced || diagnostic.AccountingVerified > 0 {
		state.lastAccounting = time.Now()
	}
	if state.consecutiveSnapshotFailures > 0 && outcome == "success" {
		logger.Infof("node traffic sync recovered: node_id=%d failed_fetches=%d accounting_at=%s",
			n.Id, state.consecutiveSnapshotFailures, state.lastAccounting.Format(time.RFC3339))
		state.consecutiveSnapshotFailures = 0
	}
	if changed {
		j.structural.set()
	}
	if !doIpSync {
		return
	}

	ipCtx, ipCancel := context.WithTimeout(pollCtx, nodeClientIpSyncTimeout)
	defer ipCancel()
	if current, err := service.ScheduledRemote(ipCtx, mgr, n); err != nil || current != rt {
		return
	}

	nodeIps, err := rt.FetchAllClientIps(ipCtx)
	if err == nil && len(nodeIps) > 0 {
		if err := j.inboundService.MergePolledNodeClientIps(ipCtx, n, nodeIps); err != nil {
			if errors.Is(err, service.ErrIneligibleNodeIPReport) {
				return
			}
			logger.Warningf("node traffic sync: merge client ips from %s failed: %v", n.Name, err)
		}
	} else if err != nil {
		logger.Warningf("node traffic sync: fetch client ips from %s failed: %v", n.Name, err)
	}

	masterIps, err := j.inboundService.GetNodeInboundClientIps(n.Id)
	if err != nil {
		logger.Warningf("node traffic sync: load client ips for push to %s failed: %v", n.Name, err)
		return
	}
	if len(masterIps) > 0 {
		if err := rt.PushAllClientIps(ipCtx, masterIps); err != nil {
			logger.Warningf("node traffic sync: push client ips to %s failed: %v", n.Name, err)
		}
	}

	// Per-node IP attribution: pull the node's guid-keyed subtree (its own
	// observations plus any descendants) so the master can tell which node each
	// IP is on. Old nodes without the endpoint return HTTP 404 every cycle — note
	// it once per node (re-armed on recovery) instead of flooding the log.
	if guidTrees, err := rt.FetchClientIpsByGuid(ipCtx); err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			if _, seen := j.noGuidIpEndpoint.LoadOrStore(n.Id, true); !seen {
				logger.Debugf("node traffic sync: node %s has no client-IP attribution endpoint (old build)", n.Name)
			}
		} else {
			logger.Debugf("node traffic sync: fetch client ip attribution from %s failed: %v", n.Name, err)
		}
	} else {
		j.noGuidIpEndpoint.Delete(n.Id)
		if len(guidTrees) > 0 {
			if err := j.inboundService.MergePolledClientIpsByGuid(ipCtx, n, guidTrees); err != nil &&
				!errors.Is(err, service.ErrIneligibleNodeIPReport) {
				logger.Warningf("node traffic sync: merge client ip attribution from %s failed: %v", n.Name, err)
			}
		}
	}
}

func snapshotDatabaseOutcome(ctx context.Context, err error) (outcome, state string) {
	state = "missing"
	switch {
	case errors.Is(err, service.ErrIneligibleNodeSnapshot):
		return "ineligible", state
	case errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled):
		return "canceled", state
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
		return "database_deadline", state
	case errors.Is(err, gorm.ErrRecordNotFound):
		return "ineligible", state
	case errors.Is(err, service.ErrDatabaseRestoring):
		return "database_restore", state
	}
	var coded interface{ SQLState() string }
	if errors.As(err, &coded) {
		code := coded.SQLState()
		if len(code) == 5 && strings.IndexFunc(code, func(r rune) bool {
			digit := r >= '0' && r <= '9'
			letter := r >= 'A' && r <= 'Z'
			return !digit && !letter
		}) == -1 {
			state = code
		}
	}
	return "database", state
}

func logNodeSnapshotAttempt(nodeID int, outcome, sqlState string, a *snapshotdiag.Attempt, failures uint64, warn bool) {
	log := logger.Debugf
	if warn {
		log = logger.Warningf
	}
	decodedLimit := "missing"
	if a.DecodedLimit > 0 {
		decodedLimit = strconv.FormatInt(a.DecodedLimit, 10)
	}
	nextRetry := "missing"
	if !a.NextRetry.IsZero() {
		nextRetry = a.NextRetry.UTC().Format(time.RFC3339)
	}
	log("node snapshot phases: node_id=%d trace=%s mode=%s response=%s phase=%s result=%s sqlstate=%s server_sample=%s failure_streak=%d budget_ms=%s worker_wait_ms=%s move_stamp_ms=%s gate_wait_ms=%s fetch_total_ms=%s prepare_ms=%s conn_acquire_ms=%s ttfb_elapsed_ms=%s headers_wait_ms=%s body_read_ms=%s body_read=%s decoded_body_bytes=%s decoded_limit_bytes=%s parts=%d part_ordinal=%d next_retry=%s envelope_ms=%s decode_ms=%s expand_ms=%s legacy_ms=%s writer_wait_ms=%s merge_ms=%s accounting_conflicts=%d accounting_retries=%d accounting_fenced=%t accounting_verified=%d accounting_deferred=%d",
		nodeID, a.ID, a.Mode, a.Response, a.Stage, outcome, sqlState, a.ServerSample(), failures, a.Budget, a.Worker, a.MoveStamp, a.Gate, a.Fetch, a.Prepare,
		snapshotdiag.Duration(a.Connection.Load()), snapshotdiag.Duration(a.FirstByte.Load()), a.Headers, a.Body,
		a.BodyRead, snapshotdiag.Count(a.Bytes, a.Body != 0), decodedLimit, a.Parts, a.PartOrdinal, nextRetry, a.Envelope, a.Decode, a.Expand, a.Legacy, a.WriterWait, a.Merge, a.AccountingConflicts, a.AccountingRetries, a.AccountingFenced, a.AccountingVerified, a.AccountingDeferred)
}

// Whether this sync can perform the "first clean adoption" that
// InboundsAdoptedAt records (#6283).
func syncCanAdoptInbounds(n *model.Node, adoptedAliases []string) bool {
	if n == nil || n.InboundSyncMode != "selected" {
		return true
	}
	return len(n.InboundTags) > 0 || len(adoptedAliases) > 0
}
