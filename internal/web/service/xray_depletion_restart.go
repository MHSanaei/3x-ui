package service

import (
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
	sessionDropRequestedGen atomic.Uint64
	sessionDropCoveredGen   atomic.Uint64
)

func markSessionDropPending() uint64 {
	sessionDropMu.Lock()
	defer sessionDropMu.Unlock()
	gen := sessionDropRequestedGen.Add(1)
	pendingXraySessionDrop.Store(true)
	return gen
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

// DropDepletedSessions replaces the running core only when it still served a now-disabled email.
// When emails is empty (or contains no non-blank entries), it unconditionally replaces a running
// core so callers without a complete email list preserve session cutoff.
func (s *XrayService) DropDepletedSessions(emails []string) error {
	if isManuallyStopped.Load() || !s.IsXrayRunning() {
		return nil
	}
	normalized := normalizeDepletionEmails(emails)
	if _, _, err := s.inboundService.AddTraffic(nil, nil); err != nil {
		logger.Warning("traffic maintenance before Xray depletion drop failed:", err)
	}
	lock.Lock()
	defer lock.Unlock()
	if isManuallyStopped.Load() {
		return nil
	}
	previous := currentXrayProcess()
	if previous == nil || !previous.IsRunning() {
		return nil
	}
	preDropGen := sessionDropRequestedGen.Load()
	var preConfig *xray.Config
	if len(normalized) > 0 {
		oldPID, _ := previous.LifecycleState()
		if !previous.HasServedAnyEmail(normalized) {
			logger.Infof("xray lifecycle event=coalesced origin=%s reason=already_covered old_pid=%d emails=%d",
				XrayOriginClientDepletion, oldPID, len(normalized))
			return nil
		}
		cfg, err := s.GetXrayConfig()
		if err != nil {
			return err
		}
		if !anyEmailNeedsSessionDrop(previous, cfg, normalized) {
			logger.Infof("xray lifecycle event=coalesced origin=%s reason=client_active old_pid=%d emails=%d",
				XrayOriginClientDepletion, oldPID, len(normalized))
			return nil
		}
		preConfig = cfg
	}
	return s.restartXrayFromLocked(false, XrayOriginClientDepletion, "", true, preDropGen, preConfig)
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

func anyEmailNeedsSessionDrop(previous *xray.Process, desired *xray.Config, emails []string) bool {
	active := xray.ClientEmails(desired)
	for _, email := range emails {
		if email == "" {
			continue
		}
		if _, stillEnabled := active[email]; stillEnabled {
			continue
		}
		if previous.HasServedAnyEmail([]string{email}) {
			return true
		}
	}
	return false
}
