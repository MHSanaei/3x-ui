package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// The empty-diff branch of tryHotApply makes no gRPC call, so it can prove the
// hot-apply path refreshes config.json without a running core.
func TestTryHotApplyWritesConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	routing := json_util.RawMessage(`{"rules":[]}`)
	process := xray.NewTestProcess(&xray.Config{RouterConfig: routing}, path)

	if applied, err := (&XrayService{}).tryHotApply(process, &xray.Config{RouterConfig: routing}); err != nil || !applied {
		t.Fatal("tryHotApply = false, want true for an unchanged config")
	}
	if data, err := os.ReadFile(path); err != nil || len(data) == 0 {
		t.Fatalf("config.json not written after hot apply (err %v)", err)
	}
}

// A held-back reason describes the running core, so a later apply that succeeds
// without replacing the process must not leave the old failure on the status page.
func TestTryHotApplyClearsHeldBackReason(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	routing := json_util.RawMessage(`{"rules":[]}`)
	process := xray.NewTestProcess(&xray.Config{RouterConfig: routing}, path)

	t.Cleanup(SetXrayProcessForTest(process))
	xrayState.holdBack("config refused: address already in use")

	if applied, err := (&XrayService{}).tryHotApply(process, &xray.Config{RouterConfig: routing}); err != nil || !applied {
		t.Fatalf("tryHotApply = %t, %v; want an unchanged config applied", applied, err)
	}
	if reason := xrayState.heldBackReason(); reason != "" {
		t.Fatalf("held-back reason %q survived a successful hot apply", reason)
	}
}

