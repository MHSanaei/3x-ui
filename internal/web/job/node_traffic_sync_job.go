package job

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	// The heartbeat's bound: at 8, 300 nodes 80ms away took 25-30s per 5s tick on SQLite
	// and 6-9s at 32; neither SQLite nor Postgres raised lock or pool errors.
	nodeTrafficSyncConcurrency    = 32
	nodeTrafficSyncRequestTimeout = 4 * time.Second
	nodeReconcileTimeout          = 30 * time.Second
	nodeClientIpSyncInterval      = 10 * time.Second
	nodeClientIpSyncTimeout       = 6 * time.Second
	nodeGlobalPushInterval        = 30 * time.Second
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

type NodeTrafficSyncJob struct {
	nodeService    service.NodeService
	inboundService service.InboundService
	settingService service.SettingService
	xrayService    service.XrayService
	running        sync.Mutex
	structural     atomicBool
	ipSyncMu       sync.Mutex
	lastIpSync     int64
	globalPushMu   sync.Mutex
	lastGlobalPush int64
	// noGuidIpEndpoint tracks nodes (by id) whose client-IP attribution endpoint
	// returned 404, so an old-build node is noted once instead of every cycle.
	noGuidIpEndpoint sync.Map
	// prevInboundTotals holds the previous poll's cumulative up/down (and the time
	// the counter last changed) per node inbound tag, so the next poll can derive
	// a per-inbound speed delta — node inbounds have no local Xray poll. Touched
	// only from Run (serialized).
	prevInboundTotals map[string]inboundSample
	// Per-client counterpart keyed node id -> email, so a client on several nodes
	// gets a baseline per node; guarded by clientSpeedMu as syncOne runs in parallel.
	clientSpeedMu    sync.Mutex
	prevClientTotals map[int]map[string]inboundSample
	// This tick's normalized per-client deltas from every synced node.
	tickClientSpeed []*xray.ClientTraffic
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
	return &NodeTrafficSyncJob{}
}

