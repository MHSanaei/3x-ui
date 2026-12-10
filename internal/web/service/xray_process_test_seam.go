package service

import (
	"context"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// SetXrayProcessForTest installs p as the running process and returns the restore func,
// so tests in other packages can observe online state. Never call it in production.
func SetXrayProcessForTest(p *xray.Process) (restore func()) {
	previousProcess, previousResult := xrayState.snapshot()
	previousRecovery := xrayState.pendingRecovery()
	xrayState.mu.Lock()
	previousRejection, previousUnconfirmed, previousHeldBack := xrayState.rejection, xrayState.unconfirmed, xrayState.heldBack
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
		xrayState.heldBack = previousHeldBack
		xrayState.mu.Unlock()
	}
}

// SetXrayReadinessForTest replaces the control API probe for a cross-package
// fixture whose stand-in core serves no real API. Never call it in production.
func SetXrayReadinessForTest(check func(context.Context, *xray.Process) error) (restore func()) {
	previous := xrayReadiness
	if check != nil {
		xrayReadiness = check
	}
	return func() { xrayReadiness = previous }
}
