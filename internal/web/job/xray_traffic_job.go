package job

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/outbound"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// XrayTrafficJob collects and processes traffic statistics from Xray, updating the database and optionally informing external APIs.
type XrayTrafficJob struct {
	settingService  service.SettingService
	xrayService     service.XrayService
	inboundService  service.InboundService
	outboundService outbound.OutboundService
	runMu           sync.Mutex
	pending         *xrayTrafficSample
	outgoingMu      sync.Mutex
	outgoing        []*xrayTrafficSample
	externalInform  externalTrafficInform
	clockFn         func() time.Time
	presenceDiag    xrayPresenceDiag
	lastIdleBump    map[string]time.Time
}

var idleLastOnlineBumpTimeout = 2 * time.Second

const idleLastOnlineBumpInterval = 30 * time.Second

type xrayTrafficSample struct {
	id          string
	core        *xray.Process
	collectedAt time.Time
	coverage    xray.TrafficCoverage
	traffics    []*xray.Traffic
	clients     []*xray.ClientTraffic
	source      *inboundmove.ParticipantRequest
	generation  uint64
}

type xrayPresenceDiag struct {
	counts          map[string]uint64
	lastLog         time.Time
	lastWarn        time.Time
	omittedSinceLog bool
}

type xrayPresenceAttempt struct {
	outcome      string
	pendingRetry bool
	coverage     xray.TrafficCoverage
	hasConns     bool
	sampleAge    time.Duration
	hasSampleAge bool
	collect      time.Duration
	commit       time.Duration
	maintenance  time.Duration
	online       time.Duration
	bump         time.Duration
	ws           time.Duration
	total        time.Duration
}

// observe logs rate-limited aggregate handoff timings without identifiers; outcomes reflect local eligibility.
func (d *xrayPresenceDiag) observe(now time.Time, a xrayPresenceAttempt) {
	if d.counts == nil {
		d.counts = make(map[string]uint64)
	}
	d.counts[a.outcome]++
	degraded := a.outcome != "complete_eligible" || a.total >= xray.NodeOnlineMaxAge
	if degraded {
		d.omittedSinceLog = true
	}
	sampleAgeMs := int64(-1)
	if a.hasSampleAge {
		sampleAgeMs = a.sampleAge.Milliseconds()
	}
	const format = "local xray presence outcome=%s pending_retry=%t cov_users=%t cov_inbounds=%t has_conns=%t sample_age_ms=%d collect_ms=%d commit_ms=%d maint_ms=%d online_ms=%d bump_ms=%d ws_ms=%d total_ms=%d cumulative=%v"
	if degraded {
		if d.lastWarn.IsZero() || now.Sub(d.lastWarn) >= time.Minute {
			d.lastWarn = now
			d.lastLog = now
			d.omittedSinceLog = false
			logger.Warningf(format, a.outcome, a.pendingRetry, a.coverage.Users, a.coverage.Inbounds, a.hasConns, sampleAgeMs,
				a.collect.Milliseconds(), a.commit.Milliseconds(), a.maintenance.Milliseconds(), a.online.Milliseconds(), a.bump.Milliseconds(), a.ws.Milliseconds(), a.total.Milliseconds(), d.counts)
		}
		return
	}
	interval := 5 * time.Minute
	if d.omittedSinceLog {
		interval = time.Minute
	}
	if d.lastLog.IsZero() || now.Sub(d.lastLog) >= interval {
		d.lastLog = now
		d.omittedSinceLog = false
		logger.Debugf(format, a.outcome, a.pendingRetry, a.coverage.Users, a.coverage.Inbounds, a.hasConns, sampleAgeMs,
			a.collect.Milliseconds(), a.commit.Milliseconds(), a.maintenance.Milliseconds(), a.online.Milliseconds(), a.bump.Milliseconds(), a.ws.Milliseconds(), a.total.Milliseconds(), d.counts)
	}
}

