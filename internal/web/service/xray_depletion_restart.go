package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// pendingXraySessionDrop asks the next tick to replace the core: the API removed a client's
// credential, and only a new process ends the sessions that client still has open.
// sessionDropMu serializes transitions across pendingXraySessionDrop and the monotonic
// requested/covered generations so concurrent mark/consume/cover calls cannot lose a pending drop.
var (
	sessionDropMu           sync.Mutex
	pendingXraySessionDrop  atomic.Bool
	pendingDropProcess      atomic.Pointer[xray.Process]
	sessionDropRequestedGen atomic.Uint64
	sessionDropCoveredGen   atomic.Uint64

	// A failed remote request stays pending on its receiver. The next restart
	// tick retries against fresh config only while the same core is serving.
	pendingRemoteSessionDrop atomic.Pointer[remoteSessionDrop]

	// remoteDepletionInFlight admits at most one remote depletion handler at a time (#7547).
	remoteDepletionInFlight atomic.Bool

	// Bounds a single admitted remote depletion beyond the master's 4s RPC budget
	// while remaining below HTTP WriteTimeout (30s) and restore drain (60s).
	remoteDepletionProcessTimeout = 25 * time.Second
)

type remoteSessionDrop struct {
	process *xray.Process
	emails  []string
}

func markSessionDropPending() uint64 {
	sessionDropMu.Lock()
	gen := sessionDropRequestedGen.Add(1)
	pendingDropProcess.Store(xrayState.activeCleanupProcess())
	pendingXraySessionDrop.Store(true)
	sessionDropMu.Unlock()
	xrayState.cancelStartupForRemoval()
	return gen
}

// sessionCutoffFor reports a requested drop that this core still serves.
// A request made for a replaced core is stale: its sessions ended with it.
func sessionCutoffFor(process *xray.Process) bool {
	if process == nil || !pendingXraySessionDrop.Load() {
		return false
	}
	return pendingDropProcess.Load() == process
}

// consumePendingSessionDrop atomically consumes pendingXraySessionDrop and returns the
// generation that a caller must verify is still uncovered after acquiring the Xray lock.
func consumePendingSessionDrop() (bool, uint64) {
	sessionDropMu.Lock()
	defer sessionDropMu.Unlock()
	if !pendingXraySessionDrop.Swap(false) {
		return false, 0
	}
	req := sessionDropRequestedGen.Load()
	cov := sessionDropCoveredGen.Load()
	if req <= cov {
		// Direct pendingXraySessionDrop.Store(true) callers (e.g. legacy tests) still
		// receive a strictly newer uncovered generation.
		req = sessionDropRequestedGen.Add(1)
	}
	return true, req
}

// markSessionDropCovered advances coverage to preRestartGen captured before config load.
func markSessionDropCovered(preRestartGen uint64) {
	sessionDropMu.Lock()
	defer sessionDropMu.Unlock()
	if preRestartGen > sessionDropCoveredGen.Load() {
		sessionDropCoveredGen.Store(preRestartGen)
	}
	if sessionDropRequestedGen.Load() <= sessionDropCoveredGen.Load() {
		pendingXraySessionDrop.Store(false)
		pendingDropProcess.Store(nil)
	}
}

func sessionDropStillUncovered(targetGen uint64) bool {
	if targetGen == 0 {
		return true
	}
	sessionDropMu.Lock()
	defer sessionDropMu.Unlock()
	return sessionDropStillUncoveredLocked(targetGen)
}

func sessionDropStillUncoveredLocked(targetGen uint64) bool {
	if targetGen == 0 {
		return true
	}
	return targetGen > sessionDropCoveredGen.Load()
}

func removalLeavesXraySessions(inbound *model.Inbound) bool {
	if !inbound.Enable {
		return false
	}
	switch inbound.Protocol {
	case model.MTProto, model.AmneziaWG, model.TUIC, model.WireGuard:
		return false
	default:
		return true
	}
}