func TestTuicChangeWithoutAPIDoesNotFallBackToCoreRestart(t *testing.T) {
	wasPending := isNeedXrayReconcile.Swap(false)
	t.Cleanup(func() { isNeedXrayReconcile.Store(wasPending) })
	previous := &xray.Config{InboundConfigs: []xray.InboundConfig{{
		Tag: "tuic-test", Listen: json_util.RawMessage(`"127.0.0.1"`), Port: 64001,
		Protocol: "socks", TuicRelay: true,
		Settings: json_util.RawMessage(`{"auth":"password","udp":true,"accounts":[{"user":"old@test","pass":"secret"}]}`),
	}}}
	next := &xray.Config{InboundConfigs: append([]xray.InboundConfig(nil), previous.InboundConfigs...)}
	next.InboundConfigs[0].Settings = json_util.RawMessage(`{"auth":"password","udp":true,"accounts":[{"user":"new@test","pass":"secret"}]}`)
	process := xray.NewTestProcess(previous, filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(SetXrayProcessForTest(process))
	applied, err := (&XrayService{}).tryHotApply(process, next)
	if applied || err == nil || err.Error() != "TUIC relay update requires the Xray HandlerService API" {
		t.Fatalf("missing API must defer TUIC changes, not fall back to restarting the core: applied=%t err=%v", applied, err)
	}
	if !process.GetConfig().Equals(previous) {
		t.Fatal("failed relay update advanced the running config snapshot")
	}
	reason := (&XrayService{}).GetHeldBackConfig()
	if !strings.Contains(reason, "config apply failed") || !strings.Contains(reason, err.Error()) {
		t.Fatalf("failed hot apply is invisible in status: %q", reason)
	}
	if !isNeedXrayReconcile.Load() {
		t.Fatal("direct reconciliation failure did not schedule a retry")
	}
	// An unchanged config is the no-op success a later retry reaches; mark the
	// relay ready first so repairing it does not require the absent API.
	relay := &previous.InboundConfigs[0]
	gate := tuic.ManagedRelayGate(relay.Port)
	update, gateErr := gate.BeginUpdate(context.Background())
	if gateErr != nil {
		t.Fatalf("begin TUIC relay update: %v", gateErr)
	}
	finishTuicRelayUpdate(update, relay)
	t.Cleanup(func() { gate.Invalidate(relay.TuicInboundID) })
	if applied, err := (&XrayService{}).tryHotApply(process, previous); err != nil || !applied {
		t.Fatalf("no-op reapply = %t, %v; want the held-back status cleared by success", applied, err)
	}
	if reason := xrayState.heldBackReason(); reason != "" {
		t.Fatalf("held-back reason %q survived a successful apply", reason)
	}
}

// A repair failure on the config the core already runs schedules a retry but
// must not claim that a configuration apply failed.
func TestUnchangedConfigRepairFailureDoesNotHoldBack(t *testing.T) {
	wasPending := isNeedXrayReconcile.Swap(false)
	t.Cleanup(func() { isNeedXrayReconcile.Store(wasPending) })
	config := &xray.Config{InboundConfigs: []xray.InboundConfig{{
		Tag: "tuic-repair", Listen: json_util.RawMessage(`"127.0.0.1"`), Port: 64001,
		Protocol: "socks", TuicRelay: true,
		Settings: json_util.RawMessage(`{"auth":"password","udp":true,"accounts":[{"user":"old@test","pass":"secret"}]}`),
	}}}
	process := xray.NewTestProcess(config, filepath.Join(t.TempDir(), "config.json"))
	gate := tuic.ManagedRelayGate(64001)
	gate.Invalidate(0)
	t.Cleanup(func() { gate.Invalidate(0) })
	t.Cleanup(SetXrayProcessForTest(process))

	applied, err := (&XrayService{}).tryHotApply(process, config)
	if applied || err == nil || !strings.Contains(err.Error(), "invalid Xray API port") {
		t.Fatalf("repair on the active config = %t, %v; want a retryable API failure", applied, err)
	}
	if reason := (&XrayService{}).GetHeldBackConfig(); reason != "" {
		t.Fatalf("repair failure on the active config held status back: %q", reason)
	}
	if !isNeedXrayReconcile.Load() {
		t.Fatal("repair failure did not schedule a retry")
	}
}

// A repair failure on the active config keeps a runtime report, while a stale
// mismatch report must go once the snapshots match.
func TestUnchangedConfigEarlyReturnHeldBackByReportKind(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	wasPending := isNeedXrayReconcile.Swap(false)
	stopped := isManuallyStopped.Swap(false)
	depletion := pendingXraySessionDrop.Swap(false)
	t.Cleanup(func() {
		isNeedXrayReconcile.Store(wasPending)
		isManuallyStopped.Store(stopped)
		pendingXraySessionDrop.Store(depletion)
	})

	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.11.9", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	// No "api" inbound keeps the process API port at 0, so relay repair fails
	// exactly as TestUnchangedConfigRepairFailureDoesNotHoldBack forces it.
	config := &xray.Config{InboundConfigs: []xray.InboundConfig{{
		Tag: "tuic-early-return", Listen: json_util.RawMessage(`"127.0.0.1"`), Port: 64001,
		Protocol: "socks", TuicRelay: true,
		Settings: json_util.RawMessage(`{"auth":"password","udp":true,"accounts":[{"user":"old@test","pass":"secret"}]}`),
	}}}
	process := xray.NewTestProcess(config, filepath.Join(t.TempDir(), "config.json"))
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Stop() })
	t.Cleanup(SetXrayProcessForTest(process))
	gate := tuic.ManagedRelayGate(64001)
	gate.Invalidate(0)
	t.Cleanup(func() { gate.Invalidate(0) })
	relay := &config.InboundConfigs[0]

	restart := func() error {
		lock.Lock()
		defer lock.Unlock()
		return (&XrayService{}).restartXrayFromLocked(false, XrayOriginConfigChange, "", false, 0, config)
	}
	markReady := func(t *testing.T) {
		t.Helper()
		update, gateErr := gate.BeginUpdate(context.Background())
		if gateErr != nil {
			t.Fatalf("begin TUIC relay update: %v", gateErr)
		}
		finishTuicRelayUpdate(update, relay)
	}
	wantRepairErr := func(t *testing.T, err error) {
		t.Helper()
		if err == nil || err.Error() != "invalid Xray API port: 0" {
			t.Fatalf("early-return repair error = %v, want the API failure returned, not swallowed", err)
		}
	}

	t.Run("stale_report_cleared_when_repair_fails", func(t *testing.T) {
		resetXrayAdmissionGlobals(t)
		gate.Invalidate(0)
		xrayState.holdBack("stale apply failure: address already in use")
		wantRepairErr(t, restart())
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != "" {
			t.Fatalf("stale held-back reason %q survived matching snapshots with a failed repair", reason)
		}
	})

	t.Run("runtime_report_retained_when_repair_fails", func(t *testing.T) {
		resetXrayAdmissionGlobals(t)
		gate.Invalidate(0)
		const want = "Xray started, but a TUIC relay is not ready"
		xrayState.holdBackRuntime(want)
		wantRepairErr(t, restart())
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != want {
			t.Fatalf("runtime held-back reason = %q, want %q retained across a failed repair", reason, want)
		}
	})

	t.Run("runtime_report_cleared_when_repair_succeeds", func(t *testing.T) {
		resetXrayAdmissionGlobals(t)
		markReady(t)
		xrayState.holdBackRuntime("Xray started, but a TUIC relay is not ready")
		if err := restart(); err != nil {
			t.Fatalf("early-return repair = %v, want success once the relay is ready", err)
		}
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != "" {
			t.Fatalf("runtime held-back reason %q survived a confirmed repair", reason)
		}
	})

	t.Run("ownership_report_survives_successful_repair", func(t *testing.T) {
		resetXrayAdmissionGlobals(t)
		markReady(t)
		xrayState.mu.Lock()
		xrayState.ownershipUnverified = true
		xrayState.mu.Unlock()
		t.Cleanup(func() {
			xrayState.mu.Lock()
			xrayState.ownershipUnverified = false
			xrayState.mu.Unlock()
		})
		const want = "Xray started, but OS socket ownership verification is unavailable"
		xrayState.holdBackRuntime(want)
		if err := restart(); err != nil {
			t.Fatalf("early-return repair = %v, want success once the relay is ready", err)
		}
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != want {
			t.Fatalf("held-back reason = %q, want ownership report %q retained despite matching snapshots", reason, want)
		}
	})
}