func (j *NodeTrafficSyncJob) Run() {
	if !j.running.TryLock() {
		return
	}
	defer j.running.Unlock()

	mgr := runtime.GetManager()
	if mgr == nil {
		return
	}

	nodes, err := j.nodeService.ListOperational()
	if err != nil {
		logger.Warning("node traffic sync: load nodes failed:", err)
		return
	}
	j.inboundService.RetainSyncedNodeOnlineClients(nodes)
	if err := j.inboundService.RetainNodeSnapshotCaches(nodes); err != nil {
		logger.Warning("node traffic sync: prune snapshot caches failed:", err)
	}
	if len(nodes) == 0 {
		return
	}

	// Decide once per tick whether this run also syncs client IPs, and stamp the
	// clock before the loop so two back-to-back 5s ticks can't both qualify.
	doIpSync := false
	j.ipSyncMu.Lock()
	if now := time.Now().Unix(); now-j.lastIpSync >= int64(nodeClientIpSyncInterval/time.Second) {
		doIpSync = true
		j.lastIpSync = now
	}
	j.ipSyncMu.Unlock()

	j.clientSpeedMu.Lock()
	j.tickClientSpeed = make([]*xray.ClientTraffic, 0)
	j.pruneClientSpeedNodes(nodes)
	j.clientSpeedMu.Unlock()

	sem := make(chan struct{}, nodeTrafficSyncConcurrency)
	var wg sync.WaitGroup
	var activeMu sync.Mutex
	var activeEmails []string
	for _, n := range nodes {
		if !n.Enable || n.Status != "online" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		n := n
		common.GoRecover("node-traffic-sync:"+n.Name, func() {
			defer wg.Done()
			defer func() { <-sem }()
			if emails := j.syncOne(mgr, n, doIpSync); len(emails) > 0 {
				activeMu.Lock()
				activeEmails = append(activeEmails, emails...)
				activeMu.Unlock()
			}
		})
	}
	wg.Wait()

	_, clientsDisabled, err := j.inboundService.AddTraffic(nil, nil)
	if err != nil {
		logger.Warning("node traffic sync: depletion check failed:", err)
	}
	if clientsDisabled {
		if restartOnDisable, settingErr := j.settingService.GetRestartXrayOnClientDisable(); settingErr == nil && restartOnDisable {
			// Not forced: a client only nodes serve leaves the local config unchanged, and a node
			// deciding when this tick disables clients must not decide when local users drop.
			if err := j.xrayService.RestartXrayFrom(false, service.XrayOriginClientDepletion); err != nil {
				logger.Warning("node traffic sync: restart xray after disabling clients failed:", err)
				j.xrayService.SetToNeedRestartFrom(service.XrayOriginNodeTrafficSync)
			}
		} else if settingErr != nil {
			logger.Warning("node traffic sync: get RestartXrayOnClientDisable failed:", settingErr)
		}
		j.structural.set()
	}

	j.maybePushGlobals(mgr, nodes)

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
	j.clientSpeedMu.Lock()
	clientSpeed := j.tickClientSpeed
	j.clientSpeedMu.Unlock()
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

func (j *NodeTrafficSyncJob) recordNodeClientSpeed(nodeID int, snap *runtime.TrafficSnapshot) {
	cur := nodeClientTotals(snap)
	now := time.Now().UnixMilli()
	j.clientSpeedMu.Lock()
	defer j.clientSpeedMu.Unlock()
	if j.prevClientTotals == nil {
		j.prevClientTotals = make(map[int]map[string]inboundSample)
	}
	next, deltas := diffClientTotals(j.prevClientTotals[nodeID], cur, now)
	j.prevClientTotals[nodeID] = next
	j.tickClientSpeed = append(j.tickClientSpeed, deltas...)
}

// Offline nodes keep their baselines so the first poll after recovery averages
// over the gap. Caller holds clientSpeedMu.
func (j *NodeTrafficSyncJob) pruneClientSpeedNodes(nodes []*model.Node) {
	if len(j.prevClientTotals) == 0 {
		return
	}
	alive := make(map[int]struct{}, len(nodes))
	for _, n := range nodes {
		if n != nil {
			alive[n.Id] = struct{}{}
		}
	}
	for id := range j.prevClientTotals {
		if _, ok := alive[id]; !ok {
			delete(j.prevClientTotals, id)
		}
	}
}

// maybePushGlobals broadcasts this panel's aggregated per-client usage to its
// online nodes so each node can display the client's cross-panel total and
// enforce its quota locally (see InboundService.AcceptGlobalTraffic). Scoped
// per node to the clients that node actually hosts, and throttled — the
// aggregates only need to reach nodes on a human timescale, not every poll.
func (j *NodeTrafficSyncJob) maybePushGlobals(mgr *runtime.Manager, nodes []*model.Node) {
	j.globalPushMu.Lock()
	now := time.Now().Unix()
	if now-j.lastGlobalPush < int64(nodeGlobalPushInterval/time.Second) {
		j.globalPushMu.Unlock()
		return
	}
	j.lastGlobalPush = now
	j.globalPushMu.Unlock()

	masterGuid, err := j.settingService.GetPanelGuid()
	if err != nil || masterGuid == "" {
		return
	}

	sem := make(chan struct{}, nodeTrafficSyncConcurrency)
	var wg sync.WaitGroup
	for _, n := range nodes {
		if !n.Enable || n.Status != "online" {
			continue
		}
		remote, err := mgr.RemoteFor(n)
		if err != nil {
			continue
		}
		traffics, err := j.inboundService.GetNodeClientTraffics(n.Id)
		if err != nil {
			logger.Warningf("node traffic sync: load globals for %s failed: %v", n.Name, err)
			continue
		}
		if len(traffics) == 0 {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		n, remote, traffics := n, remote, traffics
		common.GoRecover("node-global-push:"+n.Name, func() {
			defer wg.Done()
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), nodeTrafficSyncRequestTimeout)
			defer cancel()
			if err := remote.PushGlobalClientTraffics(ctx, masterGuid, traffics); err != nil {
				// An old-build node without the endpoint answers 404 — not worth a
				// warning every cycle.
				if strings.Contains(err.Error(), "HTTP 404") {
					logger.Debugf("node traffic sync: node %s has no global-traffic endpoint (old build)", n.Name)
				} else {
					logger.Warningf("node traffic sync: push globals to %s failed: %v", n.Name, err)
				}
			}
		})
	}
	wg.Wait()
}

