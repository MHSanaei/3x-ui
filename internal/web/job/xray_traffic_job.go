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
}

var _ service.TrafficAccountingGate = (*XrayTrafficJob)(nil)

type xrayTrafficSample struct {
	id          string
	core        *xray.Process
	collectedAt time.Time
	traffics    []*xray.Traffic
	clients     []*xray.ClientTraffic
	source      *inboundmove.ParticipantRequest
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

func (j *XrayTrafficJob) pollTraffic(collect func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, error)) (sample *xrayTrafficSample, needRestart, clientsDisabled bool) {
	sample, needRestart, clientsDisabled, err := j.persistTrafficSample(collect, nil)
	if err != nil && j.pending != nil {
		logger.Warning("Xray traffic commit not confirmed, retaining sample for retry:", err)
	}
	return sample, needRestart, clientsDisabled
}

func (j *XrayTrafficJob) persistTrafficSample(collect func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, error), source *inboundmove.ParticipantRequest) (sample *xrayTrafficSample, needRestart, clientsDisabled bool, err error) {
	if j.pending == nil {
		collectedAt := j.now()
		traffics, clients, core, err := collect()
		if err != nil {
			return nil, false, false, err
		}
		j.pending = &xrayTrafficSample{id: uuid.NewString(), core: core, collectedAt: collectedAt, traffics: traffics, clients: clients, source: source}
	}
	sample = j.pending
	if sample.source == nil {
		needRestart, clientsDisabled, err = j.inboundService.AddXrayTrafficBatch(sample.id, sample.traffics, sample.clients)
	} else {
		needRestart, clientsDisabled, err = j.inboundService.AddXrayMoveSourceBatch(sample.id, sample.traffics, sample.clients, *sample.source)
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

	collect := func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, error) {
		traffics, clients, err := j.xrayService.GetDrainedXrayTraffic(ctx, expected, tag, port, checkWorkers)
		if err != nil {
			return nil, nil, nil, err
		}
		return traffics, clients, expected, nil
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
		pending, restart, disabled, err := j.persistTrafficSample(collect, nil)
		if err != nil {
			return "", err
		}
		j.applyTrafficMaintenance(restart, disabled)
		if pending.source != nil && *pending.source == source {
			return pending.id, nil
		}
	}
	sample, restart, disabled, err := j.persistTrafficSample(collect, &source)
	if err != nil {
		return "", err
	}
	j.applyTrafficMaintenance(restart, disabled)
	return sample.id, nil
}

// PauseAndDrain commits any pending sample and holds the poll lock until the
// returned resume runs, so a rename cannot race a sample carrying the old tag.
func (j *XrayTrafficJob) PauseAndDrain() (func(), error) {
	j.runMu.Lock()
	drain := func() error {
		_, needRestart, clientsDisabled, err := j.persistTrafficSample(j.xrayService.GetXrayTrafficWithProcess, nil)
		if err != nil {
			return err
		}
		j.applyTrafficMaintenance(needRestart, clientsDisabled)
		return nil
	}
	if j.pending != nil {
		if err := drain(); err != nil {
			j.runMu.Unlock()
			return nil, err
		}
	}
	if j.xrayService.IsXrayRunning() {
		if err := drain(); err != nil {
			j.runMu.Unlock()
			return nil, err
		}
	}
	return j.runMu.Unlock, nil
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
	j.runMu.Lock()
	defer j.runMu.Unlock()
	if j.pending == nil && !j.xrayService.IsXrayRunning() {
		return
	}
	sample, needRestart, clientsDisabled := j.pollTraffic(j.xrayService.GetXrayTrafficWithProcess)
	if sample == nil {
		return
	}
	traffics, clientTraffics := sample.traffics, sample.clients
	j.applyTrafficMaintenance(needRestart, clientsDisabled)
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
		if onlineUsers, apiMode, producer, ouErr := j.xrayService.GetOnlineUsersWithProcess(); ouErr != nil {
			logger.Debug("get online users from xray api failed:", ouErr)
		} else if apiMode && producer != nil && producer == sample.core && producer == service.XrayProcess() && producer.IsRunning() {
			connCore = producer
			connAt = queryAt
			connEmails = make([]string, 0, len(onlineUsers))
			idleOnline = make([]string, 0, len(onlineUsers))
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
				if !deltaActive[u.Email] {
					activeEmails = append(activeEmails, u.Email)
					idleOnline = append(idleOnline, u.Email)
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
	if sample.core != nil && sample.core == service.XrayProcess() {
		var onlineSample xray.XrayOnlineSample
		if sample.source == nil && !sample.collectedAt.IsZero() {
			onlineSample.TrafficEmails = deltaEmails
			onlineSample.TrafficInboundTags = activeInboundTags
			onlineSample.TrafficAt = sample.collectedAt.UnixMilli()
			onlineSample.HasTrafficCoverage = true
		}
		if connCore == sample.core && !connAt.IsZero() {
			onlineSample.ConnectionEmails = connEmails
			onlineSample.ConnectionAt = connAt.UnixMilli()
			onlineSample.HasConnections = true
		}
		if onlineSample.HasTrafficCoverage || onlineSample.HasConnections {
			j.inboundService.PublishXrayOnlineSample(sample.core, onlineSample, j.now().UnixMilli())
		}
	}

	// The traffic path only bumps last_online on a non-zero delta; keep it fresh for idle connections.
	if len(idleOnline) > 0 {
		if err := j.inboundService.BumpClientsLastOnline(idleOnline); err != nil {
			logger.Warning("bump last online for connected clients failed:", err)
		}
	}

	if !websocket.HasClients() {
		return
	}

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