// clientStatsSnapshotMaxClients caps how many client_traffics rows the job
// ships as a full websocket snapshot per poll (same spirit as the
// controller's broadcastInboundsUpdateClientLimit). Above it, a snapshot
// would blow past the hub's payload cap and be dropped wholesale, so the job
// broadcasts only this poll's active rows and the UI leans on its 5s REST
// refetch for the rest.
const clientStatsSnapshotMaxClients = 5000

// splitMovedClientTraffics keeps the rows that actually moved bytes this poll,
// alongside the active-email list and set derived from the same pass.
//
// Xray reports a row for every known email whether or not it transferred
// anything, so on a large panel nearly every delta is zero. The database writes
// and the external-API inform consume the full slice before this point; the
// WebSocket frame only feeds the dashboard's live speed column, where an absent
// row and a zero row render identically. Broadcasting just the movers keeps that
// frame from growing with the client count — at 5k clients it was carrying about
// a megabyte of zeros every five seconds.
func splitMovedClientTraffics(clientTraffics []*xray.ClientTraffic) ([]*xray.ClientTraffic, []string, map[string]bool) {
	capacity := 0
	for _, ct := range clientTraffics {
		if ct != nil && ct.Up+ct.Down > 0 {
			capacity++
		}
	}
	moved := make([]*xray.ClientTraffic, 0, capacity)
	emails := make([]string, 0, capacity)
	active := make(map[string]bool, capacity)
	for _, ct := range clientTraffics {
		if ct == nil || ct.Up+ct.Down <= 0 {
			continue
		}
		moved = append(moved, ct)
		emails = append(emails, ct.Email)
		active[ct.Email] = true
	}
	return moved, emails, active
}

// NewXrayTrafficJob creates a new traffic collection job instance.
func NewXrayTrafficJob() *XrayTrafficJob {
	return new(XrayTrafficJob)
}

func (j *XrayTrafficJob) now() time.Time {
	if j.clockFn != nil {
		return j.clockFn()
	}
	return time.Now()
}

func (j *XrayTrafficJob) collectOnlineUsers(expected *xray.Process, diag *xrayPresenceAttempt) ([]string, time.Time, *xray.Process) {
	queryAt := j.now()
	onlineStarted := time.Now()
	onlineUsers, apiMode, producer, ouErr := j.xrayService.GetOnlineUsersWithProcess()
	if diag != nil {
		diag.online = time.Since(onlineStarted)
	}
	if ouErr != nil {
		logger.Debug("get online users from xray api failed:", ouErr)
		return nil, time.Time{}, nil
	}
	if !apiMode || producer == nil || producer != service.XrayProcess() || !producer.IsRunning() {
		return nil, time.Time{}, nil
	}
	if expected != nil && producer != expected {
		return nil, time.Time{}, nil
	}
	connEmails := make([]string, 0, len(onlineUsers))
	seenOnline := make(map[string]struct{}, len(onlineUsers))
	for _, u := range onlineUsers {
		if u.Email == "" {
			continue
		}
		if _, dup := seenOnline[u.Email]; dup {
			continue
		}
		seenOnline[u.Email] = struct{}{}
		connEmails = append(connEmails, u.Email)
	}
	return connEmails, queryAt, producer
}

func (j *XrayTrafficJob) dueIdleLastOnline(emails []string, now time.Time) []string {
	for email, at := range j.lastIdleBump {
		if now.Before(at) || now.Sub(at) >= idleLastOnlineBumpInterval {
			delete(j.lastIdleBump, email)
		}
	}
	if len(emails) == 0 {
		return nil
	}
	due := make([]string, 0, len(emails))
	for _, email := range emails {
		if _, recent := j.lastIdleBump[email]; !recent {
			due = append(due, email)
		}
	}
	return due
}

type trafficCollectFunc func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error)

func (j *XrayTrafficJob) pollTraffic(collect trafficCollectFunc, diag *xrayPresenceAttempt) (sample *xrayTrafficSample, needRestart, clientsDisabled bool, err error) {
	sample, needRestart, clientsDisabled, err = j.persistTrafficSample(collect, nil, diag)
	if err != nil && j.pending != nil {
		logger.Warning("Xray traffic commit not confirmed, retaining sample for retry:", err)
	}
	return sample, needRestart, clientsDisabled, err
}

