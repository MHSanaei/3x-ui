package service

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A failed full restart holds the config back exactly when the old core keeps
// serving a stale one; the nodes table must never claim a false apply failure.
func TestFullRestartStopFailureHoldsBackConfig(t *testing.T) {
	_, previous := setupDepletionCoreFixture(t, "restart-stop@test")
	xrayState.mu.RLock()
	previousHeldBack, previousRuntime := xrayState.heldBack, xrayState.heldBackRuntime
	xrayState.mu.RUnlock()
	t.Cleanup(func() {
		xrayState.mu.Lock()
		xrayState.heldBack, xrayState.heldBackRuntime = previousHeldBack, previousRuntime
		xrayState.mu.Unlock()
	})

	// A log change has no reload API, so applying it must take the full restart path.
	settings := SettingService{}
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var cfg xray.Config
	if err := json.Unmarshal([]byte(template), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.LogConfig = json_util.RawMessage(`{"loglevel":"debug","access":"held-back-regression"}`)
	if err := settings.saveSetting("xrayTemplateConfig", string(mustJSON(t, cfg))); err != nil {
		t.Fatal(err)
	}
	fresh, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if previous.GetConfig().Equals(fresh) {
		t.Fatal("setup: the template log change did not change the generated config")
	}

	stopErr := errors.New("stop timed out")
	svc := &XrayService{stopCore: func(*xray.Process) error { return stopErr }}

	t.Run("restart applying config holds the previous config back", func(t *testing.T) {
		xrayState.holdBack("")
		if err := svc.RestartXrayFrom(false, XrayOriginConfigChange); !errors.Is(err, stopErr) {
			t.Fatalf("RestartXrayFrom = %v, want the stop failure", err)
		}
		if XrayProcess() != previous || !previous.IsRunning() {
			t.Fatal("the failed restart must leave the previous core serving")
		}
		const want = "config apply failed: stop timed out"
		if got := (&XrayService{}).GetHeldBackConfig(); got != want {
			t.Fatalf("held-back reason = %q, want %q: a core left serving the old config must not look up to date", got, want)
		}
	})

	t.Run("unchanged-config restart failure does not claim apply failed", func(t *testing.T) {
		// The prior subtest left an unreaped stop behind; clear that bookkeeping
		// so this subtest measures the unchanged-config restart on a clean core.
		xrayState.mu.Lock()
		xrayState.stopUnconfirmed = nil
		xrayState.mu.Unlock()
		xrayState.holdBack("")
		err := svc.restartXrayFromLocked(false, XrayOriginClientDepletion, "", true, 0, previous.GetConfig())
		if !errors.Is(err, stopErr) {
			t.Fatalf("restartXrayFromLocked = %v, want the stop failure", err)
		}
		if XrayProcess() != previous || !previous.IsRunning() {
			t.Fatal("the failed restart must leave the previous core serving")
		}
		if got := (&XrayService{}).GetHeldBackConfig(); got != "" {
			t.Fatalf("held-back reason = %q after a failed unchanged-config restart: the core serves the current config, so nothing is held back", got)
		}
	})

	t.Run("failed manual stop keeps the config status clean", func(t *testing.T) {
		xrayState.holdBack("")
		if err := svc.StopXray(); !errors.Is(err, stopErr) {
			t.Fatalf("StopXray = %v, want the stop failure", err)
		}
		if got := (&XrayService{}).GetHeldBackConfig(); got != "" {
			t.Fatalf("held-back reason = %q after a plain stop request: the core serves the current config", got)
		}
	})
}
