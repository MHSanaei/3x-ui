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
	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	webruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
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
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var removed, added atomic.Int32
	var expectedTag atomic.Pointer[string]
	core := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		switch request := req.(type) {
		case *statsService.SysStatsRequest:
			return &statsService.SysStatsResponse{}, nil
		case *command.RemoveInboundRequest:
			want := expectedTag.Load()
			if want == nil || request.Tag != *want {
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
	statsService.RegisterStatsServiceServer(core, statsService.UnimplementedStatsServiceServer{})
	go func() { _ = core.Serve(listener) }()
	t.Cleanup(core.Stop)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
	inbound, first := setupDepletionCoreFixture(t, "hot-state-failure@fixture")
	expectedTag.Store(&inbound.Tag)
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
			core := testxray.CoreScriptWithPreStart("26.10.21", true,
				fmt.Sprintf(`if grep -q 'quarantine-added' "$2" && [ -e %q ]; then exit 23; fi`, marker))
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
	core := testxray.CoreScriptWithPreStart("26.10.21", true,
		fmt.Sprintf(`if grep -q 'env-retry-added' "$2" && [ -e %q ]; then exit 23; fi`, marker))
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

func setTestXrayClock(t *testing.T, start time.Time) (*atomic.Int64, func(time.Duration)) {
	t.Helper()
	var nanos atomic.Int64
	nanos.Store(start.UnixNano())
	prev := xrayNow
	xrayNow = func() time.Time { return time.Unix(0, nanos.Load()) }
	t.Cleanup(func() { xrayNow = prev })
	return &nanos, func(d time.Duration) { nanos.Add(int64(d)) }
}

func resetXrayAdmissionGlobals(t *testing.T) {
	t.Helper()
	origAsset, hadAsset := os.LookupEnv("XRAY_LOCATION_ASSET")
	origLower, hadLower := os.LookupEnv("xray.location.asset")
	stopped := isManuallyStopped.Swap(false)
	pending := pendingXrayRestart.Swap(nil)
	reconcile := isNeedXrayReconcile.Swap(false)
	sessionDrop := pendingXraySessionDrop.Swap(false)
	xrayState.clearCandidateRejection()
	xrayState.clearRevocationUpTo(xrayState.currentRevocationGen())
	t.Cleanup(func() {
		if hadAsset {
			_ = os.Setenv("XRAY_LOCATION_ASSET", origAsset)
		} else {
			_ = os.Unsetenv("XRAY_LOCATION_ASSET")
		}
		if hadLower {
			_ = os.Setenv("xray.location.asset", origLower)
		} else {
			_ = os.Unsetenv("xray.location.asset")
		}
		isManuallyStopped.Store(stopped)
		pendingXrayRestart.Store(pending)
		isNeedXrayReconcile.Store(reconcile)
		pendingXraySessionDrop.Store(sessionDrop)
		xrayState.clearCandidateRejection()
		xrayState.clearRevocationUpTo(xrayState.currentRevocationGen())
	})
}

const minimalValidXrayTemplate = `{"log":{"loglevel":"warning"},"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService"]},"inbounds":[{"tag":"api","listen":"127.0.0.1","protocol":"dokodemo-door","settings":{"address":"127.0.0.1"}}],"outbounds":[{"tag":"direct","protocol":"freedom","settings":{}}],"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},"stats":{},"policy":{"levels":{"0":{"statsUserDownlink":true,"statsUserUplink":true}},"system":{"statsInboundDownlink":true,"statsInboundUplink":true}}}`

func countDBQueries(t *testing.T, db *gorm.DB, name string) *atomic.Int32 {
	t.Helper()
	var queries atomic.Int32
	if err := db.Callback().Query().Before("gorm:query").Register(name, func(*gorm.DB) {
		queries.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	return &queries
}

func TestBuildAndTransientDBFailuresEnterSharedRetryAdmission(t *testing.T) {
	t.Run("invalid template shared cooldown, direct RestartXray, manual stop, and backoff cap", func(t *testing.T) {
		setupSettingTestDB(t)
		resetXrayAdmissionGlobals(t)
		db := database.GetDB()
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", "{ invalid json"); err != nil {
			t.Fatal(err)
		}
		clockNanos, advance := setTestXrayClock(t, time.Unix(10_000, 0))
		dbQueries := countDBQueries(t, db, "test:count_build_cooldown_queries")

		svc := &XrayService{}
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("first attempt = %v, want real config-build error", err)
		}
		if dbQueries.Load() == 0 {
			t.Fatal("first attempt did not touch DB")
		}
		xrayState.mu.RLock()
		bf := xrayState.buildFailure
		xrayState.mu.RUnlock()
		if bf == nil || bf.kind != xrayBuildFailureConfig || bf.attempts != 1 {
			t.Fatalf("buildFailure = %+v, want config failure attempt 1", bf)
		}

		// During cooldown, all ordinary entrypoints defer with zero DB queries.
		dbQueries.Store(0)
		advance(500 * time.Millisecond)
		err := svc.RestartXrayFrom(false, XrayOriginWatchdog)
		retryAt, preBuild := XrayPreBuildDeferral(err)
		if !errors.Is(err, ErrXrayCandidateDeferred) || !preBuild || !retryAt.Equal(bf.retryAt) {
			t.Fatalf("watchdog during cooldown = %v (preBuild=%v retryAt=%v), want pre-build deferral until %v", err, preBuild, retryAt, bf.retryAt)
		}
		svc.SetToNeedRestartFrom(XrayOriginTrafficAccounting)
		svc.SetToNeedReconcile()
		svc.ApplyPendingRestart()
		svc.ReconcileNow()
		if got := dbQueries.Load(); got != 0 {
			t.Fatalf("deferred automatic entrypoints ran %d DB queries, want 0", got)
		}
		if trigger := pendingXrayRestart.Load(); trigger == nil || *trigger != XrayOriginTrafficAccounting {
			t.Fatalf("pending trigger = %v, want %q preserved", trigger, XrayOriginTrafficAccounting)
		}
		if !isNeedXrayReconcile.Load() {
			t.Fatal("reconcile flag was dropped across pre-build deferral")
		}

		// Direct RestartXray(false) arms reconcile-only without promoting to pending restart.
		pendingXrayRestart.Store(nil)
		isNeedXrayReconcile.Store(false)
		if err := svc.RestartXray(false); !errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("direct RestartXray(false) = %v, want deferred", err)
		}
		if !isNeedXrayReconcile.Load() || pendingXrayRestart.Load() != nil {
			t.Fatalf("direct deferred RestartXray(false) armed reconcile=%v pending=%v, want reconcile-only", isNeedXrayReconcile.Load(), pendingXrayRestart.Load())
		}
		if got := dbQueries.Load(); got != 0 {
			t.Fatalf("direct deferred RestartXray(false) ran %d DB queries, want 0", got)
		}

		// Manual stop stays stopped without arming reconcile or hitting DB.
		isNeedXrayReconcile.Store(false)
		isManuallyStopped.Store(true)
		if err := svc.RestartXray(false); err != nil {
			t.Fatalf("manual stop RestartXray(false) = %v, want nil", err)
		}
		if isNeedXrayReconcile.Load() || dbQueries.Load() != 0 {
			t.Fatalf("manual stop armed reconcile=%v or touched DB (%d)", isNeedXrayReconcile.Load(), dbQueries.Load())
		}
		isManuallyStopped.Store(false)

		// Repeated failures after retryAt grow backoff and cap at 1 minute.
		for wantAttempt := 2; wantAttempt <= 7; wantAttempt++ {
			xrayState.mu.RLock()
			nextAt := xrayState.buildFailure.retryAt
			xrayState.mu.RUnlock()
			clockNanos.Store(nextAt.UnixNano())
			if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("attempt %d = %v, want real build failure", wantAttempt, err)
			}
			xrayState.mu.RLock()
			cur := xrayState.buildFailure
			xrayState.mu.RUnlock()
			if delay := cur.retryAt.Sub(nextAt); delay <= 0 || delay > time.Minute {
				t.Fatalf("attempt %d delay = %v, want (0, 1m]", wantAttempt, delay)
			}
			if cur.attempts != min(wantAttempt, 6) {
				t.Fatalf("attempts = %d, want %d", cur.attempts, min(wantAttempt, 6))
			}
		}
	})

	t.Run("transient DB error cools down and recovers without revision change", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fake core is a POSIX shell script")
		}
		_, running := setupDepletionCoreFixture(t, "transient-db@fixture")
		resetXrayAdmissionGlobals(t)
		clockNanos, advance := setTestXrayClock(t, time.Unix(20_000, 0))

		db := database.GetDB()
		var failDB atomic.Bool
		failDB.Store(true)
		var dbQueries atomic.Int32
		const cb = "test:inject_transient_db_err"
		if err := db.Callback().Query().Before("gorm:query").Register(cb, func(tx *gorm.DB) {
			dbQueries.Add(1)
			if failDB.Load() {
				tx.AddError(driver.ErrBadConn)
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

		svc := &XrayService{}
		err := svc.RestartXrayFrom(false, XrayOriginWatchdog)
		if !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("first transient DB attempt = %v, want driver.ErrBadConn", err)
		}
		xrayState.mu.RLock()
		bf := xrayState.buildFailure
		xrayState.mu.RUnlock()
		if bf == nil || bf.kind != xrayBuildFailureTransientDB {
			t.Fatalf("buildFailure = %+v, want transient DB kind", bf)
		}

		// Clear the DB fault without touching configEpoch or DB generation.
		failDB.Store(false)
		dbQueries.Store(0)
		advance(500 * time.Millisecond)
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); !errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("during transient DB cooldown = %v, want deferred", err)
		}
		if dbQueries.Load() != 0 {
			t.Fatalf("deferred transient DB attempt ran %d queries, want 0", dbQueries.Load())
		}

		// At retryAt, recovery succeeds cleanly without changing configEpoch or DB generation.
		clockNanos.Store(bf.retryAt.UnixNano())
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err != nil {
			t.Fatalf("recovery after transient DB cooldown = %v, want nil", err)
		}
		xrayState.mu.RLock()
		cleared := xrayState.buildFailure == nil
		xrayState.mu.RUnlock()
		if !cleared || currentXrayProcess() != running {
			t.Fatalf("after transient DB recovery: cleared=%v sameProcess=%v", cleared, currentXrayProcess() == running)
		}
	})

	t.Run("remediation via config save, outbound setting, node outbound, DB reopen, and asset change lifts cooldown", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fake core is a POSIX shell script")
		}
		setupDepletionCoreFixture(t, "remediation@fixture")
		resetXrayAdmissionGlobals(t)
		_, _ = setTestXrayClock(t, time.Unix(30_000, 0))
		svc := &XrayService{}
		if err := (&XraySettingService{}).SaveXraySetting(minimalValidXrayTemplate); err != nil {
			t.Fatal(err)
		}
		if err := svc.RestartXray(true); err != nil {
			t.Fatalf("seed running core with minimal template: %v", err)
		}
		running := currentXrayProcess()
		enterCooldown := func() {
			t.Helper()
			xrayState.clearBuildFailure()
			if err := (&SettingService{}).saveSetting("xrayTemplateConfig", "{ broken"); err != nil {
				t.Fatal(err)
			}
			if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("seed build failure = %v, want real error", err)
			}
			if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); !errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("expected active cooldown, got %v", err)
			}
		}

		// 1. Committed SaveXraySetting immediately admits apply and preserves an unchanged healthy core.
		enterCooldown()
		if err := (&XraySettingService{}).SaveXraySetting(minimalValidXrayTemplate); err != nil {
			t.Fatal(err)
		}
		if err := svc.RestartXray(false); err != nil {
			t.Fatalf("RestartXray(false) after SaveXraySetting = %v, want nil", err)
		}
		if currentXrayProcess() != running {
			t.Fatal("unchanged healthy core was restarted after template remediation")
		}

		// 2. Committed SetPanelOutbound bumps configEpoch and lifts cooldown immediately.
		enterCooldown()
		if err := (&SettingService{}).SetPanelOutbound("direct"); err != nil {
			t.Fatal(err)
		}
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatal("SetPanelOutbound did not lift active build cooldown")
		}

		// 3. Committed NodeService.Update on outbound bridge lifts cooldown immediately.
		enterCooldown()
		node := &model.Node{Name: "bridge-node", Address: "198.51.100.10", Port: 2053, Scheme: "https", ApiToken: "tok", Enable: true}
		if err := database.GetDB().Create(node).Error; err != nil {
			t.Fatal(err)
		}
		updated := *node
		updated.OutboundTag = "node-out"
		if err := (&NodeService{}).Update(node.Id, &updated); err != nil {
			t.Fatal(err)
		}
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatal("NodeService.Update(OutboundTag) did not lift active build cooldown")
		}

		// 4. Modifying base binary metadata lifts cooldown immediately.
		enterCooldown()
		replaceFixtureXray(t, fakeXrayCore("99.0.2", true))
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatal("base binary replacement did not lift active build cooldown")
		}

		// 5. Reopening DB pool (generation change) lifts cooldown immediately.
		enterCooldown()
		if err := database.InitDB(filepath.Join(t.TempDir(), "reopened.db")); err != nil {
			t.Fatal(err)
		}
		if _, deferred := xrayState.deferBeforeBuild(database.ConnectionGeneration(), xrayNow()); deferred {
			t.Fatal("DB generation change did not lift active build cooldown")
		}
	})
}