func (j *XrayTrafficJob) persistTrafficSample(collect trafficCollectFunc, source *inboundmove.ParticipantRequest, diag *xrayPresenceAttempt) (sample *xrayTrafficSample, needRestart, clientsDisabled bool, err error) {
	if j.pending == nil {
		collectedAt := j.now()
		generation := database.RestoreGeneration()
		collectStarted := time.Now()
		traffics, clients, core, coverage, err := collect()
		if diag != nil {
			diag.collect = time.Since(collectStarted)
		}
		if err != nil {
			return nil, false, false, err
		}
		j.pending = &xrayTrafficSample{id: uuid.NewString(), core: core, collectedAt: collectedAt, coverage: coverage, traffics: traffics, clients: clients, source: source, generation: generation}
	}
	sample = j.pending
	commitStarted := time.Now()
	if sample.source == nil {
		needRestart, clientsDisabled, err = j.inboundService.AddXrayTrafficBatch(sample.id, sample.traffics, sample.clients)
	} else {
		needRestart, clientsDisabled, err = j.inboundService.AddXrayMoveSourceBatch(sample.id, sample.traffics, sample.clients, *sample.source)
	}
	if diag != nil {
		diag.commit = time.Since(commitStarted)
	}
	if err != nil {
		return nil, false, false, err
	}
	j.pending = nil
	return sample, needRestart, clientsDisabled, nil
}

// CollectOutgoingCore queues the last counters of a core about to stop; the next poll commits them.
// The caller holds the Xray lifecycle lock, which a poll takes while it holds runMu.
func (j *XrayTrafficJob) CollectOutgoingCore(ctx context.Context) error {
	collectedAt := j.now()
	generation := database.RestoreGeneration()
	traffics, clients, core, coverage, err := j.xrayService.GetXrayTrafficWithCoverageContext(ctx)
	if err != nil {
		return err
	}
	j.outgoingMu.Lock()
	defer j.outgoingMu.Unlock()
	j.outgoing = append(j.outgoing, &xrayTrafficSample{id: uuid.NewString(), core: core, collectedAt: collectedAt, coverage: coverage, traffics: traffics, clients: clients, generation: generation})
	return nil
}

// discardReplacedDatabaseSamples drops usage measured for data that a restore has replaced.
func (j *XrayTrafficJob) discardReplacedDatabaseSamples() {
	replaced := func(sample *xrayTrafficSample) bool { return sample.generation != database.RestoreGeneration() }
	if j.pending != nil && replaced(j.pending) {
		j.pending = nil
	}
	j.outgoingMu.Lock()
	defer j.outgoingMu.Unlock()
	j.outgoing = slices.DeleteFunc(j.outgoing, replaced)
}

func (j *XrayTrafficJob) hasOutgoing() bool {
	j.outgoingMu.Lock()
	defer j.outgoingMu.Unlock()
	return len(j.outgoing) > 0
}

func (j *XrayTrafficJob) takeOutgoing() *xrayTrafficSample {
	j.outgoingMu.Lock()
	defer j.outgoingMu.Unlock()
	if len(j.outgoing) == 0 {
		return nil
	}
	sample := j.outgoing[0]
	j.outgoing = j.outgoing[1:]
	return sample
}

// commitOutgoing commits the queue through pending. The receipt holds one batch ID, so a sample
// with an unconfirmed commit must be retried before any other one is committed.
func (j *XrayTrafficJob) commitOutgoing(polledAt time.Time) error {
	for j.pending == nil {
		if j.pending = j.takeOutgoing(); j.pending == nil {
			return nil
		}
		if err := j.commitPending(polledAt); err != nil {
			return err
		}
	}
	return nil
}

func (j *XrayTrafficJob) commitPending(polledAt time.Time) error {
	sample, needRestart, clientsDisabled, err := j.persistTrafficSample(nil, nil, nil)
	if err != nil {
		return err
	}
	j.applyCommittedSample(polledAt, sample, needRestart, clientsDisabled)
	return nil
}

