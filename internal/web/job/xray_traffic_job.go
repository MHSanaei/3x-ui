package job

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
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
	externalInform  externalTrafficInform
	clockFn         func() time.Time
	presenceDiag    xrayPresenceDiag
}

type xrayTrafficSample struct {
	id          string
	core        *xray.Process
	collectedAt time.Time
	coverage    xray.TrafficCoverage
	traffics    []*xray.Traffic
	clients     []*xray.ClientTraffic
	source      *inboundmove.ParticipantRequest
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

// observe logs rate-limited aggregate local-presence phase timings without identifiers or payloads.
func (d *xrayPresenceDiag) observe(now time.Time, a xrayPresenceAttempt) {
	if d.counts == nil {
		d.counts = make(map[string]uint64)
	}
	d.counts[a.outcome]++
	degraded := a.outcome != "published_complete" || a.total >= xray.NodeOnlineMaxAge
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

func uniqueOnlineUserEmails(users []xray.OnlineUser) []string {
	if len(users) == 0 {
		return nil
	}
	emails := make([]string, 0, len(users))
	seen := make(map[string]struct{}, len(users))
	for _, u := range users {
		if u.Email == "" {
			continue
		}
		if _, dup := seen[u.Email]; dup {
			continue
		}
		seen[u.Email] = struct{}{}
		emails = append(emails, u.Email)
	}
	return emails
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

type trafficCollectFunc func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error)

func (j *XrayTrafficJob) pollTraffic(collect func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, error)) (sample *xrayTrafficSample, needRestart, clientsDisabled bool) {
	sample, needRestart, clientsDisabled, _ = j.pollTrafficWithCoverage(func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error) {
		traffics, clients, core, err := collect()
		return traffics, clients, core, xray.TrafficCoverage{Users: true, Inbounds: true}, err
	}, nil)
	return sample, needRestart, clientsDisabled
}

func (j *XrayTrafficJob) pollTrafficWithCoverage(collect trafficCollectFunc, diag *xrayPresenceAttempt) (sample *xrayTrafficSample, needRestart, clientsDisabled bool, err error) {
	sample, needRestart, clientsDisabled, err = j.persistTrafficSample(collect, nil, diag)
	if err != nil && j.pending != nil {
		logger.Warning("Xray traffic commit not confirmed, retaining sample for retry:", err)
	}
	return sample, needRestart, clientsDisabled, err
}

func (j *XrayTrafficJob) persistTrafficSample(collect trafficCollectFunc, source *inboundmove.ParticipantRequest, diag *xrayPresenceAttempt) (sample *xrayTrafficSample, needRestart, clientsDisabled bool, err error) {
	if j.pending == nil {
		collectedAt := j.now()
		collectStarted := time.Now()
		traffics, clients, core, coverage, err := collect()
		if diag != nil {
			diag.collect = time.Since(collectStarted)
		}
		if err != nil {
			return nil, false, false, err
		}
		j.pending = &xrayTrafficSample{id: uuid.NewString(), core: core, collectedAt: collectedAt, coverage: coverage, traffics: traffics, clients: clients, source: source}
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

// Run collects traffic statistics from Xray, updates the database, and pushes
// real-time updates over WebSocket using compact delta payloads — no REST
// fallback, scales to 10k–20k+ clients per inbound.
func (j *XrayTrafficJob) Run() {
	polledAt := j.now()
	runStarted := time.Now()
	j.runMu.Lock()
	defer j.runMu.Unlock()
	if j.pending == nil && !j.xrayService.IsXrayRunning() {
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

	sample, needRestart, clientsDisabled, pollErr := j.pollTrafficWithCoverage(j.xrayService.GetXrayTrafficWithCoverage, &diag)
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
			} else {
				diag.outcome = "collect_failed"
			}
		}
		return
	}
	traffics, clientTraffics := sample.traffics, sample.clients
	maintStarted := time.Now()
	j.applyTrafficMaintenance(needRestart, clientsDisabled)
	diag.maintenance = time.Since(maintStarted)
	if batch, uri := j.externalInform.collect(polledAt, traffics, clientTraffics); batch != nil {
		// Off the accounting tick: a slow receiver must not delay the next poll.
		common.GoRecover("external-traffic-inform", func() { j.externalInform.deliver(batch, uri) })
	}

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
		queryAt := j.now()
		onlineStarted := time.Now()
		onlineUsers, apiMode, producer, ouErr := j.xrayService.GetOnlineUsersWithProcess()
		diag.online = time.Since(onlineStarted)
		if ouErr != nil {
			logger.Debug("get online users from xray api failed:", ouErr)
		} else if apiMode && producer != nil && producer == sample.core && producer == service.XrayProcess() && producer.IsRunning() {
			connCore = producer
			connAt = queryAt
			connEmails = uniqueOnlineUserEmails(onlineUsers)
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
				diag.outcome = "expired_at_publish"
			} else {
				diag.outcome = "published_complete"
			}
		}
	}

	// The traffic path only bumps last_online on a non-zero delta; keep it fresh for idle connections.
	if len(idleOnline) > 0 {
		bumpStarted := time.Now()
		if err := j.inboundService.BumpClientsLastOnline(idleOnline); err != nil {
			logger.Warning("bump last online for connected clients failed:", err)
		}
		diag.bump = time.Since(bumpStarted)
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
