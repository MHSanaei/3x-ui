package service

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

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
)

type remoteSessionDrop struct {
	process *xray.Process
	emails  []string
}

func markSessionDropPending() uint64 {
	sessionDropMu.Lock()
	defer sessionDropMu.Unlock()
	gen := sessionDropRequestedGen.Add(1)
	pendingDropProcess.Store(currentXrayProcess())
	pendingXraySessionDrop.Store(true)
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
	for _, plan := range batch.localPlans {
		if plan.action != trafficRemoveUser || !removalLeavesXraySessions(&plan.inbound) {
			continue
		}
		enabled, err := (&SettingService{}).GetRestartXrayOnClientDepleted()
		if err != nil {
			logger.Warning("get restartXrayOnClientDepleted failed:", err)
		} else if enabled {
			markSessionDropPending()
		}
		return
	}
}

// ApplyPendingDepletionRestart drops sessions for a committed local depletion batch.
func (s *XrayService) ApplyPendingDepletionRestart() {
	ok, targetGen := consumePendingSessionDrop()
	if !ok || !s.IsXrayRunning() {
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
	return s.dropDepletedSessions(emails, false)
}

var errDepletionDesiredStatePending = errors.New("depletion cutoff is waiting for disabled credentials")

func (s *XrayService) dropDepletedSessions(emails []string, requireInactive bool) error {
	normalized := normalizeDepletionEmails(emails)
	if requireInactive && len(normalized) != len(emails) {
		return errors.New("invalid depletion cutoff email")
	}
	if !isManuallyStopped.Load() && s.IsXrayRunning() {
		if _, _, err := s.inboundService.AddTraffic(nil, nil); err != nil {
			if requireInactive {
				return err
			}
			logger.Warning("traffic maintenance before Xray depletion drop failed:", err)
		}
	}
	lock.Lock()
	defer lock.Unlock()
	previous := currentXrayProcess()
	if previous == nil || !previous.IsRunning() {
		return nil
	}
	var err error
	if isManuallyStopped.Load() {
		if exited, stopErr := s.stopAndCheckCoreExit(previous); !exited {
			err = stopErr
		}
	} else {
		err = s.dropDepletedSessionsLocked(previous, normalized, requireInactive)
	}
	if err == nil || errors.Is(err, errDepletionDesiredStatePending) {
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
		err = s.dropDepletedSessionsLocked(pending.process, pending.emails, false)
	}
	if err != nil {
		pendingRemoteSessionDrop.Store(pending)
		logger.Error("retry remote Xray session drop failed:", err)
	}
}

func (s *XrayService) dropDepletedSessionsLocked(previous *xray.Process, emails []string, requireInactive bool) error {
	oldPID, _ := previous.LifecycleState()
	if !requireInactive && len(emails) > 0 && !previous.HasServedInactiveEmail(nil, emails) {
		logger.Infof("xray lifecycle event=coalesced origin=%s reason=already_covered old_pid=%d emails=%d",
			XrayOriginClientDepletion, oldPID, len(emails))
		return nil
	}
	preDropGen := sessionDropRequestedGen.Load()
	cfg, err := s.GetXrayConfig()
	if err != nil {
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
	if err := s.restartXrayFromLocked(false, XrayOriginClientDepletion, "", true, preDropGen, cfg); err != nil {
		return err
	}
	return remaining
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
