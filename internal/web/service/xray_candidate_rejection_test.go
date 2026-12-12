package service

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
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

func serveRemovalTestRPC(t *testing.T, rpc grpc.UnaryServerInterceptor) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(rpc))
	command.RegisterHandlerServiceServer(server, command.UnimplementedHandlerServiceServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().(*net.TCPAddr).Port
}

func TestHotApplyAdvancesOnlyAfterConfirmedInboundRemoval(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reply     error
		confirmed bool
	}{
		{"unavailable", status.Error(codes.Unavailable, "handler not found"), false},
		{"unrelated unknown", status.Error(codes.Unknown, "proxy: not enough information for making a decision"), false},
		{"already absent", status.Error(codes.Unknown, "common: not enough information for making a decision"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var adds atomic.Int32
			ib := liveTestInbound(t)
			port := serveRemovalTestRPC(t, func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
				switch request := req.(type) {
				case *command.RemoveInboundRequest:
					if request.Tag == ib.Tag {
						return nil, tc.reply
					}
				case *command.AddInboundRequest:
					adds.Add(1)
					return &command.AddInboundResponse{}, nil
				}
				return nil, status.Error(codes.InvalidArgument, "unexpected handler operation")
			})
			base := isolationConfig(t)
			base.InboundConfigs[0].Port = port
			before := withInbound(base, ib)
			ib.StreamSettings = `{"network":"ws","wsSettings":{"path":"/replacement"}}`
			after := withInbound(base, ib)
			process := xray.NewTestProcess(before, filepath.Join(t.TempDir(), "config.json"))
			var failure hotApplyFailure
			outcome, err := (&XrayService{}).applyHotConfig(process, after, &failure)
			if tc.confirmed {
				published := slices.ContainsFunc(process.GetConfig().InboundConfigs, func(inbound xray.InboundConfig) bool {
					return inbound.Tag == ib.Tag && string(inbound.StreamSettings) == ib.StreamSettings
				})
				if err != nil || outcome != hotApplied || failure.step != "" || adds.Load() != 1 || !published {
					t.Fatalf("confirmed removal did not apply the replacement: outcome=%s adds=%d failure=%+v err=%v",
						outcome, adds.Load(), failure, err)
				}
				return
			}
			if outcome != hotFailed || failure.step != "remove_inbound" || !failure.uncertain ||
				status.Code(failure.err) != status.Code(tc.reply) || adds.Load() != 0 || process.GetConfig() != before {
				t.Fatalf("uncertain removal advanced the running state: outcome=%s adds=%d failure=%+v err=%v",
					outcome, adds.Load(), failure, err)
			}
			if lost, _ := process.AuthorizationLoss(base, false); !lost {
				t.Fatal("uncertain removal forgot the previous authorization")
			}
		})
	}
}

func TestHotApplyStopsAfterUncertainOutboundRemoval(t *testing.T) {
	var adds atomic.Int32
	port := serveRemovalTestRPC(t, func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		switch req.(type) {
		case *command.RemoveOutboundRequest:
			return nil, status.Error(codes.DeadlineExceeded, "handler not found")
		case *command.AddOutboundRequest:
			adds.Add(1)
			return &command.AddOutboundResponse{}, nil
		}
		return nil, status.Error(codes.InvalidArgument, "unexpected outbound operation")
	})
	api := &xray.XrayAPI{}
	if err := api.Init(port); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	failure := applyXrayHotDiff(api, &xray.HotDiff{
		RemovedOutboundTags: []string{"reused"},
		AddedOutbounds:      [][]byte{[]byte(`{"tag":"reused","protocol":"freedom"}`)},
	})
	if failure.step != "remove_outbound" || !failure.uncertain || status.Code(failure.err) != codes.DeadlineExceeded || adds.Load() != 0 {
		t.Fatalf("uncertain removal must stop before the outbound add: failure=%+v adds=%d", failure, adds.Load())
	}
}