// The empty-diff hot path must keep a runtime relay report across a failed
// repair and drop it only once a repair confirms the relay ready.
func TestUnchangedConfigRepairFailureRetainsRuntimeHeldBack(t *testing.T) {
	wasPending := isNeedXrayReconcile.Swap(false)
	t.Cleanup(func() { isNeedXrayReconcile.Store(wasPending) })
	config := &xray.Config{InboundConfigs: []xray.InboundConfig{{
		Tag: "tuic-repair-runtime", Listen: json_util.RawMessage(`"127.0.0.1"`), Port: 64001,
		Protocol: "socks", TuicRelay: true,
		Settings: json_util.RawMessage(`{"auth":"password","udp":true,"accounts":[{"user":"old@test","pass":"secret"}]}`),
	}}}
	process := xray.NewTestProcess(config, filepath.Join(t.TempDir(), "config.json"))
	gate := tuic.ManagedRelayGate(64001)
	gate.Invalidate(0)
	t.Cleanup(func() { gate.Invalidate(0) })
	t.Cleanup(SetXrayProcessForTest(process))

	const want = "Xray started, but a TUIC relay is not ready"
	xrayState.holdBackRuntime(want)
	applied, err := (&XrayService{}).tryHotApply(process, config)
	if applied || err == nil || !strings.Contains(err.Error(), "invalid Xray API port") {
		t.Fatalf("repair on the active config = %t, %v; want a retryable API failure", applied, err)
	}
	if reason := (&XrayService{}).GetHeldBackConfig(); reason != want {
		t.Fatalf("held-back reason = %q, want runtime report %q retained", reason, want)
	}

	relay := &config.InboundConfigs[0]
	update, gateErr := gate.BeginUpdate(context.Background())
	if gateErr != nil {
		t.Fatalf("begin TUIC relay update: %v", gateErr)
	}
	finishTuicRelayUpdate(update, relay)
	if applied, err := (&XrayService{}).tryHotApply(process, config); err != nil || !applied {
		t.Fatalf("repair after relay ready = %t, %v; want applied", applied, err)
	}
	if reason := (&XrayService{}).GetHeldBackConfig(); reason != "" {
		t.Fatalf("runtime held-back reason %q survived a confirmed repair", reason)
	}
}