func TestBuildFailurePreservesCandidateQuarantineAndRetryBudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := setupDepletionCoreFixture(t, "preserve-quarantine@fixture")
	resetXrayAdmissionGlobals(t)
	clockNanos, _ := setTestXrayClock(t, time.Unix(40_000, 0))

	marker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	core := testxray.CoreScriptWithPreStart("26.10.21", true,
		fmt.Sprintf(`if grep -q 'preserve-q-added' "$2" && [ -e %q ]; then exit 23; fi`, marker))
	replaceFixtureXray(t, core)
	seedInboundConflict(t, "preserve-q-added", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)

	svc := &XrayService{}
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
		t.Fatal("candidate did not fail at startup")
	}
	requireXrayRecovered(t, first)
	recovered := currentXrayProcess()

	// Spend the restored candidate retry budget so only quarantine protects the restored core.
	xrayState.mu.Lock()
	xrayState.rejection.environmental = true
	xrayState.rejection.attempts = xrayRestoredCandidateRetries + 1
	xrayState.rejection.retryAt = xrayNow().Add(-time.Second)
	xrayState.mu.Unlock()

	// Inject a transient DB error and confirm buildFailure does not wipe s.rejection.
	db := database.GetDB()
	var failDB atomic.Bool
	failDB.Store(true)
	const cb = "test:preserve_quarantine_db_err"
	if err := db.Callback().Query().Before("gorm:query").Register(cb, func(tx *gorm.DB) {
		if failDB.Load() {
			tx.AddError(driver.ErrBadConn)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

	if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("transient build failure = %v, want driver.ErrBadConn", err)
	}
	xrayState.mu.RLock()
	bf := xrayState.buildFailure
	rej := xrayState.rejection
	xrayState.mu.RUnlock()
	if bf == nil || rej == nil || !rej.restored || !rej.environmental || rej.attempts != xrayRestoredCandidateRetries+1 {
		t.Fatalf("build failure clobbered rejection state: bf=%+v rej=%+v", bf, rej)
	}

	// Once DB heals and cooldown expires, build succeeds, clears buildFailure only, and quarantine still holds.
	failDB.Store(false)
	clockNanos.Store(bf.retryAt.UnixNano())
	err := svc.RestartXrayFrom(false, XrayOriginWatchdog)
	if !errors.Is(err, ErrXrayCandidateDeferred) {
		t.Fatalf("after DB recovery = %v, want post-build candidate deferral", err)
	}
	if _, preBuild := XrayPreBuildDeferral(err); preBuild {
		t.Fatal("post-build candidate quarantine was misreported as pre-build deferral")
	}
	xrayState.mu.RLock()
	bfAfter := xrayState.buildFailure
	rejAfter := xrayState.rejection
	xrayState.mu.RUnlock()
	if bfAfter != nil || rejAfter == nil || rejAfter.attempts != xrayRestoredCandidateRetries+1 {
		t.Fatalf("post-recovery state: bf=%+v rej=%+v", bfAfter, rejAfter)
	}
	if currentXrayProcess() != recovered || !recovered.IsRunning() {
		t.Fatal("transient build failure let the quarantined candidate disrupt the restored core")
	}
}

func TestBuildFailureCooldownBypassStopRetryAndConcurrency(t *testing.T) {
	t.Run("urgent bypasses and failed stop retry", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fake core is a POSIX shell script")
		}
		_, running := setupDepletionCoreFixture(t, "bypass-stop@fixture")
		resetXrayAdmissionGlobals(t)
		_, _ = setTestXrayClock(t, time.Unix(50_000, 0))
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", "{ broken"); err != nil {
			t.Fatal(err)
		}
		svc := &XrayService{}
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("initial failure = %v, want real error", err)
		}

		// Force restart bypasses active build cooldown.
		if err := svc.RestartXray(true); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("RestartXray(true) = %v, want real build error bypassing cooldown", err)
		}

		// Pending cutoff bypasses cooldown; failed stop does not suppress an immediate retry.
		markSessionDropPending()
		svc.stopCore = func(*xray.Process) error { return errors.New("injected stop error") }
		xrayState.mu.Lock()
		xrayState.buildFailure.retryAt = xrayNow().Add(time.Minute)
		xrayState.mu.Unlock()
		err := svc.RestartXray(false)
		if err == nil || errors.Is(err, ErrXrayCandidateDeferred) || !strings.Contains(err.Error(), "injected stop error") {
			t.Fatalf("cutoff with failed stop = %v, want build + stop error", err)
		}
		if !running.IsRunning() {
			t.Fatal("core stopped despite injected stop failure")
		}

		// Clearing injected stop failure stops the core immediately without waiting for cooldown.
		svc.stopCore = nil
		if err := svc.RestartXray(false); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("retry after failed stop = %v, want immediate fail-closed build error", err)
		}
		if running.IsRunning() {
			t.Fatal("retry after failed stop did not stop the running core")
		}
		pendingXraySessionDrop.Store(false)

		// Urgent origins bypass active build cooldown even when no session drop flag is set.
		for _, origin := range []XrayOrigin{XrayOriginInboundMoveCompleted, XrayOriginDatabaseRestore} {
			xrayState.mu.Lock()
			if xrayState.buildFailure != nil {
				xrayState.buildFailure.retryAt = xrayNow().Add(time.Minute)
			}
			xrayState.mu.Unlock()
			if err := svc.RestartXrayFrom(false, origin); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("urgent origin %s = %v, want bypass", origin, err)
			}
		}
	})

	t.Run("concurrent callers serialize under lock", func(t *testing.T) {
		setupSettingTestDB(t)
		resetXrayAdmissionGlobals(t)
		_, _ = setTestXrayClock(t, time.Unix(60_000, 0))
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", "{ broken"); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		var templateReads atomic.Int32
		const cb = "test:count_template_reads"
		if err := db.Callback().Query().After("gorm:query").Register(cb, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "settings" && slices.Contains(tx.Statement.Vars, any("xrayTemplateConfig")) {
				templateReads.Add(1)
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		hook := func() {
			entered <- struct{}{}
			<-release
		}
		prevHook := beforeRestartLockAcquire.Swap(&hook)
		t.Cleanup(func() { beforeRestartLockAcquire.Store(prevHook) })

		startSeq := xrayApplySeq.Load()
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
		<-entered
		<-entered
		close(release)
		wg.Wait()

		realFails, deferred := 0, 0
		for _, err := range errs {
			if _, ok := XrayPreBuildDeferral(err); ok {
				deferred++
			} else if err != nil {
				realFails++
			}
		}
		if realFails != 1 || deferred != 1 {
			t.Fatalf("concurrent callers got realFails=%d deferred=%d errs=%v, want 1 real + 1 pre-build deferral", realFails, deferred, errs)
		}
		if gotSeq := xrayApplySeq.Load() - startSeq; gotSeq != 1 || templateReads.Load() != 1 {
			t.Fatalf("config builds=%d templateReads=%d, want 1 serialized config build", gotSeq, templateReads.Load())
		}
	})

	t.Run("overlapping apply does not resurrect superseded intent but preserves newer intent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fake core is a POSIX shell script")
		}
		setupDepletionCoreFixture(t, "overlap-apply@fixture")
		resetXrayAdmissionGlobals(t)
		_, _ = setTestXrayClock(t, time.Unix(70_000, 0))
		svc := &XrayService{}

		// Case 1: Caller A consumes pending intent, Caller B completes a newer apply, Caller A fails.
		var paused atomic.Bool
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		hook1 := func() {
			if paused.CompareAndSwap(false, true) {
				entered <- struct{}{}
				<-release
			}
		}
		prevHook := beforeRestartLockAcquire.Swap(&hook1)
		t.Cleanup(func() { beforeRestartLockAcquire.Store(prevHook) })

		svc.SetToNeedRestartFrom(XrayOriginConfigChange)
		svc.SetToNeedReconcile()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.ApplyPendingRestart()
		}()
		<-entered

		// Caller B runs a complete apply while Caller A is paused before lock.
		if err := (&XraySettingService{}).SaveXraySetting(minimalValidXrayTemplate); err != nil {
			t.Fatal(err)
		}
		if err := svc.RestartXray(false); err != nil {
			t.Fatalf("superseding apply = %v, want nil", err)
		}
		// Break template so Caller A fails once resumed.
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", "{ broken"); err != nil {
			t.Fatal(err)
		}
		close(release)
		wg.Wait()
		if pendingXrayRestart.Load() != nil || isNeedXrayReconcile.Load() {
			t.Fatalf("superseded caller resurrected pending=%v reconcile=%v", pendingXrayRestart.Load(), isNeedXrayReconcile.Load())
		}

		// Case 2: Caller B's real locked build starts BEFORE Caller A swaps newer pending intent.
		beforeRestartLockAcquire.Store(nil)
		if err := (&XraySettingService{}).SaveXraySetting(minimalValidXrayTemplate); err != nil {
			t.Fatal(err)
		}
		xrayState.clearCandidateRejection()
		db := database.GetDB()
		var blockedBuild atomic.Bool
		buildStarted := make(chan struct{}, 1)
		releaseBuild := make(chan struct{})
		const cb = "test:pause_inflight_build"
		if err := db.Callback().Query().After("gorm:query").Register(cb, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "settings" &&
				slices.Contains(tx.Statement.Vars, any("xrayTemplateConfig")) &&
				blockedBuild.CompareAndSwap(false, true) {
				buildStarted <- struct{}{}
				<-releaseBuild
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

		var buildErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			buildErr = svc.RestartXray(false)
		}()
		<-buildStarted

		// Commit a broken template and queue newer pending intent while Caller B still holds lock.
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", "{ broken"); err != nil {
			t.Fatal(err)
		}
		svc.SetToNeedRestartFrom(XrayOriginTrafficAccounting)
		paused.Store(false)
		entered = make(chan struct{}, 1)
		release = make(chan struct{})
		hook2 := func() {
			if paused.CompareAndSwap(false, true) {
				entered <- struct{}{}
				<-release
			}
		}
		beforeRestartLockAcquire.Store(&hook2)
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.ApplyPendingRestart()
		}()
		<-entered
		// Let Caller B finish its older build, then release Caller A to fail on the newer broken config.
		close(releaseBuild)
		close(release)
		wg.Wait()
		if buildErr != nil {
			t.Fatalf("older in-flight apply = %v, want nil", buildErr)
		}
		if trigger := pendingXrayRestart.Load(); trigger == nil || *trigger != XrayOriginTrafficAccounting {
			t.Fatalf("older apply suppressed re-arm of newer pending trigger: got %v", trigger)
		}
	})

	t.Run("wireguard peer revocation lifts build cooldown while add does not", func(t *testing.T) {
		clientSvc, _ := setupWireguardDeviceClient(t, "wg-revoke@fixture", 51921)
		resetXrayAdmissionGlobals(t)
		_, _ = setTestXrayClock(t, time.Unix(80_000, 0))
		xraySvc := &XrayService{}
		enterCooldown := func() {
			t.Helper()
			xrayState.clearBuildFailure()
			if err := (&SettingService{}).saveSetting("xrayTemplateConfig", "{ broken"); err != nil {
				t.Fatal(err)
			}
			if err := xraySvc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || errors.Is(err, ErrXrayCandidateDeferred) {
				t.Fatalf("seed failure = %v, want real error", err)
			}
		}

		// Non-revoking device addition must keep build cooldown active.
		enterCooldown()
		if err := clientSvc.AddWireguardDevice("wg-revoke@fixture", "Phone"); err != nil {
			t.Fatal(err)
		}
		if err := xraySvc.RestartXrayFrom(false, XrayOriginWatchdog); !errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("AddWireguardDevice lifted build cooldown: err=%v", err)
		}
		list, err := clientSvc.WireguardDevices("wg-revoke@fixture")
		if err != nil || len(list.Inbounds) == 0 || len(list.Inbounds[0].Devices) < 2 {
			t.Fatalf("WireguardDevices = %+v, err=%v", list, err)
		}
		devID := list.Inbounds[0].Devices[1].Id

		// Disabling a WireGuard device bumps configEpoch and lifts cooldown immediately.
		disabled := false
		if err := clientSvc.UpdateWireguardDevice("wg-revoke@fixture", devID, WireguardDevicePatch{Enable: &disabled}); err != nil {
			t.Fatal(err)
		}
		if err := xraySvc.RestartXrayFrom(false, XrayOriginWatchdog); errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatal("disabling WireGuard device stayed behind stale build cooldown")
		}

		// Deleting a WireGuard device bumps configEpoch and lifts cooldown immediately.
		enterCooldown()
		if err := clientSvc.DeleteWireguardDevice("wg-revoke@fixture", devID); err != nil {
			t.Fatal(err)
		}
		if err := xraySvc.RestartXrayFrom(false, XrayOriginWatchdog); errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatal("deleting WireGuard device stayed behind stale build cooldown")
		}
	})
}