func TestReconcileCollisionRetriesAddOnlyAfterConfirmedRemoval(t *testing.T) {
	for _, kind := range []string{"inbound", "outbound", "user"} {
		for _, code := range []codes.Code{codes.Unavailable, codes.Unknown} {
			t.Run(kind+"/"+code.String(), func(t *testing.T) {
				var adds, removals atomic.Int32
				addReply := func(response any) (any, error) {
					if adds.Add(1) == 1 {
						return nil, status.Error(codes.Unknown, "existing tag or user already exists")
					}
					return response, nil
				}
				removeReply := func() (any, error) {
					removals.Add(1)
					msg := "common: not enough information for making a decision"
					if kind == "user" {
						msg = "failed to get handler: handler not found"
					}
					return nil, status.Error(code, msg)
				}
				port := serveRemovalTestRPC(t, func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
					switch request := req.(type) {
					case *command.AddInboundRequest:
						return addReply(&command.AddInboundResponse{})
					case *command.AddOutboundRequest:
						return addReply(&command.AddOutboundResponse{})
					case *command.RemoveInboundRequest, *command.RemoveOutboundRequest:
						return removeReply()
					case *command.AlterInboundRequest:
						operation, err := request.Operation.GetInstance()
						if err != nil {
							return nil, err
						}
						switch operation.(type) {
						case *command.AddUserOperation:
							return addReply(&command.AlterInboundResponse{})
						case *command.RemoveUserOperation:
							return removeReply()
						}
					}
					return nil, status.Error(codes.InvalidArgument, "unexpected collision operation")
				})
				api := &xray.XrayAPI{}
				if err := api.Init(port); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(api.Close)
				ib := liveTestInbound(t)
				process := xray.NewProcess(withInbound(isolationConfig(t), ib))
				var err error
				switch kind {
				case "inbound":
					raw := mustJSON(t, ib.GenXrayInboundConfig())
					err = addInboundReconciling(process, api, raw, func(a *xray.XrayAPI) error { return a.AddInbound(raw) })
				case "outbound":
					raw := []byte(`{"tag":"reused","protocol":"freedom"}`)
					err = addOutboundReconciling(api, raw, func(a *xray.XrayAPI) error { return a.AddOutbound(raw) })
				case "user":
					err = addUserReconciling(process, api, xray.UserOp{
						Tag: ib.Tag, Protocol: string(model.VLESS), Email: "live@test",
						User: map[string]any{"email": "live@test", "id": "7c1c1d1e-0d0a-4b6e-9d5c-2b6f1d0c9a11"},
					})
				}
				wantAdds, wantCode := int32(1), codes.Unavailable
				if code == codes.Unknown {
					wantAdds, wantCode = 2, codes.OK
				}
				if adds.Load() != wantAdds || removals.Load() != 1 || status.Code(err) != wantCode {
					t.Fatalf("adds=%d removals=%d err=%v, want adds=%d removals=1 code=%s",
						adds.Load(), removals.Load(), err, wantAdds, wantCode)
				}
			})
		}
	}
}

