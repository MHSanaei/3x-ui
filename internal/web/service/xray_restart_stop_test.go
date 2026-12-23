package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// unconfirmedStopText is what an unconfirmed stop must report: no config claim.
const unconfirmedStopText = "Xray process has not exited after the stop request"

// A failed full restart holds the config back exactly when the old core keeps
// serving a stale one; the nodes table must never claim a false apply failure.
func TestFullRestartStopFailureHoldsBackConfig(t *testing.T) {
	_, previous := setupDepletionCoreFixture(t, "restart-stop@test")
	previousHeldBack := xrayState.snapshotHeldBack()
	t.Cleanup(func() { xrayState.restoreHeldBack(previousHeldBack) })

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
		xrayState.setMismatchCause("")
		if err := svc.RestartXrayFrom(false, XrayOriginConfigChange); !errors.Is(err, stopErr) {
			t.Fatalf("RestartXrayFrom = %v, want the stop failure", err)
		}
		if XrayProcess() != previous || !previous.IsRunning() {
			t.Fatal("the failed restart must leave the previous core serving")
		}
		const want = "config apply failed: stop timed out; " + unconfirmedStopText
		if got := (&XrayService{}).GetHeldBackConfig(); got != want {
			t.Fatalf("held-back reason = %q, want %q: a core left serving the old config must not look up to date", got, want)
		}
	})

	t.Run("unchanged-config restart failure does not claim apply failed", func(t *testing.T) {
		// The prior subtest left an unreaped stop behind; clear that bookkeeping
		// so this subtest measures the unchanged-config restart on a clean core.
		xrayState.mu.Lock()
		xrayState.stopUnconfirmed = nil
		xrayState.causes.unreaped = ""
		xrayState.mu.Unlock()
		// The running snapshot is the desired config, so a seeded mismatch is
		// refuted even by a failed stop.
		xrayState.setMismatchCause("config refused: address already in use")
		err := svc.restartXrayFromLocked(false, XrayOriginClientDepletion, "", true, 0, previous.GetConfig())
		if !errors.Is(err, stopErr) {
			t.Fatalf("restartXrayFromLocked = %v, want the stop failure", err)
		}
		if XrayProcess() != previous || !previous.IsRunning() {
			t.Fatal("the failed restart must leave the previous core serving")
		}
		if got := (&XrayService{}).GetHeldBackConfig(); got != unconfirmedStopText {
			t.Fatalf("held-back reason = %q after a failed unchanged-config restart, want only the unconfirmed stop %q", got, unconfirmedStopText)
		}
	})

	t.Run("failed manual stop reports the unconfirmed stop", func(t *testing.T) {
		xrayState.setMismatchCause("")
		if err := svc.StopXray(); !errors.Is(err, stopErr) {
			t.Fatalf("StopXray = %v, want the stop failure", err)
		}
		if got := (&XrayService{}).GetHeldBackConfig(); got != unconfirmedStopText {
			t.Fatalf("held-back reason = %q after a plain stop request, want the unconfirmed stop %q", got, unconfirmedStopText)
		}
	})
}