// Snapshot equality alone must not read as applied: a post-snapshot relay step
// failure is a runtime report, an inactive snapshot is a stale apply failure.
func TestRecordHotApplyResultHeldBackReports(t *testing.T) {
	wasPending := isNeedXrayReconcile.Swap(false)
	t.Cleanup(func() { isNeedXrayReconcile.Store(wasPending) })
	xrayState.mu.RLock()
	previousHeldBack, previousRuntime := xrayState.heldBack, xrayState.heldBackRuntime
	xrayState.mu.RUnlock()
	t.Cleanup(func() {
		xrayState.mu.Lock()
		xrayState.heldBack, xrayState.heldBackRuntime = previousHeldBack, previousRuntime
		xrayState.mu.Unlock()
	})
	svc := &XrayService{}
	desired := &xray.Config{RouterConfig: json_util.RawMessage(`{"rules":[]}`)}
	stale := &xray.Config{RouterConfig: json_util.RawMessage(`{"rules":[{"type":"field","outboundTag":"direct"}]}`)}
	newProcess := func(t *testing.T, cfg *xray.Config) *xray.Process {
		t.Helper()
		return xray.NewTestProcess(cfg, filepath.Join(t.TempDir(), "config.json"))
	}

	t.Run("snapshot_updated_then_relay_step_fails_reports_runtime", func(t *testing.T) {
		xrayState.holdBack("")
		relayErr := errors.New("relay staging failed")
		svc.recordHotApplyResult(newProcess(t, desired), desired, &hotApplyFailure{step: "reconcile_tuic", err: relayErr}, hotFailed, relayErr)
		const want = "Xray config applied, but a TUIC relay is not ready"
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != want {
			t.Fatalf("held-back reason = %q, want runtime report %q", reason, want)
		}
		xrayState.mu.RLock()
		runtimeReport := xrayState.heldBackRuntime
		xrayState.mu.RUnlock()
		if !runtimeReport {
			t.Fatal("post-snapshot relay failure was not classified as a runtime report")
		}
	})

	t.Run("inactive_desired_config_reports_apply_failed", func(t *testing.T) {
		xrayState.holdBack("")
		applyErr := errors.New("apply exploded")
		svc.recordHotApplyResult(newProcess(t, stale), desired, &hotApplyFailure{step: "prepare_outbound", err: applyErr}, hotFailed, applyErr)
		const want = "config apply failed: apply exploded"
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != want {
			t.Fatalf("held-back reason = %q, want %q", reason, want)
		}
	})

	t.Run("active_config_repair_failure_keeps_runtime_report", func(t *testing.T) {
		const want = "Xray started, but a TUIC relay is not ready"
		xrayState.holdBackRuntime(want)
		repairErr := errors.New("invalid Xray API port: 0")
		svc.recordHotApplyResult(newProcess(t, desired), desired, &hotApplyFailure{step: "repair_tuic_relays", err: repairErr}, hotFailed, repairErr)
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != want {
			t.Fatalf("held-back reason = %q, want runtime report %q retained", reason, want)
		}
	})

	t.Run("confirmed_apply_clears_report", func(t *testing.T) {
		xrayState.holdBack("config refused: address already in use")
		svc.recordHotApplyResult(newProcess(t, desired), desired, new(hotApplyFailure), hotApplied, nil)
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != "" {
			t.Fatalf("held-back reason %q survived a confirmed hot apply", reason)
		}
	})
}

func (s *XrayService) tryHotApply(process *xray.Process, cfg *xray.Config) (bool, error) {
	outcome, err := s.applyHotConfig(process, cfg, new(hotApplyFailure))
	return outcome == hotApplied, err
}
