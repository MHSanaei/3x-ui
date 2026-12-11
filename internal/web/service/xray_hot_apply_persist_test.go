package service

import (
	"context"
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

// A repair failure returns through the deferred rejection branch, which never
// clears the held-back reason; the unchanged-config early return must clear it.
func TestUnchangedConfigRepairFailureOnEarlyReturnClearsHeldBack(t *testing.T) {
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
	xrayState.holdBack("stale apply failure: address already in use")
	gate := tuic.ManagedRelayGate(64001)
	gate.Invalidate(0)
	t.Cleanup(func() { gate.Invalidate(0) })

	lock.Lock()
	err := (&XrayService{}).restartXrayFromLocked(false, XrayOriginConfigChange, "", false, 0, config)
	lock.Unlock()
	if err == nil || err.Error() != "invalid Xray API port: 0" {
		t.Fatalf("early-return repair error = %v, want the API failure returned, not swallowed", err)
	}
	if reason := (&XrayService{}).GetHeldBackConfig(); reason != "" {
		t.Fatalf("held-back reason %q survived a repair failure on the unchanged-config early return", reason)
	}
}

func (s *XrayService) tryHotApply(process *xray.Process, cfg *xray.Config) (bool, error) {
	outcome, err := s.applyHotConfig(process, cfg, new(hotApplyFailure))
	return outcome == hotApplied, err
}