// A failed full restart leaves the old core serving; the status contract must
// still carry its held-back cause to the persisted node row.
func TestFailedRestartStatusReportsHeldBackCause(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	_, previous := setupDepletionCoreFixture(t, "status-held-back@test")
	previousHeldBack := xrayState.snapshotHeldBack()
	t.Cleanup(func() { xrayState.restoreHeldBack(previousHeldBack) })

	settings := SettingService{}
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var cfg xray.Config
	if err := json.Unmarshal([]byte(template), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.LogConfig = json_util.RawMessage(`{"loglevel":"debug","access":"status-held-back"}`)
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

	// A settled IP cache keeps GetStatus from starting a background resolver.
	statusSvc := &ServerService{
		cachedIPv4: "192.0.2.1", cachedIPv6: "N/A",
		nextIPv4Lookup: time.Now().Add(time.Hour), nextIPv6Lookup: time.Now().Add(time.Hour),
	}

	status := statusSvc.GetStatus(nil)
	if status.Xray.State != Running || status.Xray.ErrorMsg != "" {
		t.Fatalf("normally running status = %q/%q, want running with no report", status.Xray.State, status.Xray.ErrorMsg)
	}

	stopErr := errors.New("stop timed out")
	svc := &XrayService{stopCore: func(*xray.Process) error { return stopErr }}
	if err := svc.RestartXrayFrom(false, XrayOriginConfigChange); !errors.Is(err, stopErr) {
		t.Fatalf("RestartXrayFrom = %v, want the stop failure", err)
	}
	if XrayProcess() != previous || !previous.IsRunning() || !xrayState.hasUnreapedStop() {
		t.Fatal("the failed restart must leave the previous core serving as an unreaped stop")
	}

	const want = "config apply failed: stop timed out; " + unconfirmedStopText
	status = statusSvc.GetStatus(nil)
	if status.Xray.State != Running {
		t.Fatalf("status after the failed restart = %q, want %q: the old core still serves", status.Xray.State, Running)
	}
	if status.Xray.ErrorMsg != want {
		t.Fatalf("status report after the failed restart = %q, want %q", status.Xray.ErrorMsg, want)
	}

	// The heartbeat carries that status into the master's persisted node row.
	db := database.GetDB()
	node := &model.Node{Name: "peer", Enable: true, Status: "online", Guid: "peer-guid"}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	sampled, err := (&NodeService{}).GetById(node.Id)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
		Status: "online", Guid: sampled.Guid, LastHeartbeat: time.Now().Unix(),
		XrayState: string(status.Xray.State), XrayError: status.Xray.ErrorMsg,
	})
	if err != nil || !updated {
		t.Fatalf("heartbeat enrollment: updated=%t err=%v", updated, err)
	}
	var row model.Node
	if err := db.Take(&row, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if row.XrayError != want {
		t.Fatalf("persisted node xray_error = %q, want %q", row.XrayError, want)
	}

	// A failed plain stop still leaves the published core running, so it must
	// report Running with the unconfirmed stop, never a healthy empty report.
	xrayState.setMismatchCause("")
	if err := svc.StopXray(); !errors.Is(err, stopErr) {
		t.Fatalf("StopXray = %v, want the stop failure", err)
	}
	if !xrayState.hasUnreapedStop() {
		t.Fatal("manual stop failure did not mark the still-running core unconfirmed")
	}
	status = statusSvc.GetStatus(nil)
	if status.Xray.State != Running || status.Xray.ErrorMsg != unconfirmedStopText {
		t.Fatalf("manual stop failure status = %q/%q, want running with %q", status.Xray.State, status.Xray.ErrorMsg, unconfirmedStopText)
	}
	if strings.Contains(status.Xray.ErrorMsg, "config apply failed") {
		t.Fatalf("manual stop failure claimed a config apply failure: %q", status.Xray.ErrorMsg)
	}

	// A runtime cause rides along with Running instead of replacing it.
	const tuicOnly = "Xray started, but a TUIC relay is not ready"
	xrayState.setTuicCause(tuicOnly)
	status = statusSvc.GetStatus(nil)
	if want := unconfirmedStopText + "; " + tuicOnly; status.Xray.State != Running || status.Xray.ErrorMsg != want {
		t.Fatalf("stop-unconfirmed TUIC status = %q/%q, want running with %q", status.Xray.State, status.Xray.ErrorMsg, want)
	}
	xrayState.setTuicCause("")

	// A truly stopped core keeps the stop branch and its result.
	if exited, err := (&XrayService{}).stopAndCheckCoreExit(previous); !exited || err != nil {
		t.Fatalf("stop core: exited=%t err=%v", exited, err)
	}
	if reason := xrayState.heldBackReason(); reason != "" {
		t.Fatalf("held-back reason = %q after the core exited, want empty", reason)
	}
	xrayState.storeResult(previous, "core exited during the status test")
	status = statusSvc.GetStatus(nil)
	if status.Xray.State != Stop || status.Xray.ErrorMsg != "core exited during the status test" {
		t.Fatalf("stopped core status = %q/%q, want stop with its result", status.Xray.State, status.Xray.ErrorMsg)
	}
}