// FlushStoppedTraffic commits and reports what is left when no poll will follow.
func (j *XrayTrafficJob) FlushStoppedTraffic() error {
	j.runMu.Lock()
	defer j.runMu.Unlock()
	defer j.externalInform.flush()
	j.discardReplacedDatabaseSamples()
	if j.pending != nil {
		if err := j.commitPending(j.now()); err != nil {
			return err
		}
	}
	return j.commitOutgoing(j.now())
}

// FlushDrainedTCPInbound commits outstanding traffic before collecting a verified final sample.
// It must run on the same job instance that regularly polls the source core.
func (j *XrayTrafficJob) FlushDrainedTCPInbound(ctx context.Context, source inboundmove.ParticipantRequest, expected *xray.Process, tag string, port int, checkWorkers func(context.Context) error) (string, error) {
	if source.Role != inboundmove.Source {
		return "", inboundmove.ErrInvalidPlan
	}
	if !j.runMu.TryLock() {
		return "", errors.New("the Xray traffic collector is busy")
	}
	defer j.runMu.Unlock()
	j.discardReplacedDatabaseSamples()

	collect := func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error) {
		traffics, clients, err := j.xrayService.GetDrainedXrayTraffic(ctx, expected, tag, port, checkWorkers)
		if err != nil {
			return nil, nil, nil, xray.TrafficCoverage{}, err
		}
		return traffics, clients, expected, xray.TrafficCoverage{}, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	receipt, err := inboundmove.ReadParticipant(ctx, database.GetDB(), source)
	if err != nil {
		return "", err
	}
	if receipt.SourceBatchID != "" {
		return receipt.SourceBatchID, nil
	}
	if receipt.ActiveResource == nil {
		return "", inboundmove.ErrInvalidPhase
	}
	if j.pending != nil {
		pending, restart, disabled, err := j.persistTrafficSample(collect, nil, nil)
		if err != nil {
			return "", err
		}
		j.applyTrafficMaintenance(restart, disabled)
		if pending.source != nil && *pending.source == source {
			return pending.id, nil
		}
	}
	if err := j.commitOutgoing(j.now()); err != nil {
		return "", err
	}
	sample, restart, disabled, err := j.persistTrafficSample(collect, &source, nil)
	if err != nil {
		return "", err
	}
	j.applyTrafficMaintenance(restart, disabled)
	return sample.id, nil
}

func (j *XrayTrafficJob) applyTrafficMaintenance(needRestart, clientsDisabled bool) {
	if clientsDisabled {
		j.xrayService.ApplyPendingDepletionRestart()
		websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
	}
	if needRestart {
		j.xrayService.SetToNeedRestartFrom(service.XrayOriginTrafficAccounting)
	}
}

func (j *XrayTrafficJob) applyCommittedSample(polledAt time.Time, sample *xrayTrafficSample, needRestart, clientsDisabled bool) {
	j.applyTrafficMaintenance(needRestart, clientsDisabled)
	if batch, uri := j.externalInform.collect(polledAt, sample.traffics, sample.clients); batch != nil {
		j.externalInform.deliverAsync(batch, uri)
	}
}