func configHasSubstring(cfg *xray.Config, needle string) bool {
	if cfg == nil {
		return false
	}
	raw, err := json.Marshal(cfg)
	return err == nil && strings.Contains(string(raw), needle)
}

func TestInboundUpdateRevokesAccess(t *testing.T) {
	vless := func(enable bool) *model.Inbound {
		return &model.Inbound{Enable: enable, Protocol: model.VLESS}
	}
	alice := model.Client{Email: "alice@test", ID: "11111111-1111-4111-8111-111111111111", Enable: true}
	bob := model.Client{Email: "bob@test", ID: "22222222-2222-4222-8222-222222222222", Enable: true}
	legacy := model.Client{ID: "33333333-3333-4333-8333-333333333333", Enable: true}
	legacyVision := model.Client{ID: legacy.ID, Flow: "xtls-rprx-vision", Enable: true}
	disabled := model.Client{Email: "off@test", ID: "44444444-4444-4444-8444-444444444444", Enable: false}

	tests := []struct {
		name          string
		before, after *model.Inbound
		oldC, newC    []model.Client
		want          bool
	}{
		{name: "disabled before", before: vless(false), after: vless(false), oldC: []model.Client{alice}, want: false},
		{name: "inbound disabled", before: vless(true), after: vless(false), oldC: []model.Client{alice}, newC: []model.Client{alice}, want: true},
		{name: "protocol changed", before: vless(true), after: &model.Inbound{Enable: true, Protocol: model.Trojan}, oldC: []model.Client{alice}, newC: []model.Client{alice}, want: true},
		{name: "cosmetic client edit", before: vless(true), after: vless(true), oldC: []model.Client{alice}, newC: []model.Client{{Email: alice.Email, ID: alice.ID, Enable: true, Comment: "note"}}, want: false},
		{name: "appended addition", before: vless(true), after: vless(true), oldC: []model.Client{alice}, newC: []model.Client{alice, bob}, want: false},
		{name: "reordered unchanged", before: vless(true), after: vless(true), oldC: []model.Client{alice, bob}, newC: []model.Client{bob, alice}, want: false},
		{name: "removed disabled client", before: vless(true), after: vless(true), oldC: []model.Client{alice, disabled}, newC: []model.Client{alice}, want: false},
		{name: "removed enabled client", before: vless(true), after: vless(true), oldC: []model.Client{alice, bob}, newC: []model.Client{alice}, want: true},
		{name: "disabled enabled client", before: vless(true), after: vless(true), oldC: []model.Client{alice}, newC: []model.Client{{Email: alice.Email, ID: alice.ID, Enable: false}}, want: true},
		{name: "re-keyed enabled client", before: vless(true), after: vless(true), oldC: []model.Client{alice}, newC: []model.Client{{Email: alice.Email, ID: "99999999-9999-4999-8999-999999999999", Enable: true}}, want: true},
		{name: "legacy blank-email reordered", before: vless(true), after: vless(true), oldC: []model.Client{legacy, alice}, newC: []model.Client{alice, legacy}, want: false},
		{name: "legacy blank-email duplicate-key reordered", before: vless(true), after: vless(true), oldC: []model.Client{legacy, legacyVision}, newC: []model.Client{legacyVision, legacy}, want: false},
		{name: "legacy blank-email duplicate-key flow changed", before: vless(true), after: vless(true), oldC: []model.Client{legacy, legacyVision}, newC: []model.Client{legacy, {ID: legacy.ID, Flow: "other", Enable: true}}, want: true},
		{name: "legacy blank-email disabled", before: vless(true), after: vless(true), oldC: []model.Client{legacy}, newC: []model.Client{{ID: legacy.ID, Enable: false}}, want: true},
		{name: "legacy blank-email re-keyed", before: vless(true), after: vless(true), oldC: []model.Client{legacy}, newC: []model.Client{{ID: "88888888-8888-4888-8888-888888888888", Enable: true}}, want: true},
		{name: "legacy blank-email removed", before: vless(true), after: vless(true), oldC: []model.Client{legacy, alice}, newC: []model.Client{alice}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := inboundUpdateRevokesAccess(tc.before, tc.after, tc.oldC, tc.newC); got != tc.want {
				t.Fatalf("inboundUpdateRevokesAccess() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFailedLocalRevocationLiftsBuildCooldownAndRevokesCredential(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	for _, tc := range []struct {
		name            string
		withLiveRuntime bool
	}{
		{name: "no_push_and_runtimeFor_error", withLiveRuntime: false},
		{name: "failed_live_RemoveUser_and_DelInbound", withLiveRuntime: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbound, _ := setupDepletionCoreFixture(t, "revoke-disable@fixture")
			resetXrayAdmissionGlobals(t)
			if err := (&SettingService{}).saveSetting(restartOnDepletedKey, "false"); err != nil {
				t.Fatal(err)
			}
			_, _ = setTestXrayClock(t, time.Unix(90_000, 0))

			xraySvc := &XrayService{}
			if tc.withLiveRuntime {
				mgr := webruntime.NewManager(webruntime.LocalDeps{APIPort: xraySvc.GetXrayAPIPort})
				webruntime.SetManager(mgr)
				t.Cleanup(func() { webruntime.SetManager(nil) })
			} else {
				webruntime.SetManager(nil)
			}

			db := database.GetDB()
			var failDB atomic.Bool
			const cb = "test:revocation_transient_db_err"
			if err := db.Callback().Query().Before("gorm:query").Register(cb, func(tx *gorm.DB) {
				if failDB.Load() {
					tx.AddError(driver.ErrBadConn)
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

			inboundSvc := &InboundService{}
			clientSvc := &ClientService{}

			enterRecoveredBuildCooldown := func() {
				t.Helper()
				failDB.Store(true)
				err := xraySvc.RestartXrayFrom(false, XrayOriginWatchdog)
				failDB.Store(false)
				if !errors.Is(err, driver.ErrBadConn) {
					t.Fatalf("seed transient DB cooldown = %v, want driver.ErrBadConn", err)
				}
				xrayState.mu.Lock()
				xrayState.buildFailure.retryAt = xrayNow().Add(time.Minute)
				xrayState.mu.Unlock()
				if _, preBuild := XrayPreBuildDeferral(xraySvc.RestartXrayFrom(false, XrayOriginWatchdog)); !preBuild {
					t.Fatal("expected active pre-build cooldown after DB recovery")
				}
			}

			addLiveClient := func(email, id string) string {
				t.Helper()
				payload := &model.Inbound{Id: inbound.Id, Settings: clientsSettings(t, []model.Client{{Email: email, ID: id, Enable: true}})}
				if _, err := clientSvc.AddInboundClient(inboundSvc, payload); err != nil {
					t.Fatalf("seed client %s: %v", email, err)
				}
				if err := xraySvc.RestartXray(true); err != nil {
					t.Fatalf("apply seeded client %s: %v", email, err)
				}
				if !configHasSubstring(currentXrayProcess().GetConfig(), email) {
					t.Fatalf("running core does not serve seeded client %s", email)
				}
				var ib model.Inbound
				if err := db.First(&ib, inbound.Id).Error; err != nil {
					t.Fatal(err)
				}
				clients, err := ParseInboundSettingsClients(ib.Settings)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range clients {
					if c.Email == email {
						return c.ID
					}
				}
				t.Fatalf("stored client %s not found in inbound settings", email)
				return ""
			}

			// 1. Single-client disable with failed live RemoveUser lifts cooldown and drops credential.
			disableID := addLiveClient("single-disable@fixture", "11111111-1111-4111-8111-111111111111")
			enterRecoveredBuildCooldown()
			needRestart, err := clientSvc.UpdateInboundClient(inboundSvc, &model.Inbound{
				Id:       inbound.Id,
				Settings: clientsSettings(t, []model.Client{{Email: "single-disable@fixture", ID: disableID, Enable: false}}),
			}, "single-disable@fixture")
			if err != nil || !needRestart {
				t.Fatalf("UpdateInboundClient disable = (needRestart=%v, err=%v), want (true, nil)", needRestart, err)
			}
			xraySvc.SetToNeedRestart()
			xraySvc.ApplyPendingRestart()
			if configHasSubstring(currentXrayProcess().GetConfig(), "single-disable@fixture") {
				t.Fatal("disabled client remained authorized behind active build cooldown")
			}

			// 2. Credential rotation with failed live RemoveUser lifts cooldown and replaces old UUID.
			oldUUID := addLiveClient("rotate-cred@fixture", "22222222-2222-4222-8222-222222222222")
			const newUUID = "33333333-3333-4333-8333-333333333333"
			enterRecoveredBuildCooldown()
			needRestart, err = clientSvc.UpdateInboundClient(inboundSvc, &model.Inbound{
				Id:       inbound.Id,
				Settings: clientsSettings(t, []model.Client{{Email: "rotate-cred@fixture", ID: newUUID, Enable: true}}),
			}, "rotate-cred@fixture")
			if err != nil || !needRestart {
				t.Fatalf("UpdateInboundClient rotate = (needRestart=%v, err=%v), want (true, nil)", needRestart, err)
			}
			xraySvc.SetToNeedRestart()
			xraySvc.ApplyPendingRestart()
			cfg := currentXrayProcess().GetConfig()
			if configHasSubstring(cfg, oldUUID) || !configHasSubstring(cfg, newUUID) {
				t.Fatal("rotated credential was not applied during active build cooldown")
			}

			// 3. Single-client delete with failed live RemoveUser lifts cooldown and removes client.
			_ = addLiveClient("single-delete@fixture", "44444444-4444-4444-8444-444444444444")
			enterRecoveredBuildCooldown()
			needRestart, err = clientSvc.DelInboundClientByEmail(inboundSvc, inbound.Id, "single-delete@fixture", false, true)
			if err != nil || !needRestart {
				t.Fatalf("DelInboundClientByEmail = (needRestart=%v, err=%v), want (true, nil)", needRestart, err)
			}
			xraySvc.SetToNeedRestart()
			xraySvc.ApplyPendingRestart()
			if configHasSubstring(currentXrayProcess().GetConfig(), "single-delete@fixture") {
				t.Fatal("deleted client remained authorized behind active build cooldown")
			}

			// 4. Multi-inbound ClientService.Update disable with failed live RemoveUser lifts cooldown.
			multiUUID := addLiveClient("multi-disable@fixture", "55555555-5555-4555-8555-555555555555")
			rec, err := clientSvc.GetRecordByEmail(db, "multi-disable@fixture")
			if err != nil {
				t.Fatal(err)
			}
			enterRecoveredBuildCooldown()
			needRestart, err = clientSvc.Update(inboundSvc, rec.Id, model.Client{Email: "multi-disable@fixture", ID: multiUUID, Enable: false}, 0)
			if err != nil || !needRestart {
				t.Fatalf("ClientService.Update disable = (needRestart=%v, err=%v), want (true, nil)", needRestart, err)
			}
			xraySvc.SetToNeedRestart()
			xraySvc.ApplyPendingRestart()
			if configHasSubstring(currentXrayProcess().GetConfig(), "multi-disable@fixture") {
				t.Fatal("multi-inbound disabled client remained authorized behind active build cooldown")
			}

			// 5. Traffic-depletion RemoveUser and DisableInbound with restartOnDepleted=false lift cooldown.
			_ = addLiveClient("deplete-remove@fixture", "66666666-6666-4666-8666-666666666666")
			if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "deplete-remove@fixture").Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
			enterRecoveredBuildCooldown()
			batch := &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{action: trafficRemoveUser, inbound: *inbound, email: "deplete-remove@fixture"}}}
			if !inboundSvc.applyTrafficMutationBatch(batch) {
				t.Fatal("failed trafficRemoveUser did not request restart")
			}
			xraySvc.SetToNeedRestartFrom(XrayOriginTrafficAccounting)
			xraySvc.ApplyPendingRestart()
			if configHasSubstring(currentXrayProcess().GetConfig(), "deplete-remove@fixture") {
				t.Fatal("depleted client remained authorized behind active build cooldown")
			}

			// 6. Negative checks: non-revoking failures, unchanged settings, cosmetic edits, and non-egress node edits keep cooldown active.
			enterRecoveredBuildCooldown()
			addBatch := &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{action: trafficAddUser, inbound: *inbound, client: map[string]any{"email": "non-revoke@fixture", "id": "77777777-7777-4777-8777-777777777777"}}}}
			_ = inboundSvc.applyTrafficMutationBatch(addBatch)
			if _, preBuild := XrayPreBuildDeferral(xraySvc.RestartXrayFrom(false, XrayOriginWatchdog)); !preBuild {
				t.Fatal("ordinary AddUser failure lifted active build cooldown")
			}

			curTpl, err := (&SettingService{}).GetXrayConfigTemplate()
			if err != nil {
				t.Fatal(err)
			}
			if err := (&SettingService{}).saveSetting("xrayTemplateConfig", curTpl); err != nil {
				t.Fatal(err)
			}
			if _, preBuild := XrayPreBuildDeferral(xraySvc.RestartXrayFrom(false, XrayOriginWatchdog)); !preBuild {
				t.Fatal("saving unchanged xrayTemplateConfig lifted active build cooldown")
			}

			node := &model.Node{Name: "unchanged-egress", Address: "198.51.100.20", Port: 2053, Scheme: "https", ApiToken: "tok", Enable: true, OutboundTag: "direct"}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			nodeEdit := *node
			nodeEdit.Remark = "cosmetic-remark"
			if err := (&NodeService{}).Update(node.Id, &nodeEdit); err != nil {
				t.Fatal(err)
			}
			if _, preBuild := XrayPreBuildDeferral(xraySvc.RestartXrayFrom(false, XrayOriginWatchdog)); !preBuild {
				t.Fatal("cosmetic NodeService.Update with unchanged OutboundTag lifted active build cooldown")
			}

			var ibRow model.Inbound
			if err := db.First(&ibRow, inbound.Id).Error; err != nil {
				t.Fatal(err)
			}
			ibRow.Remark = "cosmetic-inbound-remark"
			if _, _, err := inboundSvc.UpdateInbound(&ibRow); err != nil {
				t.Fatal(err)
			}
			if _, preBuild := XrayPreBuildDeferral(xraySvc.RestartXrayFrom(false, XrayOriginWatchdog)); !preBuild {
				t.Fatal("cosmetic UpdateInbound remark edit lifted active build cooldown")
			}

			// 7. Repeated GetXrayConfig failure preserves unresolved revocation until convergence.
			repeatID := addLiveClient("repeat-fail@fixture", "88888888-8888-4888-8888-888888888888")
			enterRecoveredBuildCooldown()
			needRestart, err = clientSvc.UpdateInboundClient(inboundSvc, &model.Inbound{
				Id:       inbound.Id,
				Settings: clientsSettings(t, []model.Client{{Email: "repeat-fail@fixture", ID: repeatID, Enable: false}}),
			}, "repeat-fail@fixture")
			if err != nil || !needRestart {
				t.Fatalf("UpdateInboundClient repeat-fail = (needRestart=%v, err=%v), want (true, nil)", needRestart, err)
			}
			xraySvc.SetToNeedRestart()
			failDB.Store(true)
			xraySvc.ApplyPendingRestart()
			failDB.Store(false)
			xrayState.mu.RLock()
			newBF := xrayState.buildFailure
			xrayState.mu.RUnlock()
			if newBF == nil || !xrayNow().Before(newBF.retryAt) {
				t.Fatalf("expected active new buildFailure cooldown after repeated failure, got %+v", newBF)
			}
			if !configHasSubstring(currentXrayProcess().GetConfig(), "repeat-fail@fixture") {
				t.Fatal("failed build unexpectedly removed credential")
			}
			// DB recovered while the new cooldown is active; next pending tick must revoke immediately.
			xraySvc.ApplyPendingRestart()
			if configHasSubstring(currentXrayProcess().GetConfig(), "repeat-fail@fixture") {
				t.Fatal("unresolved revocation waited behind repeated build-failure cooldown")
			}
			if xrayState.hasUnresolvedRevocation(currentXrayProcess()) {
				t.Fatal("revocation obligation was not cleared after confirmed convergence")
			}
			// Ordinary non-revocation failure must retain bounded cooldown again.
			enterRecoveredBuildCooldown()

			// 8. A newer revocation committed during an older apply survives that apply's completion.
			newerID := addLiveClient("newer-revoke@fixture", "99999999-9999-4999-8999-999999999999")
			beforeOlderSeq := xrayApplySeq.Load()
			var pausedOlder atomic.Bool
			olderInBuild := make(chan struct{}, 1)
			releaseOlder := make(chan struct{})
			const pauseCB = "test:pause_older_apply_after_clients"
			if err := db.Callback().Query().After("gorm:query").Register(pauseCB, func(tx *gorm.DB) {
				if xrayApplySeq.Load() > beforeOlderSeq && tx.Statement != nil && tx.Statement.Table == "outbound_subscriptions" && pausedOlder.CompareAndSwap(false, true) {
					olderInBuild <- struct{}{}
					<-releaseOlder
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(pauseCB) })

			var olderErr error
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				olderErr = xraySvc.RestartXray(false)
			}()
			<-olderInBuild

			needRestart, err = clientSvc.UpdateInboundClient(inboundSvc, &model.Inbound{
				Id:       inbound.Id,
				Settings: clientsSettings(t, []model.Client{{Email: "newer-revoke@fixture", ID: newerID, Enable: false}}),
			}, "newer-revoke@fixture")
			if err != nil || !needRestart {
				t.Fatalf("concurrent UpdateInboundClient newer-revoke = (needRestart=%v, err=%v), want (true, nil)", needRestart, err)
			}
			xraySvc.SetToNeedRestart()
			close(releaseOlder)
			wg.Wait()
			if olderErr != nil {
				t.Fatalf("older apply failed unexpectedly: %v", olderErr)
			}
			if !xrayState.hasUnresolvedRevocation(currentXrayProcess()) {
				t.Fatal("older apply completion cleared a newer revocation")
			}
			// Fail the next build to arm a fresh cooldown, recover DB, and confirm immediate revocation.
			failDB.Store(true)
			xraySvc.ApplyPendingRestart()
			failDB.Store(false)
			xraySvc.ApplyPendingRestart()
			if configHasSubstring(currentXrayProcess().GetConfig(), "newer-revoke@fixture") {
				t.Fatal("newer revocation did not survive older apply completion across cooldown")
			}
			if xrayState.hasUnresolvedRevocation(currentXrayProcess()) {
				t.Fatal("newer revocation was not cleared after convergence")
			}

			// 9. Full FromNodeSync UpdateInbound client removal survives repeated build failure while cosmetic edit does not mark revocation.
			_ = addLiveClient("sync-remove@fixture", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
			syncSvc := &InboundService{FromNodeSync: true}
			var syncRow model.Inbound
			if err := db.First(&syncRow, inbound.Id).Error; err != nil {
				t.Fatal(err)
			}
			syncRow.Remark = "sync-cosmetic-remark"
			if _, _, err := syncSvc.UpdateInbound(&syncRow); err != nil {
				t.Fatalf("cosmetic FromNodeSync UpdateInbound: %v", err)
			}
			if xrayState.hasUnresolvedRevocation(currentXrayProcess()) {
				t.Fatal("cosmetic FromNodeSync UpdateInbound marked unresolved revocation")
			}

			if err := db.First(&syncRow, inbound.Id).Error; err != nil {
				t.Fatal(err)
			}
			syncClients, err := ParseInboundSettingsClients(syncRow.Settings)
			if err != nil {
				t.Fatal(err)
			}
			keptClients := make([]model.Client, 0, len(syncClients))
			for _, c := range syncClients {
				if c.Email != "sync-remove@fixture" {
					keptClients = append(keptClients, c)
				}
			}
			syncRow.Settings = clientsSettings(t, keptClients)
			_, needRestart, err = syncSvc.UpdateInbound(&syncRow)
			if err != nil || !needRestart {
				t.Fatalf("FromNodeSync UpdateInbound revoke = (needRestart=%v, err=%v), want (true, nil)", needRestart, err)
			}
			if !xrayState.hasUnresolvedRevocation(currentXrayProcess()) {
				t.Fatal("FromNodeSync UpdateInbound revocation fallback did not mark unresolved revocation")
			}
			xraySvc.SetToNeedReconcile()
			failDB.Store(true)
			xraySvc.ApplyPendingRestart()
			failDB.Store(false)
			xrayState.mu.RLock()
			syncBF := xrayState.buildFailure
			xrayState.mu.RUnlock()
			if syncBF == nil || !xrayNow().Before(syncBF.retryAt) {
				t.Fatalf("expected active cooldown after failed build, got %+v", syncBF)
			}
			if !configHasSubstring(currentXrayProcess().GetConfig(), "sync-remove@fixture") {
				t.Fatal("failed build unexpectedly removed sync-remove@fixture")
			}
			xraySvc.ApplyPendingRestart()
			if configHasSubstring(currentXrayProcess().GetConfig(), "sync-remove@fixture") {
				t.Fatal("FromNodeSync UpdateInbound revocation waited behind active build cooldown")
			}
			if xrayState.hasUnresolvedRevocation(currentXrayProcess()) {
				t.Fatal("FromNodeSync revocation obligation was not cleared after convergence")
			}

			// trafficDisableInbound failure lifts cooldown and removes the disabled inbound from running config.
			if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
			disableBatch := &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{action: trafficDisableInbound, inbound: *inbound}}}
			if !inboundSvc.applyTrafficMutationBatch(disableBatch) {
				t.Fatal("failed trafficDisableInbound did not request restart")
			}
			xraySvc.SetToNeedRestartFrom(XrayOriginTrafficAccounting)
			xraySvc.ApplyPendingRestart()
			if configHasSubstring(currentXrayProcess().GetConfig(), inbound.Tag) {
				t.Fatal("disabled inbound remained served behind active build cooldown")
			}
		})
	}
}

