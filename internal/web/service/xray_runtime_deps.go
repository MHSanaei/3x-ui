package service

import (
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// LocalRuntimeDeps bridges the local runtime to the core this service owns.
func (s *XrayService) LocalRuntimeDeps() runtime.LocalDeps {
	return runtime.LocalDeps{
		APIPort:          s.GetXrayAPIPort,
		SetNeedRestart:   s.SetToNeedRestart,
		RequestReconcile: s.SetToNeedReconcile,
		InboundApplied: func(inbound *xray.InboundConfig) {
			if process := currentXrayProcess(); process != nil {
				process.PutInbound(inbound)
			}
		},
		InboundRemoved: func(tag string) {
			if process := currentXrayProcess(); process != nil {
				process.DropInbound(tag)
			}
		},
		InboundMayHaveBeenAdded: func(inbound *xray.InboundConfig) {
			currentXrayProcess().RecordServedInbound(inbound)
		},
		UserMutationProcess: XrayCredentialEndpoint,
		CredentialMutated:   s.requestCheckpointRefresh,
	}
}

// XrayCredentialEndpoint resolves the process that may receive a mutation on
// port. A recovery child is observable from launch, before it is published.
func XrayCredentialEndpoint(port int) *xray.Process {
	if port <= 0 {
		return nil
	}
	xrayState.mu.RLock()
	process, launching := xrayState.process, xrayState.launching
	xrayState.mu.RUnlock()
	if launching != nil && launching.GetAPIPort() == port {
		return launching
	}
	if process != nil && process.GetAPIPort() == port {
		return process
	}
	return nil
}