func TestXrayBuildFailureRejectionIsBoundedNilSafeAndAdmitsRemediation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("xray.location.asset", dir)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte("bin-v1"), 0o700); err != nil {
		t.Fatal(err)
	}

	var lifecycle xrayLifecycle
	now := time.Unix(1000, 0)
	for range 10 {
		lifecycle.rejectBuildFailure(errors.New("bad template"), 5, now)
	}
	if lifecycle.rejection == nil || lifecycle.rejection.kind != xrayRejectionConfigBuild ||
		lifecycle.rejection.config != nil || lifecycle.rejection.attempts != 6 {
		t.Fatalf("unexpected build rejection state: %+v", lifecycle.rejection)
	}
	if !lifecycle.deferBeforeBuild(5, now.Add(59*time.Second)) ||
		lifecycle.deferBeforeBuild(5, now.Add(time.Minute)) {
		t.Fatal("build failure cooldown should be capped at 1m")
	}
	if lifecycle.deferBeforeBuild(6, now) {
		t.Fatal("database generation change should admit immediately")
	}
	// Nil-safety checks on candidate helpers when config == nil.
	if lifecycle.rejection.sameConfig(nil, 5) || lifecycle.rejection.sameConfig(&xray.Config{}, 5) ||
		lifecycle.rejection.matches(nil, 5) || lifecycle.rejection.matches(&xray.Config{}, 5) ||
		lifecycle.deferCandidate(nil, 5, true, now) || lifecycle.deferCandidate(&xray.Config{}, 5, true, now) {
		t.Fatal("nil-config build rejection matched candidate-only helpers")
	}
	lifecycle.protectRecoveredCore(5)
	if lifecycle.rejection.restored {
		t.Fatal("protectRecoveredCore must not mark a nil-config build rejection as restored")
	}
	if err := os.WriteFile(filepath.Join(dir, "geoip.dat"), []byte("updated-geoip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if lifecycle.deferBeforeBuild(5, now) {
		t.Fatal("base asset remediation did not lift build-failure cooldown")
	}

	lifecycle.rejectBuildFailure(driver.ErrBadConn, 5, now)
	if lifecycle.rejection.kind != xrayRejectionDBTransient || lifecycle.rejection.attempts != 1 {
		t.Fatalf("transient DB failure misclassified: %+v", lifecycle.rejection)
	}

	// HasRetryAdmissionBackoff reports true only when rejection != nil && recovery == nil.
	oldRej, oldRec := xrayState.rejection, xrayState.recovery
	t.Cleanup(func() {
		xrayState.mu.Lock()
		xrayState.rejection, xrayState.recovery = oldRej, oldRec
		xrayState.mu.Unlock()
	})
	svc := &XrayService{}
	xrayState.mu.Lock()
	xrayState.rejection, xrayState.recovery = nil, nil
	xrayState.mu.Unlock()
	if svc.HasRetryAdmissionBackoff() {
		t.Fatal("expected false without rejection")
	}
	xrayState.mu.Lock()
	xrayState.rejection = lifecycle.rejection
	xrayState.mu.Unlock()
	if !svc.HasRetryAdmissionBackoff() {
		t.Fatal("expected true with rejection and no pending recovery")
	}
	xrayState.mu.Lock()
	xrayState.recovery = &xrayRecoveryCandidate{generation: 5}
	xrayState.mu.Unlock()
	if svc.HasRetryAdmissionBackoff() {
		t.Fatal("expected false while crash recovery is pending")
	}
}

func countDBQueries(t *testing.T, name string) *atomic.Int32 {
	t.Helper()
	var count atomic.Int32
	callbacks := database.GetDB().Callback().Query()
	if err := callbacks.Before("gorm:query").Register(name, func(*gorm.DB) {
		count.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = callbacks.Remove(name) })
	return &count
}

