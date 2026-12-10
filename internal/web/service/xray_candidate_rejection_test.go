package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func replaceFixtureXray(t *testing.T, script string) {
	t.Helper()
	binary := xray.GetBinaryPath()
	candidate := filepath.Join(filepath.Dir(binary), "replacement-fixture")
	if err := os.WriteFile(candidate, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(candidate, binary); err != nil {
		t.Fatal(err)
	}
}

func TestRestartXrayClosesUnconfirmedHotStateWhenPreflightFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	inbound, first := setupDepletionCoreFixture(t, "hot-state-failure@fixture")
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", first.GetAPIPort()))
	if err != nil {
		t.Fatal(err)
	}
	var removed, added atomic.Int32
	core := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		switch request := req.(type) {
		case *command.RemoveInboundRequest:
			if request.Tag != inbound.Tag {
				return nil, fmt.Errorf("unexpected removal %q", request.Tag)
			}
			removed.Add(1)
			return &command.RemoveInboundResponse{}, nil
		case *command.AddInboundRequest:
			added.Add(1)
			return nil, status.Error(codes.DeadlineExceeded, "indeterminate addition")
		default:
			return nil, fmt.Errorf("unexpected request %T", req)
		}
	}))
	command.RegisterHandlerServiceServer(core, command.UnimplementedHandlerServiceServer{})
	go func() { _ = core.Serve(listener) }()
	t.Cleanup(core.Stop)
	replaceFixtureXray(t, fakeXrayCore("99.0.0", false))
	candidate := *first.GetConfig()
	candidate.InboundConfigs = slices.Clone(candidate.InboundConfigs)
	found := false
	for i, row := range candidate.InboundConfigs {
		if row.Tag == inbound.Tag {
			var settings map[string]any
			if err := json.Unmarshal(row.Settings, &settings); err != nil {
				t.Fatal(err)
			}
			settings["decryption"] = "none"
			candidate.InboundConfigs[i].Settings = mustJSON(t, settings)
			candidate.InboundConfigs[i].StreamSettings = []byte(`{"network":"ws","wsSettings":{"path":"/new"}}`)
			found = true
		}
	}
	if !found {
		t.Fatal("missing running application inbound")
	}
	svc := &XrayService{stopCore: func(*xray.Process) error { return errors.New("injected stop failure") }}
	lock.Lock()
	err = svc.restartXrayFromLocked(false, XrayOriginConfigChange, "", false, 0, &candidate)
	lock.Unlock()
	if err == nil || !strings.Contains(err.Error(), "config test") || removed.Load() != 1 || added.Load() != 1 {
		t.Fatalf("expected an indeterminate add after the removal and a rejected cold candidate: removed=%d added=%d err=%v", removed.Load(), added.Load(), err)
	}
	if currentXrayProcess() != first || !first.IsRunning() || !xrayState.hotStateUnconfirmed() {
		t.Fatal("stop failure should keep accounting attached to the unconfirmed process")
	}
	svc.stopCore = nil
	lock.Lock()
	err = svc.restartXrayFromLocked(false, XrayOriginConfigChange, "", false, 0, &candidate)
	lock.Unlock()
	if err == nil || added.Load() != 1 || removed.Load() != 1 {
		t.Fatalf("an unconfirmed process was hot-applied again: %v", err)
	}
	if svc.IsXrayRunning() || first.IsRunning() || !strings.Contains(xrayState.heldBackReason(), "could not be kept safely") {
		t.Fatal("an unconfirmed partial hot apply remained marked as the working core")
	}
}

func TestRestartXrayDefersRestoredCandidateAcrossAutomaticEntrypoints(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := prepareXrayRecoveryTest(t)
	svc := &XrayService{}
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
		t.Fatal("fixture did not exercise a failed start")
	}
	requireXrayRecovered(t, first)
	recovered := currentXrayProcess()
	svc.ReconcileNow()
	svc.SetToNeedRestart()
	svc.ApplyPendingRestart()
	if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); !errors.Is(err, errXrayCandidateDeferred) {
		t.Fatalf("watchdog admission = %v", err)
	}
	if currentXrayProcess() != recovered || !recovered.IsRunning() || pendingXrayRestart.Load() == nil || !isNeedXrayReconcile.Load() {
		t.Fatal("a deferred candidate replaced the restored core or dropped a pending change")
	}
	replaceFixtureXray(t, fakeXrayCore("99.0.1", true))
	svc.ApplyPendingRestart()
	if currentXrayProcess() == recovered || !svc.IsXrayRunning() || pendingXrayRestart.Load() != nil {
		t.Fatal("installed core remediation did not admit the pending candidate")
	}
}