// A core that is down because its config was refused started no process, so the process
// result is empty; the status used to read "stop" with no reason until the config was fixed.
func TestStatusSaysWhyADownCoreRefusedItsConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	absent := filepath.Join(t.TempDir(), "absent.pem")
	for _, tc := range []struct {
		name    string
		refuse  func(t *testing.T, inbound *model.Inbound) (repair func())
		wantMsg string
	}{
		{
			name: "the core's own config test",
			refuse: func(t *testing.T, _ *model.Inbound) func() {
				replaceFixtureXray(t, fakeXrayCore("26.10.21", false))
				return func() { replaceFixtureXray(t, fakeXrayCore("26.10.21", true)) }
			},
			wantMsg: "config refused: Xray rejected the candidate during its config test",
		},
		{
			name: "a missing TLS certificate",
			refuse: func(t *testing.T, inbound *model.Inbound) func() {
				setStreamSettings(t, inbound, fmt.Sprintf(
					`{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":%q,"keyFile":%q}]}}`, absent, absent))
				return func() { setStreamSettings(t, inbound, `{"network":"tcp"}`) }
			},
			wantMsg: "TLS certificate 1 certificateFile: file is missing on this host",
		},
		{
			name: "a routing rule the core panics on",
			refuse: func(t *testing.T, _ *model.Inbound) func() {
				settings := &SettingService{}
				valid, err := settings.GetXrayConfigTemplate()
				if err != nil {
					t.Fatal(err)
				}
				seedXrayTemplate(t, `{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"rules":[
					{"ruleTag":"ads","attrs":{":path":"*"},"outboundTag":"direct"}]}}`)
				return func() { seedXrayTemplate(t, valid) }
			},
			wantMsg: `config refused: routing rule #1 (ads): attrs ":path"`,
		},
		{
			name: "a template that does not parse",
			refuse: func(t *testing.T, _ *model.Inbound) func() {
				settings := &SettingService{}
				valid, err := settings.GetXrayConfigTemplate()
				if err != nil {
					t.Fatal(err)
				}
				save := func(template string) {
					if err := settings.saveSetting("xrayTemplateConfig", template); err != nil {
						t.Fatal(err)
					}
				}
				save("{ broken")
				return func() { save(valid) }
			},
			wantMsg: "config refused: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbound, previous := setupDepletionCoreFixture(t, "down-core@test")
			if err := previous.Stop(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(SetXrayProcessForTest(nil))
			statusSvc := &ServerService{
				cachedIPv4: "192.0.2.1", cachedIPv6: "N/A",
				nextIPv4Lookup: time.Now().Add(time.Hour), nextIPv6Lookup: time.Now().Add(time.Hour),
			}
			svc := &XrayService{}

			repair := tc.refuse(t, inbound)
			if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
				t.Fatal("setup: the config was not refused")
			}
			if got := statusSvc.GetStatus(nil).Xray; got.State != Error || !strings.Contains(got.ErrorMsg, tc.wantMsg) {
				t.Fatalf("status of the refused core = %q/%q, want %q with %q", got.State, got.ErrorMsg, Error, tc.wantMsg)
			}

			if err := svc.StopXray(); !errors.Is(err, ErrXrayNotRunning) {
				t.Fatalf("StopXray = %v", err)
			}
			if got := statusSvc.GetStatus(nil).Xray; got.State != Stop || got.ErrorMsg != "" {
				t.Fatalf("status after the operator's stop = %q/%q, want a plain stop", got.State, got.ErrorMsg)
			}

			repair()
			if err := svc.RestartXrayFrom(true, XrayOriginManual); err != nil {
				t.Fatalf("restart with the repaired config: %v", err)
			}
			t.Cleanup(func() { _ = currentXrayProcess().Stop() })
			if got := statusSvc.GetStatus(nil).Xray; got.State != Running || got.ErrorMsg != "" {
				t.Fatalf("status after the repair = %q/%q, want running with no report", got.State, got.ErrorMsg)
			}
		})
	}
}

// A candidate that got past the checks and then failed to start replaces an older refusal.
func TestFailedLaunchReplacesAnOlderRefusal(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	previous := xrayState.snapshotHeldBack()
	t.Cleanup(func() { xrayState.restoreHeldBack(previous) })
	t.Cleanup(SetXrayProcessForTest(nil))
	xrayState.setMismatchCause("config refused: port 8443 is in use")
	xrayState.recordFailedLaunch(nil, errors.New("exit status 23"))
	status := (&ServerService{
		cachedIPv4: "192.0.2.1", cachedIPv6: "N/A",
		nextIPv4Lookup: time.Now().Add(time.Hour), nextIPv6Lookup: time.Now().Add(time.Hour),
	}).GetStatus(nil)
	if status.Xray.State != Error || status.Xray.ErrorMsg != "exit status 23" {
		t.Fatalf("status = %q/%q, want only the launch that failed last", status.Xray.State, status.Xray.ErrorMsg)
	}
}

func setStreamSettings(t *testing.T, inbound *model.Inbound, stream string) {
	t.Helper()
	if err := database.GetDB().Model(inbound).Update("stream_settings", stream).Error; err != nil {
		t.Fatal(err)
	}
	InvalidateAllInboundMeta()
}