func TestBuildAndTransientDBFailuresEnterSharedRetryAdmission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	for _, tc := range []struct {
		name     string
		wantKind xrayRejectionKind
		inject   func(t *testing.T) func()
	}{
		{
			name:     "config build failure",
			wantKind: xrayRejectionConfigBuild,
			inject: func(t *testing.T) func() {
				orig, err := getStringSetting(database.GetDB(), "xrayTemplateConfig")
				if err != nil {
					t.Fatal(err)
				}
				if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
					t.Fatal(err)
				}
				return func() {
					if err := (&SettingService{}).saveSetting("xrayTemplateConfig", orig); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name:     "transient DB failure",
			wantKind: xrayRejectionDBTransient,
			inject: func(t *testing.T) func() {
				return injectXrayRecoveryQueryError(t, func(tx *gorm.DB) bool {
					return tx.Statement != nil && tx.Statement.Table == "inbounds"
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, before := setupDepletionCoreFixture(t, "shared-admission@fixture")
			t.Cleanup(func() {
				isNeedXrayReconcile.Store(false)
				pendingXrayRestart.Store(nil)
				xrayState.clearCandidateRejection()
			})
			restore := tc.inject(t)
			queries := countDBQueries(t, "test:count_shared_admission_"+strings.ReplaceAll(tc.name, " ", "_"))
			svc := &XrayService{}

			if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("initial failure did not run builder: %v", err)
			}
			xrayState.mu.RLock()
			rej := xrayState.rejection
			xrayState.mu.RUnlock()
			if rej == nil || rej.config != nil || rej.kind != tc.wantKind || !svc.HasRetryAdmissionBackoff() {
				t.Fatalf("unexpected build rejection: %+v backoff=%v", rej, svc.HasRetryAdmissionBackoff())
			}

			// Deferred calls across all automatic entrypoints skip AddTraffic and GetXrayConfig.
			queries.Store(0)
			if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); !errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("watchdog was not deferred: %v", err)
			}
			// ReconcileNow stays reconcile-only (never sets pendingXrayRestart).
			svc.ReconcileNow()
			if pendingXrayRestart.Load() != nil || !isNeedXrayReconcile.Load() {
				t.Fatalf("ReconcileNow altered flags: pending=%v reconcile=%v", pendingXrayRestart.Load(), isNeedXrayReconcile.Load())
			}
			// ApplyPendingRestart preserves first pending trigger and reconcile flag.
			svc.SetToNeedRestartFrom(XrayOriginConfigChange)
			svc.ApplyPendingRestart()
			if got := pendingXrayRestart.Load(); got == nil || *got != XrayOriginConfigChange || !isNeedXrayReconcile.Load() {
				t.Fatalf("ApplyPendingRestart lost flags/origin: pending=%v reconcile=%v", got, isNeedXrayReconcile.Load())
			}
			if queries.Load() != 0 {
				t.Fatalf("deferred calls ran %d DB queries (expected 0)", queries.Load())
			}
			if currentXrayProcess() != before || !before.IsRunning() {
				t.Fatal("deferred build failure disturbed the running core")
			}

			// Manual force restart admits immediately during cooldown.
			if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("manual force restart was blocked by cooldown: %v", err)
			}
			if queries.Load() == 0 {
				t.Fatal("manual force restart did not reach DB/builder")
			}

			// Binary/asset remediation admits immediately during cooldown.
			replaceFixtureXray(t, fakeXrayCore("26.10.22", true))
			queries.Store(0)
			if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("binary remediation did not admit immediately: %v", err)
			}
			if queries.Load() == 0 {
				t.Fatal("remediation retry did not reach builder")
			}

			// After clearing the fault and expiring cooldown (with no DB generation change), retry succeeds and clears rejection.
			restore()
			expireCandidateRejection(t)
			svc.ApplyPendingRestart()
			if svc.HasRetryAdmissionBackoff() || pendingXrayRestart.Load() != nil || isNeedXrayReconcile.Load() {
				t.Fatalf("recovery did not clear admission/flags: backoff=%v pending=%v reconcile=%v",
					svc.HasRetryAdmissionBackoff(), pendingXrayRestart.Load(), isNeedXrayReconcile.Load())
			}
		})
	}
}

func TestApplyPendingRestartPreservesFirstTriggerAcrossConcurrentRequest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	setupDepletionCoreFixture(t, "first-trigger@fixture")
	t.Cleanup(func() {
		beforeRestartLockAcquire.Store(nil)
		isNeedXrayReconcile.Store(false)
		pendingXrayRestart.Store(nil)
		xrayState.clearCandidateRejection()
	})
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	hook := func() {
		svc.SetToNeedRestartFrom(XrayOriginTrafficAccounting)
	}
	beforeRestartLockAcquire.Store(&hook)
	svc.SetToNeedRestartFrom(XrayOriginConfigChange)
	svc.ApplyPendingRestart()
	got := pendingXrayRestart.Load()
	if got == nil || *got != XrayOriginConfigChange {
		t.Fatalf("first pending origin was displaced: got=%v want=%s", got, XrayOriginConfigChange)
	}
}

