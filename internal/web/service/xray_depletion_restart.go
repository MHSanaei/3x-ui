package service

import (
	"sync/atomic"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// pendingXraySessionDrop asks the next tick to replace the core: the API removed a client's
// credential, and only a new process ends the sessions that client still has open.
var (
	pendingXraySessionDrop  atomic.Bool
	sessionDropRequestedGen atomic.Uint64
	sessionDropCoveredGen   atomic.Uint64
)

func markSessionDropPending() {
	sessionDropRequestedGen.Add(1)
	pendingXraySessionDrop.Store(true)
}

// markSessionDropCovered advances coverage to preRestartGen captured before config load.
func markSessionDropCovered(preRestartGen uint64) {
	for {
		covered := sessionDropCoveredGen.Load()
		if preRestartGen <= covered {
			break
		}
		if sessionDropCoveredGen.CompareAndSwap(covered, preRestartGen) {
			break
		}
	}
	if sessionDropRequestedGen.Load() <= sessionDropCoveredGen.Load() {
		pendingXraySessionDrop.Store(false)
	}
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
	if !pendingXraySessionDrop.Swap(false) || !s.IsXrayRunning() {
		return
	}
	if err := s.restartXrayFrom(false, XrayOriginClientDepletion, "", true); err != nil {
		logger.Error("restart xray after client depletion failed:", err)
		markSessionDropPending()
	}
}

// DropDepletedSessions replaces the running core only when it still served a now-disabled email.
func (s *XrayService) DropDepletedSessions(emails []string) error {
	if isManuallyStopped.Load() || !s.IsXrayRunning() {
		return nil
	}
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
	if len(emails) > 0 {
		oldPID, _ := previous.LifecycleState()
		if !previous.HasServedAnyEmail(emails) {
			logger.Infof("xray lifecycle event=coalesced origin=%s reason=already_covered old_pid=%d emails=%d",
				XrayOriginClientDepletion, oldPID, len(emails))
			return nil
		}
		cfg, err := s.GetXrayConfig()
		if err != nil {
			return err
		}
		if !anyEmailNeedsSessionDrop(previous, cfg, emails) {
			logger.Infof("xray lifecycle event=coalesced origin=%s reason=client_active old_pid=%d emails=%d",
				XrayOriginClientDepletion, oldPID, len(emails))
			return nil
		}
		preConfig = cfg
	}
	return s.restartXrayFromLocked(false, XrayOriginClientDepletion, "", true, preDropGen, preConfig)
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