func queueLocalDepletionRestart(batch *trafficMutationBatch) {
	if batch == nil {
		return
	}
	hasRemoval := false
	for _, plan := range batch.localPlans {
		if plan.action == trafficRemoveUser && removalLeavesXraySessions(&plan.inbound) {
			hasRemoval = true
			break
		}
	}
	if !hasRemoval {
		return
	}
	enabled, err := (&SettingService{}).GetRestartXrayOnClientDepleted()
	if err != nil {
		logger.Warning("get restartXrayOnClientDepleted failed:", err)
		return
	}
	if !enabled {
		return
	}
	if batch.localOutcome.removalsConfirmed && batch.localOutcome.process != nil && batch.localOutcome.config != nil {
		if lock.TryLock() {
			skip := targetedCutoffAuthorityValidLocked(batch.localOutcome.process, batch.localOutcome.config)
			lock.Unlock()
			if skip {
				return
			}
		}
	}
	markSessionDropPending()
}

// ApplyTrafficMaintenance acts on what InboundService.AddTraffic reports: only that call knows the core
// API refused a change, so a caller that drops the answer leaves the core on the old clients.
func (s *XrayService) ApplyTrafficMaintenance(needRestart, clientsDisabled bool) {
	if clientsDisabled {
		s.ApplyPendingDepletionRestart()
	}
	if needRestart {
		s.SetToNeedRestartFrom(XrayOriginTrafficAccounting)
	}
}

// ApplyPendingDepletionRestart drops sessions for a committed local depletion batch.
func (s *XrayService) ApplyPendingDepletionRestart() {
	ok, targetGen := consumePendingSessionDrop()
	if !ok || (!s.IsXrayRunning() && !xrayState.hasUnreapedChild()) {
		return
	}
	if err := s.restartXrayFromForDropGen(false, XrayOriginClientDepletion, "", true, targetGen, true); err != nil {
		logger.Error("restart xray after client depletion failed:", err)
		if sessionDropStillUncovered(targetGen) {
			markSessionDropPending()
		}
	}
}

// DropDepletedSessions replaces the core if disabled clients may still have
// sessions. Without usable emails, it checks the whole served roster.
func (s *XrayService) DropDepletedSessions(emails []string) error {
	return s.DropDepletedSessionsContext(context.Background(), emails)
}

func (s *XrayService) DropDepletedSessionsContext(ctx context.Context, emails []string) error {
	return s.dropDepletedSessionsContext(ctx, emails, false)
}

// ErrDepletionDesiredStatePending reports that a strict cutoff found requested credentials still active.
var ErrDepletionDesiredStatePending = errors.New("depletion cutoff is waiting for disabled credentials")

// ErrDepletionReceiverBusy reports that a remote depletion could not be admitted without blocking.
var ErrDepletionReceiverBusy = errors.New("depletion cutoff receiver is busy")

var errDepletionDesiredStatePending = ErrDepletionDesiredStatePending

func (s *XrayService) dropDepletedSessions(emails []string, requireInactive bool) error {
	return s.dropDepletedSessionsContext(context.Background(), emails, requireInactive)
}

