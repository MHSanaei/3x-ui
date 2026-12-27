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

// IsolateXrayLifecycleForTest resets Xray lifecycle globals for cross-package tests
// and returns a restore callback. Never call it in production.
func IsolateXrayLifecycleForTest() (restore func()) {
	prevPending := pendingXrayRestart.Swap(nil)
	prevReconcile := isNeedXrayReconcile.Swap(false)
	prevStopped := isManuallyStopped.Swap(false)
	prevLastSeq := xrayLastCompletedSeq.Swap(0)
	prevApplySeq := xrayApplySeq.Swap(0)
	prevProcess, prevResult := xrayState.snapshot()
	prevHeldBack := xrayState.snapshotHeldBack()
	prevRecovery := xrayState.pendingRecovery()
	xrayState.mu.Lock()
	prevRejection := xrayState.rejection
	prevUnconfirmed := xrayState.unconfirmed
	prevOwnership := xrayState.ownershipUnverified
	prevStopUnconfirmed := xrayState.stopUnconfirmed
	prevLaunching := xrayState.launching
	xrayState.rejection = nil
	xrayState.unconfirmed = false
	xrayState.ownershipUnverified = false
	xrayState.stopUnconfirmed = nil
	xrayState.launching = nil
	xrayState.mu.Unlock()
	xrayState.replace(nil)
	xrayState.restoreHeldBack(heldBackState{})
	xrayState.setPendingRecovery(nil)
	return func() {
		if p := currentXrayProcess(); p != nil && p != prevProcess {
			_ = p.Stop()
		}
		pendingXrayRestart.Store(prevPending)
		isNeedXrayReconcile.Store(prevReconcile)
		isManuallyStopped.Store(prevStopped)
		xrayLastCompletedSeq.Store(prevLastSeq)
		xrayApplySeq.Store(prevApplySeq)
		xrayState.mu.Lock()
		xrayState.process = prevProcess
		xrayState.result = prevResult
		xrayState.recovery = prevRecovery
		xrayState.rejection = prevRejection
		xrayState.unconfirmed = prevUnconfirmed
		xrayState.ownershipUnverified = prevOwnership
		xrayState.stopUnconfirmed = prevStopUnconfirmed
		xrayState.launching = prevLaunching
		xrayState.mu.Unlock()
		xrayState.restoreHeldBack(prevHeldBack)
		nodePushReceipt.Range(func(key, _ any) bool {
			nodePushReceipt.Delete(key)
			return true
		})
	}
}
