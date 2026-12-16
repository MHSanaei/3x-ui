package service

import "github.com/mhsanaei/3x-ui/v3/internal/xray"

// SetXrayProcessForTest installs p as the running process and returns the restore func,
// so tests in other packages can observe online state. Never call it in production.
func SetXrayProcessForTest(p *xray.Process) (restore func()) {
	previousProcess, previousResult := xrayState.snapshot()
	previousRecovery := xrayState.pendingRecovery()
	previousHeldBack := xrayState.snapshotHeldBack()
	xrayState.mu.Lock()
	previousRejection, previousUnconfirmed := xrayState.rejection, xrayState.unconfirmed
	xrayState.rejection = nil
	xrayState.mu.Unlock()
	xrayState.replace(p)
	return func() {
		xrayState.mu.Lock()
		xrayState.process = previousProcess
		xrayState.result = previousResult
		xrayState.recovery = previousRecovery
		xrayState.rejection = previousRejection
		xrayState.unconfirmed = previousUnconfirmed
		xrayState.mu.Unlock()
		xrayState.restoreHeldBack(previousHeldBack)
	}
}

// SetHeldBackTuicCauseForTest records a TUIC held-back cause for status
// observations and returns the restore func. Never call it in production.
func SetHeldBackTuicCauseForTest(reason string) (restore func()) {
	previous := xrayState.snapshotHeldBack()
	xrayState.setTuicCause(reason)
	return func() { xrayState.restoreHeldBack(previous) }
}