func (s *XrayService) dropDepletedSessionsContext(ctx context.Context, emails []string, requireInactive bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	normalized := normalizeDepletionEmails(emails)
	if requireInactive && len(normalized) != len(emails) {
		return errors.New("invalid depletion cutoff email")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !remoteDepletionInFlight.CompareAndSwap(false, true) {
		return ErrDepletionReceiverBusy
	}
	defer remoteDepletionInFlight.Store(false)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Fail fast before traffic maintenance when the lifecycle lock is already contended.
	if !lock.TryLock() {
		return ErrDepletionReceiverBusy
	}
	lock.Unlock()
	// Decouple the single admitted operation from short caller disconnects so slow nodes
	// still complete the cutoff, while respecting panel shutdown, DB restore, and a hard bound.
	opCtx, cancelOp := databaseWorkContext(remoteDepletionProcessTimeout)
	defer cancelOp()
	if !isManuallyStopped.Load() && s.IsXrayRunning() {
		maintain, err := shouldMaintainBeforeDepletion(opCtx, normalized)
		if err != nil {
			if requireInactive || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			logger.Warning("check traffic maintenance before Xray depletion drop failed:", err)
			maintain = true
		}
		if maintain {
			needRestart, _, err := s.inboundService.AddTrafficContext(opCtx, nil, nil)
			s.ApplyTrafficMaintenance(needRestart, false)
			if err != nil {
				if requireInactive || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				logger.Warning("traffic maintenance before Xray depletion drop failed:", err)
			}
		}
	}
	if err := opCtx.Err(); err != nil {
		return err
	}
	if !lock.TryLock() {
		return ErrDepletionReceiverBusy
	}
	defer lock.Unlock()
	if err := opCtx.Err(); err != nil {
		return err
	}
	previous := currentXrayProcess()
	if previous == nil || !previous.IsRunning() {
		if reaped, _, reapErr := s.reapUnreapedChildrenLocked(); !reaped {
			return reapErr
		}
		return ctx.Err()
	}
	var err error
	if isManuallyStopped.Load() {
		if exited, stopErr := s.stopAndCheckCoreExit(previous); !exited {
			err = stopErr
		}
	} else {
		err = s.dropDepletedSessionsLocked(opCtx, previous, normalized, requireInactive)
	}
	if err == nil {
		return ctx.Err()
	}
	if errors.Is(err, errDepletionDesiredStatePending) ||
		errors.Is(err, ErrDepletionReceiverBusy) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// Keep at most one request body. The strict sender retains an unacknowledged
	// request, so the receiver can retry the normal roster check.
	if pending := pendingRemoteSessionDrop.Load(); pending != nil &&
		pending.process == previous && !slices.Equal(pending.emails, normalized) {
		normalized = nil
	}
	pendingRemoteSessionDrop.Store(&remoteSessionDrop{process: previous, emails: normalized})
	return err
}

func (s *XrayService) retryRemoteSessionDrop() {
	if pendingRemoteSessionDrop.Load() == nil {
		return
	}
	lock.Lock()
	defer lock.Unlock()
	pending := pendingRemoteSessionDrop.Swap(nil)
	if pending == nil || !pending.process.IsRunning() {
		return
	}
	var err error
	if pending.process != currentXrayProcess() || isManuallyStopped.Load() {
		// Retry the original cutoff without touching a replacement or
		// starting a core that the operator intended to stop.
		if exited, stopErr := s.stopAndCheckCoreExit(pending.process); !exited {
			err = stopErr
		}
	} else {
		err = s.dropDepletedSessionsLocked(context.Background(), pending.process, pending.emails, false)
	}
	if err != nil {
		pendingRemoteSessionDrop.Store(pending)
		logger.Error("retry remote Xray session drop failed:", err)
	}
}

func (s *XrayService) dropDepletedSessionsLocked(ctx context.Context, previous *xray.Process, emails []string, requireInactive bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	oldPID, _ := previous.LifecycleState()
	if !requireInactive && len(emails) > 0 && !previous.HasServedInactiveEmail(nil, emails) {
		logger.Infof("xray lifecycle event=coalesced origin=%s reason=already_covered old_pid=%d emails=%d",
			XrayOriginClientDepletion, oldPID, len(emails))
		return nil
	}
	preDropGen := sessionDropRequestedGen.Load()
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(emails) > 0 {
		// Resolve active credentials via indexed tables first so converged or pending
		// checks skip rebuilding multi-MB inbounds.settings when no restart is needed.
		active, err := activeDepletionEmails(ctx, emails)
		if err != nil {
			return err
		}
		var remaining error
		if requireInactive {
			for _, email := range emails {
				if _, exists := active[email]; exists {
					remaining = errDepletionDesiredStatePending
					break
				}
			}
		}
		if !previous.HasServedInactiveEmail(active, emails) {
			logger.Infof("xray lifecycle event=coalesced origin=%s reason=no_inactive_sessions old_pid=%d emails=%d",
				XrayOriginClientDepletion, oldPID, len(emails))
			return remaining
		}
	}
	if err := adGuardAssets.Acquire(ctx, 1); err != nil {
		return err
	}
	defer adGuardAssets.Release(1)
	cfg, err := s.getXrayConfig(database.GetDB().WithContext(ctx), false)
	if err != nil {
		return err
	}
	defer panelOpenVPN.Release(cfg.OpenVPN)
	if err := ctx.Err(); err != nil {
		return err
	}
	active := xray.ClientEmails(cfg)
	var remaining error
	if requireInactive {
		for _, email := range emails {
			if _, exists := active[email]; exists {
				remaining = errDepletionDesiredStatePending
				break
			}
		}
	}
	if !previous.HasServedInactiveEmail(active, emails) {
		logger.Infof("xray lifecycle event=coalesced origin=%s reason=no_inactive_sessions old_pid=%d emails=%d",
			XrayOriginClientDepletion, oldPID, len(emails))
		return remaining
	}
	// Once replacement begins, finish safely even if the HTTP client disconnects.
	if err := s.restartXrayFromLocked(false, XrayOriginClientDepletion, "", true, preDropGen, cfg); err != nil {
		return err
	}
	return remaining
}

func shouldMaintainBeforeDepletion(ctx context.Context, emails []string) (bool, error) {
	if len(emails) == 0 {
		return true, nil
	}
	db := database.GetDB().WithContext(ctx)
	cond, condArgs := depletedCond(db)
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var exists int
		args := append([]any{batch, true}, condArgs...)
		if err := db.Model(&xray.ClientTraffic{}).
			Select("1").
			Where("email IN ? AND enable = ? AND "+cond, args...).
			Limit(1).
			Scan(&exists).Error; err != nil {
			return false, err
		}
		if exists == 1 {
			return true, nil
		}
	}
	return false, nil
}