func TestDirectRestartXrayRecoversFromFirstTransientBuildFailureAndRespectsStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	setupDepletionCoreFixture(t, "direct-recover@fixture")
	resetXrayAdmissionGlobals(t)
	clockNanos, advance := setTestXrayClock(t, time.Unix(100_000, 0))
	svc := &XrayService{}
	if err := (&XraySettingService{}).SaveXraySetting(minimalValidXrayTemplate); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("seed running core: %v", err)
	}
	before := currentXrayProcess()

	const debugTemplate = `{"log":{"loglevel":"debug"},"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService"]},"inbounds":[{"tag":"api","listen":"127.0.0.1","protocol":"dokodemo-door","settings":{"address":"127.0.0.1"}}],"outbounds":[{"tag":"direct","protocol":"freedom","settings":{}}],"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},"stats":{},"policy":{"levels":{"0":{"statsUserDownlink":true,"statsUserUplink":true}},"system":{"statsInboundDownlink":true,"statsInboundUplink":true}}}`
	if err := (&XraySettingService{}).SaveXraySetting(debugTemplate); err != nil {
		t.Fatal(err)
	}

	db := database.GetDB()
	var failDB atomic.Bool
	failDB.Store(true)
	var dbQueries atomic.Int32
	const cb = "test:direct_restart_transient_db_err"
	if err := db.Callback().Query().Before("gorm:query").Register(cb, func(tx *gorm.DB) {
		dbQueries.Add(1)
		if failDB.Load() {
			tx.AddError(driver.ErrBadConn)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

	// First direct RestartXray(false) hits a real transient build error and arms reconcile-only.
	if err := svc.RestartXray(false); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("first direct RestartXray(false) = %v, want driver.ErrBadConn", err)
	}
	if !isNeedXrayReconcile.Load() || pendingXrayRestart.Load() != nil {
		t.Fatalf("after first direct build failure: reconcile=%v pending=%v, want reconcile-only", isNeedXrayReconcile.Load(), pendingXrayRestart.Load())
	}

	// DB recovers with no second user request; ApplyPendingRestart defers until retryAt, then applies debug template.
	failDB.Store(false)
	dbQueries.Store(0)
	advance(500 * time.Millisecond)
	svc.ApplyPendingRestart()
	if dbQueries.Load() != 0 || !isNeedXrayReconcile.Load() {
		t.Fatalf("before retryAt: queries=%d reconcile=%v, want 0 and true", dbQueries.Load(), isNeedXrayReconcile.Load())
	}
	xrayState.mu.RLock()
	retryAt := xrayState.buildFailure.retryAt
	xrayState.mu.RUnlock()
	clockNanos.Store(retryAt.UnixNano())
	svc.ApplyPendingRestart()
	after := currentXrayProcess()
	if after == nil || after == before || !after.IsRunning() || isNeedXrayReconcile.Load() {
		t.Fatalf("automatic recovery did not apply saved template: sameProc=%v running=%v reconcile=%v", after == before, after != nil && after.IsRunning(), isNeedXrayReconcile.Load())
	}
	if !strings.Contains(string(after.GetConfig().LogConfig), `"debug"`) {
		t.Fatalf("recovered core config did not contain saved debug loglevel: %s", string(after.GetConfig().LogConfig))
	}

	// Concurrent StopXray across the check/re-arm boundary suppresses stale reconcile re-arm.
	var paused atomic.Bool
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	hook := func() {
		if paused.CompareAndSwap(false, true) {
			entered <- struct{}{}
			<-release
		}
	}
	prevHook := beforeRestartLockAcquire.Swap(&hook)
	t.Cleanup(func() { beforeRestartLockAcquire.Store(prevHook) })

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = svc.RestartXray(false)
	}()
	<-entered
	if err := svc.StopXray(); err != nil {
		t.Fatalf("StopXray during paused direct apply: %v", err)
	}
	failDB.Store(true)
	close(release)
	wg.Wait()
	failDB.Store(false)
	if isNeedXrayReconcile.Load() || pendingXrayRestart.Load() != nil || !isManuallyStopped.Load() {
		t.Fatalf("stopped direct apply resurrected intent: reconcile=%v pending=%v stopped=%v", isNeedXrayReconcile.Load(), pendingXrayRestart.Load(), isManuallyStopped.Load())
	}
}