func TestBuildFailureCooldownBypassStopRetryAndConcurrency(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	t.Run("urgent bypasses and fail-closed cutoff", func(t *testing.T) {
		_, before := setupDepletionCoreFixture(t, "bypass-cutoff@fixture")
		t.Cleanup(func() {
			xrayState.clearCandidateRejection()
			xrayState.mu.Lock()
			xrayState.unconfirmed = false
			xrayState.mu.Unlock()
		})
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
			t.Fatal(err)
		}
		svc := &XrayService{}
		// Arm active build-failure cooldown without stopping the core.
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil {
			t.Fatal("expected build failure")
		}
		if !before.IsRunning() || !svc.HasRetryAdmissionBackoff() {
			t.Fatal("expected active cooldown behind running core")
		}

		// Urgent origins bypass cooldown (and fail-closed stop when cutoff is required).
		for _, origin := range []XrayOrigin{XrayOriginInboundMoveCompleted, XrayOriginDatabaseRestore} {
			if err := svc.RestartXrayFrom(false, origin); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("origin %s did not bypass cooldown: %v", origin, err)
			}
		}
		if before.IsRunning() {
			t.Fatal("urgent origin with failed builder did not stop running core fail-closed")
		}
	})

	t.Run("depletion cutoff and stop failure retry", func(t *testing.T) {
		_, before := setupDepletionCoreFixture(t, "depletion-stop@fixture")
		t.Cleanup(func() { xrayState.clearCandidateRejection() })
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
			t.Fatal(err)
		}
		// Arm build cooldown first.
		svc := &XrayService{}
		_ = svc.RestartXrayFrom(false, XrayOriginWatchdog)
		if !before.IsRunning() || !svc.HasRetryAdmissionBackoff() {
			t.Fatal("expected running core with active cooldown")
		}

		// Failed stopCore must not suppress the next stop retry.
		svc.stopCore = func(*xray.Process) error { return errors.New("injected stop failure") }
		markSessionDropPending()
		svc.ApplyPendingDepletionRestart()
		if !before.IsRunning() {
			t.Fatal("injected stop failure unexpectedly stopped core")
		}
		// Now allow stopCore to succeed: pending depletion must still bypass and stop core fail-closed.
		svc.stopCore = nil
		svc.ApplyPendingDepletionRestart()
		if before.IsRunning() {
			t.Fatal("depletion cutoff did not stop core after stopCore recovered")
		}
	})

	t.Run("hotStateUnconfirmed and StopXray bypass cooldown", func(t *testing.T) {
		_, before := setupDepletionCoreFixture(t, "unconfirmed-stop@fixture")
		t.Cleanup(func() {
			xrayState.clearCandidateRejection()
			xrayState.mu.Lock()
			xrayState.unconfirmed = false
			xrayState.mu.Unlock()
		})
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
			t.Fatal(err)
		}
		svc := &XrayService{}
		_ = svc.RestartXrayFrom(false, XrayOriginWatchdog)
		xrayState.markHotStateUnconfirmed()
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("hotStateUnconfirmed did not bypass cooldown: %v", err)
		}
		if before.IsRunning() {
			t.Fatal("hotStateUnconfirmed with failed builder did not stop core fail-closed")
		}

		// StopXray also bypasses an active build-failure cooldown on a running core.
		_, second := setupDepletionCoreFixture(t, "stop-xray-bypass@fixture")
		xrayState.rejectBuildFailure(errors.New("bad template"), database.ConnectionGeneration(), time.Now())
		if err := svc.StopXray(); err != nil || second.IsRunning() {
			t.Fatalf("StopXray did not bypass cooldown: err=%v running=%v", err, second.IsRunning())
		}
	})

	t.Run("candidate stop failure does not record rejection", func(t *testing.T) {
		_, before := setupDepletionCoreFixture(t, "cand-stop-fail@fixture")
		t.Cleanup(func() { xrayState.clearCandidateRejection() })
		svc := &XrayService{stopCore: func(*xray.Process) error { return errors.New("injected stop failure") }}
		if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
			t.Fatal("expected stop failure")
		}
		if svc.HasRetryAdmissionBackoff() || !before.IsRunning() {
			t.Fatalf("failed stop recorded candidate rejection: backoff=%v running=%v", svc.HasRetryAdmissionBackoff(), before.IsRunning())
		}
	})

	t.Run("stop error after core exit clears rejection when restart succeeds", func(t *testing.T) {
		_, before := setupDepletionCoreFixture(t, "stop-err-exit@fixture")
		t.Cleanup(func() { xrayState.clearCandidateRejection() })
		cfg := before.GetConfig()
		if cfg == nil {
			t.Fatal("fixture core has no config")
		}
		xrayState.rejectCandidate(cfg, database.ConnectionGeneration(), false, false, time.Now())
		svc := &XrayService{stopCore: func(process *xray.Process) error {
			if err := process.Stop(); err != nil {
				return err
			}
			return errors.New("stop reported failure after the core exited")
		}}
		if !svc.HasRetryAdmissionBackoff() {
			t.Fatal("seeded rejection was not active")
		}
		if err := svc.RestartXrayFrom(true, XrayOriginManual); err != nil {
			t.Fatalf("restart after core exit: %v", err)
		}
		replaced := XrayProcess()
		if before.IsRunning() || replaced == nil || replaced == before || !replaced.IsRunning() || svc.HasRetryAdmissionBackoff() {
			t.Fatalf("successful restart did not clear rejection: beforeRunning=%v replaced=%v backoff=%v",
				before.IsRunning(), replaced != nil && replaced != before && replaced.IsRunning(), svc.HasRetryAdmissionBackoff())
		}
	})

	t.Run("concurrent ordinary restarts serialize and defer duplicate build under lock", func(t *testing.T) {
		setupDepletionCoreFixture(t, "concurrent-build@fixture")
		t.Cleanup(func() {
			beforeRestartLockAcquire.Store(nil)
			xrayState.clearCandidateRejection()
		})
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
			t.Fatal(err)
		}
		var reached atomic.Int32
		bothPreLock := make(chan struct{})
		release := make(chan struct{})
		hook := func() {
			if reached.Add(1) == 2 {
				close(bothPreLock)
			}
			<-release
		}
		beforeRestartLockAcquire.Store(&hook)

		var settingsQueries atomic.Int32
		cbName := "test:concurrent_build_settings"
		callbacks := database.GetDB().Callback().Query()
		if err := callbacks.Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "settings" {
				settingsQueries.Add(1)
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = callbacks.Remove(cbName) })

		svc := &XrayService{}
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs[idx] = svc.RestartXrayFrom(false, XrayOriginWatchdog)
			}(i)
		}
		<-bothPreLock
		settingsQueries.Store(0)
		close(release)
		wg.Wait()

		deferredCount, failedCount := 0, 0
		for _, err := range errs {
			if errors.Is(err, ErrXrayCandidateDeferred) {
				deferredCount++
			} else if err != nil {
				failedCount++
			}
		}
		if deferredCount != 1 || failedCount != 1 {
			t.Fatalf("expected 1 build failure and 1 under-lock deferral, got errs=%v", errs)
		}
		if settingsQueries.Load() != 1 {
			t.Fatalf("expected exactly 1 GetXrayConfig settings query under lock, got %d", settingsQueries.Load())
		}
	})
}