// syncOne pulls one node's traffic snapshot and merges it. It returns the
// emails online on that node this tick, feeding the delta broadcast above the
// snapshot threshold; nil on any failure path.
func (j *NodeTrafficSyncJob) syncOne(mgr *runtime.Manager, n *model.Node, doIpSync bool) []string {
	rt, err := mgr.RemoteFor(n)
	if err != nil {
		logger.Warningf("node traffic sync: remote lookup failed for %s: %v", n.Name, err)
		return nil
	}

	justPushed := false
	if n.ConfigDirty {
		reconcileCtx, reconcileCancel := context.WithTimeout(context.Background(), nodeReconcileTimeout)
		reconcileErr := j.inboundService.ReconcileNode(reconcileCtx, rt, n)
		reconcileCancel()
		if reconcileErr != nil {
			// The dirty flag stays set so reconcile retries next tick, but traffic
			// accounting must keep flowing: one rejected inbound used to starve the
			// whole node's traffic/online sync forever (#5685).
			logger.Warningf("node traffic sync: reconcile for %s failed, continuing with traffic pull: %v", n.Name, reconcileErr)
		} else {
			if clearErr := j.nodeService.ClearNodeDirty(n.Id, n.ConfigDirtyAt); clearErr != nil {
				logger.Warningf("node traffic sync: clear dirty for %s failed: %v", n.Name, clearErr)
			}
			j.structural.set()
			// The snapshot below may still predate the push we just made, so its
			// lagging lifecycle values must not merge back this tick (#6228).
			justPushed = true
		}
	}

	// Before the snapshot, so counters a reset just zeroed are what gets merged.
	resetCtx, resetCancel := context.WithTimeout(context.Background(), nodeTrafficSyncRequestTimeout)
	if resetErr := j.inboundService.DeliverNodeResets(resetCtx, n.Id, rt); resetErr != nil {
		logger.Warningf("node traffic sync: reset delivery to %s failed, retrying next tick: %v", n.Name, resetErr)
	}
	resetCancel()

	ctx, cancel := context.WithTimeout(context.Background(), nodeTrafficSyncRequestTimeout)
	defer cancel()

	fetchStarted := time.Now()
	snap, err := rt.FetchTrafficSnapshot(ctx)
	prepareStarted := time.Now()
	if err != nil {
		logger.Warningf("node traffic sync: fetch from %s failed after %dms: %v", n.Name, prepareStarted.Sub(fetchStarted).Milliseconds(), err)
		j.inboundService.ClearNodeOnlineClients(n.Id)
		return nil
	}
	snap.ManagedAliases = rt.AdoptedInboundAliases()
	syncCanAdopt := syncCanAdoptInbounds(n, snap.ManagedAliases)
	service.FilterNodeSnapshot(n, snap)
	_, _, dirty, _, _ := j.nodeService.NodeSyncState(n.Id)
	if !dirty {
		if pending, checkErr := j.inboundService.SnapshotHasUnadoptedInbounds(n.Id, snap); checkErr != nil {
			logger.Warningf("node traffic sync: unadopted-inbound check for %s failed: %v", n.Name, checkErr)
		} else if pending {
			hostCtx, hostCancel := context.WithTimeout(context.Background(), nodeTrafficSyncRequestTimeout)
			groups, hgErr := rt.FetchHostGroups(hostCtx)
			hostCancel()
			if hgErr != nil {
				logger.Debugf("node traffic sync: fetch host groups from %s failed: %v", n.Name, hgErr)
			} else {
				snap.HostGroups = groups
			}
		}
	}
	mergeStarted := time.Now()
	changed, err := j.inboundService.SetRemoteTraffic(n.Id, snap, dirty, justPushed)
	logger.Debugf("node traffic sync timing: node_id=%d compact=%t fetch_ms=%d prepare_ms=%d merge_ms=%d",
		n.Id, snap.StructuralRevision != "", prepareStarted.Sub(fetchStarted).Milliseconds(),
		mergeStarted.Sub(prepareStarted).Milliseconds(), time.Since(mergeStarted).Milliseconds())
	if err != nil {
		logger.Warningf("node traffic sync: merge for %s failed: %v", n.Name, err)
		return nil
	}
	if changed {
		j.structural.set()
	}
	j.recordNodeClientSpeed(n.Id, snap)
	if !dirty && n.InboundsAdoptedAt == 0 && syncCanAdopt {
		if markErr := j.nodeService.MarkNodeInboundsAdopted(n.Id); markErr != nil {
			logger.Warningf("node traffic sync: mark inbounds adopted for %s failed: %v", n.Name, markErr)
		}
	}

	active := make([]string, 0, len(snap.OnlineEmails))
	active = append(active, snap.OnlineEmails...)
	for _, emails := range snap.OnlineTree {
		active = append(active, emails...)
	}

	if !doIpSync {
		return active
	}

	ipCtx, ipCancel := context.WithTimeout(context.Background(), nodeClientIpSyncTimeout)
	defer ipCancel()

	nodeIps, err := rt.FetchAllClientIps(ipCtx)
	if err == nil && len(nodeIps) > 0 {
		if err := j.inboundService.MergeNodeClientIps(n.Id, nodeIps); err != nil {
			logger.Warningf("node traffic sync: merge client ips from %s failed: %v", n.Name, err)
		}
	} else if err != nil {
		logger.Warningf("node traffic sync: fetch client ips from %s failed: %v", n.Name, err)
	}

	masterIps, err := j.inboundService.GetNodeInboundClientIps(n.Id)
	if err != nil {
		logger.Warningf("node traffic sync: load client ips for push to %s failed: %v", n.Name, err)
		return active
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
			if err := j.inboundService.MergeClientIpsByGuid(n, guidTrees); err != nil {
				logger.Warningf("node traffic sync: merge client ip attribution from %s failed: %v", n.Name, err)
			}
		}
	}
	return active
}

// Whether this sync can perform the "first clean adoption" that
// InboundsAdoptedAt records (#6283).
func syncCanAdoptInbounds(n *model.Node, adoptedAliases []string) bool {
	if n == nil || n.InboundSyncMode != "selected" {
		return true
	}
	return len(n.InboundTags) > 0 || len(adoptedAliases) > 0
}