// A committed cutoff must fail closed even when the config builder itself
// cannot produce a candidate.
func TestConfigBuildFailureStopsTheCoreForAPendingCutoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, before := setupDepletionCoreFixture(t, "builder-cutoff@fixture")
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
		t.Fatal(err)
	}
	gen := markSessionDropPending()
	svc := &XrayService{}
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("an invalid template did not fail the config build")
	}
	if before.IsRunning() || svc.IsXrayRunning() {
		t.Fatal("a pending cutoff kept the core serving after the config builder failed")
	}
	if !pendingXraySessionDrop.Load() || !sessionDropStillUncovered(gen) {
		t.Fatal("the failed build reported the cutoff as covered")
	}
}

// A quarantine must not outlive the restored core: once the child exits, the
// watchdog admits the candidate again after its cooldown.
func TestRestoredCoreExitLiftsCandidateQuarantine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	for _, tc := range []struct {
		name          string
		environmental bool
		attempts      int
	}{
		{name: "deterministic rejection", attempts: 1},
		{name: "spent environmental budget", environmental: true, attempts: xrayRestoredCandidateRetries + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, first := setupDepletionCoreFixture(t, "quarantine-exit@fixture")
			marker := filepath.Join(t.TempDir(), "blocked")
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			core := strings.Replace(fakeXrayCore("26.10.21", true), "exec sleep 60",
				fmt.Sprintf(`if grep -q 'quarantine-added' "$2" && [ -e %q ]; then exit 23; fi; exec sleep 60`, marker), 1)
			replaceFixtureXray(t, core)
			seedInboundConflict(t, "quarantine-added", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
				`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
			svc := &XrayService{}
			if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil || !strings.Contains(err.Error(), "exited during startup") {
				t.Fatalf("the candidate did not fail at startup: %v", err)
			}
			requireXrayRecovered(t, first)
			xrayState.mu.Lock()
			xrayState.rejection.environmental = tc.environmental
			xrayState.rejection.attempts = tc.attempts
			xrayState.mu.Unlock()

			recovered := currentXrayProcess()
			if err := recovered.Stop(); err != nil {
				t.Fatal(err)
			}
			if recovered.IsRunning() {
				t.Fatal("the restored core did not exit")
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			expireCandidateRejection(t)
			if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err != nil || !svc.IsXrayRunning() {
				t.Fatalf("the watchdog did not start after the restored core exited: %v", err)
			}
			if currentXrayProcess() == recovered {
				t.Fatal("the watchdog reused the exited process")
			}
		})
	}
}

func TestRestoredCandidateRetriesAfterAnEnvironmentalFailureClears(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := setupDepletionCoreFixture(t, "env-retry@fixture")
	marker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	core := strings.Replace(fakeXrayCore("26.10.21", true), "exec sleep 60",
		fmt.Sprintf(`if grep -q 'env-retry-added' "$2" && [ -e %q ]; then exit 23; fi; exec sleep 60`, marker), 1)
	replaceFixtureXray(t, core)
	seedInboundConflict(t, "env-retry-added", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
	svc := &XrayService{}
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil || !strings.Contains(err.Error(), "exited during startup") {
		t.Fatalf("the candidate did not fail at startup: %v", err)
	}
	requireXrayRecovered(t, first)
	recovered := currentXrayProcess()
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	// The external blocker cleared without touching the config or its tracked
	// dependencies, so only the cooldown stands between the restored core and a retry.
	xrayState.mu.Lock()
	if xrayState.rejection == nil || !xrayState.rejection.restored || !xrayState.rejection.environmental {
		xrayState.mu.Unlock()
		t.Fatal("an environmental startup failure was not recorded behind the restored core")
	}
	xrayState.rejection.retryAt = time.Now().Add(-time.Second)
	xrayState.mu.Unlock()

	if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err != nil {
		t.Fatalf("the watchdog did not retry the cleared candidate: %v", err)
	}
	after := currentXrayProcess()
	if after == recovered || after == nil || !after.IsRunning() {
		t.Fatal("the retried candidate did not replace the restored core")
	}
	if xrayState.pendingRecovery() != nil || xrayState.rejection != nil {
		t.Fatal("a successful retry kept recovery or rejection state")
	}
	if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err != nil || currentXrayProcess() != after {
		t.Fatalf("an unchanged healthy core was replaced: %v", err)
	}
}

func TestXrayCandidateRetryIsBoundedAndIsolatedByRevision(t *testing.T) {
	lifecycle := &xrayLifecycle{}
	now := time.Unix(1000, 0)
	config := &xray.Config{}
	for range 10 {
		lifecycle.rejectCandidate(config, 5, false, false, now)
	}
	if !lifecycle.deferCandidate(config, 5, false, now.Add(59*time.Second)) ||
		lifecycle.deferCandidate(config, 5, false, now.Add(time.Minute)) {
		t.Fatal("retries should be limited by a capped cooldown")
	}
	// A deterministic rejection stays quarantined behind a restored core until
	// the config, its dependencies or an operator restart admits it again.
	lifecycle.rejectCandidate(config, 5, true, false, now)
	if !lifecycle.deferCandidate(config, 5, true, now.Add(time.Hour)) ||
		lifecycle.deferCandidate(config, 6, true, now) ||
		lifecycle.deferCandidate(&xray.Config{DNSConfig: []byte(`{}`)}, 5, true, now) {
		t.Fatal("only an unchanged rejected candidate should be held behind a restored core")
	}
	// An environmental start failure is retried within a bounded budget so a
	// released port can heal, then a persistent failure is quarantined.
	environmental := &xrayLifecycle{}
	environmental.rejectCandidate(config, 5, true, true, now)
	environmental.mu.Lock()
	environmental.rejection.retryAt = now.Add(time.Minute)
	environmental.mu.Unlock()
	if !environmental.deferCandidate(config, 5, true, now) {
		t.Fatal("an environmental failure should stay deferred during its cooldown")
	}
	environmental.mu.Lock()
	environmental.rejection.retryAt = now.Add(-time.Second)
	environmental.mu.Unlock()
	if environmental.deferCandidate(config, 5, true, now) {
		t.Fatal("an environmental failure behind a restored core should retry after its cooldown")
	}
	environmental.mu.Lock()
	environmental.rejection.attempts = xrayRestoredCandidateRetries + 1
	environmental.mu.Unlock()
	if !environmental.deferCandidate(config, 5, true, now) {
		t.Fatal("a spent retry budget must quarantine a persistent start failure")
	}
}

func TestXrayCandidateRejectionNoticesRepairedExternalFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("xray.location.asset", dir)
	cert := filepath.Join(dir, "outbound-cert.pem")
	key := filepath.Join(dir, "outbound-key.pem")
	cfg := &xray.Config{
		RouterConfig:    []byte(`{"rules":[{"ip":["geoip:private"],"domain":["ext-domain:custom.dat:test"]}]}`),
		OutboundConfigs: fmt.Appendf(nil, `[{"streamSettings":{"tlsSettings":{"certificates":[{"certificateFile":%q,"keyFile":%q}]}}}]`, cert, key),
	}
	for _, path := range []string{filepath.Join(dir, "geoip.dat"), filepath.Join(dir, "geosite.dat"), filepath.Join(dir, "custom.dat"), cert, key} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			var lifecycle xrayLifecycle
			now := time.Unix(1000, 0)
			lifecycle.rejectCandidate(cfg, 5, true, false, now)
			if !lifecycle.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
				t.Fatal("an unchanged deterministic rejection was admitted")
			}
			if err := os.WriteFile(path, []byte("replacement fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			if lifecycle.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
				t.Fatal("repairing a preflight dependency did not lift quarantine")
			}
		})
	}
}