func activeDepletionEmails(ctx context.Context, emails []string) (map[string]struct{}, error) {
	active := make(map[string]struct{}, len(emails))
	if len(emails) == 0 {
		return active, nil
	}
	db := database.GetDB().WithContext(ctx)
	nonXrayProtocols := []model.Protocol{model.MTProto, model.AmneziaWG, model.TUIC, model.WireGuard}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []struct {
			Email          string         `gorm:"column:email"`
			Protocol       model.Protocol `gorm:"column:protocol"`
			StreamSettings string         `gorm:"column:stream_settings"`
		}
		if err := db.Table("clients").
			Select("clients.email, inbounds.protocol, inbounds.stream_settings").
			Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("clients.email IN ? AND clients.enable = ?", batch, true).
			Where("inbounds.enable = ? AND inbounds.node_id IS NULL AND inbounds.protocol NOT IN ?", true, nonXrayProtocols).
			Where("NOT EXISTS (SELECT 1 FROM client_traffics ct WHERE ct.email = clients.email AND ct.enable = ?)", false).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Protocol == model.Shadowsocks && validateShadowsocksReality(&model.Inbound{
				Protocol:       row.Protocol,
				StreamSettings: row.StreamSettings,
			}) != nil {
				continue
			}
			active[row.Email] = struct{}{}
		}
	}
	return active, nil
}

func normalizeDepletionEmails(emails []string) []string {
	if len(emails) == 0 {
		return nil
	}
	out := make([]string, 0, len(emails))
	for _, email := range emails {
		if strings.TrimSpace(email) == "" {
			continue
		}
		out = append(out, email)
	}
	return out
}