// Run collects traffic statistics from Xray, updates the database, and pushes
// real-time updates over WebSocket using compact delta payloads — no REST
// fallback, scales to 10k–20k+ clients per inbound.
func (j *XrayTrafficJob) Run() {
	polledAt := j.now()
	runStarted := time.Now()
	j.runMu.Lock()
	defer j.runMu.Unlock()
	j.discardReplacedDatabaseSamples()
	if j.pending == nil && !j.hasOutgoing() && !j.xrayService.IsXrayRunning() {
		return
	}
	var diag xrayPresenceAttempt
	diag.pendingRetry = j.pending != nil
	recordDiag := false
	defer func() {
		if !recordDiag {
			return
		}
		diag.total = time.Since(runStarted)
		j.presenceDiag.observe(j.now(), diag)
	}()

	var (
		sample                       *xrayTrafficSample
		needRestart, clientsDisabled bool
	)
	pollErr := j.commitOutgoing(polledAt)
	if pollErr != nil {
		logger.Warning("stopped Xray core's traffic commit not confirmed, retaining sample for retry:", pollErr)
	} else {
		sample, needRestart, clientsDisabled, pollErr = j.pollTraffic(j.xrayService.GetXrayTrafficWithCoverage, &diag)
	}
	if sample == nil {
		if pollErr != nil && j.xrayService.IsXrayRunning() {
			recordDiag = true
			if j.pending != nil {
				diag.outcome = "commit_failed"
				diag.coverage = j.pending.coverage
				if !j.pending.collectedAt.IsZero() {
					diag.sampleAge = max(0, j.now().Sub(j.pending.collectedAt))
					diag.hasSampleAge = true
				}
				connEmails, connAt, connCore := j.collectOnlineUsers(nil, &diag)
				if connCore != nil && !connAt.IsZero() {
					diag.hasConns = true
					j.inboundService.PublishXrayOnlineSample(connCore, xray.XrayOnlineSample{
						ConnectionEmails: connEmails,
						ConnectionAt:     connAt.UnixMilli(),
						HasConnections:   true,
					}, j.now().UnixMilli())
				}
			} else {
				diag.outcome = "collect_failed"
			}
		}
		return
	}
	traffics, clientTraffics := sample.traffics, sample.clients
	maintStarted := time.Now()
	j.applyCommittedSample(polledAt, sample, needRestart, clientsDisabled)
	diag.maintenance = time.Since(maintStarted)

	// Live online statistics require a running core. The committed sample does not.
	if !j.xrayService.IsXrayRunning() {
		return
	}

	// Derive local online signals from this poll's deltas rather than the shared
	// last_online column, which remote-node syncs also bump.
	movedTraffics, deltaEmails, deltaActive := splitMovedClientTraffics(clientTraffics)
	activeEmails := deltaEmails
	var (
		connEmails []string
		connAt     time.Time
		connCore   *xray.Process
		idleOnline []string
	)
	if sample.core != nil && sample.core == service.XrayProcess() {
		connEmails, connAt, connCore = j.collectOnlineUsers(sample.core, &diag)
		if connCore != nil {
			idleOnline = make([]string, 0, len(connEmails))
			for _, email := range connEmails {
				if !deltaActive[email] {
					activeEmails = append(activeEmails, email)
					idleOnline = append(idleOnline, email)
				}
			}
		}
	}

	// Pair delta emails with the inbound tags that moved bytes this poll (#4859).
	activeInboundTags := make([]string, 0, len(traffics))
	for _, tr := range traffics {
		if tr != nil && tr.IsInbound && tr.Up+tr.Down > 0 {
			activeInboundTags = append(activeInboundTags, tr.Tag)
		}
	}

	// Publish before synchronous last_online writes so DB writer waits do not delay presence.
	recordDiag = true
	diag.coverage = sample.coverage
	diag.hasConns = connCore == sample.core && !connAt.IsZero()
	if sample.core == nil || sample.core != service.XrayProcess() {
		diag.outcome = "process_changed"
	} else {
		var onlineSample xray.XrayOnlineSample
		if sample.source == nil && sample.coverage.Complete() && !sample.collectedAt.IsZero() {
			onlineSample.TrafficEmails = deltaEmails
			onlineSample.TrafficInboundTags = activeInboundTags
			onlineSample.TrafficAt = sample.collectedAt.UnixMilli()
			onlineSample.HasTrafficCoverage = true
		}
		if diag.hasConns {
			onlineSample.ConnectionEmails = connEmails
			onlineSample.ConnectionAt = connAt.UnixMilli()
			onlineSample.HasConnections = true
		}
		publishAt := j.now()
		if onlineSample.HasTrafficCoverage || onlineSample.HasConnections {
			j.inboundService.PublishXrayOnlineSample(sample.core, onlineSample, publishAt.UnixMilli())
		}
		switch {
		case sample.source != nil:
			diag.outcome = "move_drain"
		case !sample.coverage.Complete():
			diag.outcome = "partial_coverage"
		case sample.collectedAt.IsZero():
			diag.outcome = "missing_timestamp"
		default:
			diag.sampleAge = max(0, publishAt.Sub(sample.collectedAt))
			diag.hasSampleAge = true
			if diag.sampleAge >= xray.NodeOnlineMaxAge {
				diag.outcome = "source_age_exceeded"
			} else {
				diag.outcome = "complete_eligible"
			}
		}
	}

	// The traffic path only bumps last_online on a non-zero delta; coalesce and bound idle bumps.
	bumpAt := j.now()
	if due := j.dueIdleLastOnline(idleOnline, bumpAt); len(due) > 0 {
		bumpStarted := time.Now()
		bumpCtx, cancel := context.WithTimeout(context.Background(), idleLastOnlineBumpTimeout)
		err := j.inboundService.BumpClientsLastOnlineContext(bumpCtx, due)
		cancel()
		diag.bump = time.Since(bumpStarted)
		if err != nil {
			logger.Warning("bump last online for connected clients failed:", err)
		} else {
			if j.lastIdleBump == nil {
				j.lastIdleBump = make(map[string]time.Time, len(due))
			}
			for _, email := range due {
				j.lastIdleBump[email] = bumpAt
			}
		}
	}

	if !websocket.HasClients() {
		return
	}
	wsStarted := time.Now()
	defer func() { diag.ws = time.Since(wsStarted) }()

	// Small installs broadcast the full snapshot (see GetAllClientTraffics for
	// why deltas alone left UI rows stale). Above the threshold the snapshot
	// would be dropped by the hub's payload cap anyway, so ship this poll's
	// active rows instead and scope last-online to them; the initial full map
	// still arrives over REST.
	snapshot := true
	if total, countErr := j.inboundService.CountClientTraffics(); countErr != nil {
		logger.Warning("count client traffics for websocket failed:", countErr)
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
		logger.Warning("get client traffics for websocket failed:", statsErr)
	}

	var lastOnlineMap map[string]int64
	if snapshot {
		var err error
		if lastOnlineMap, err = j.inboundService.GetClientsLastOnline(); err != nil {
			logger.Warning("get clients last online failed:", err)
		}
	} else {
		lastOnlineMap = make(map[string]int64, len(stats))
		for _, ct := range stats {
			if ct != nil {
				lastOnlineMap[ct.Email] = ct.LastOnline
			}
		}
	}
	if lastOnlineMap == nil {
		lastOnlineMap = make(map[string]int64)
	}
	onlineClients := j.inboundService.GetOnlineClients()
	if onlineClients == nil {
		onlineClients = []string{}
	}
	websocket.BroadcastTraffic(map[string]any{
		"traffics":       traffics,
		"clientTraffics": movedTraffics,
		"onlineClients":  onlineClients,
		"onlineByGuid":   j.inboundService.GetOnlineClientsByGuid(),
		"activeInbounds": j.inboundService.GetActiveInboundsByGuid(),
		"lastOnlineMap":  lastOnlineMap,
	})

	clientStatsPayload := map[string]any{"snapshot": snapshot}
	if len(stats) > 0 {
		clientStatsPayload["clients"] = stats
	}
	if inboundSummary, err := j.inboundService.GetInboundsTrafficSummary(); err != nil {
		logger.Warning("get inbounds traffic summary for websocket failed:", err)
	} else if len(inboundSummary) > 0 {
		clientStatsPayload["inbounds"] = inboundSummary
	}
	if len(clientStatsPayload) > 1 {
		websocket.BroadcastClientStats(clientStatsPayload)
	}

	if updatedOutbounds, err := j.outboundService.GetOutboundsTraffic(); err == nil && updatedOutbounds != nil {
		websocket.BroadcastOutbounds(updatedOutbounds)
	} else if err != nil {
		logger.Warning("get all outbounds for websocket failed:", err)
	}
}
