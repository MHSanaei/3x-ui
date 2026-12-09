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

func TestXrayCandidateRetryIsBoundedAndIsolatedByRevision(t *testing.T) {
	lifecycle := &xrayLifecycle{}
	now := time.Unix(1000, 0)
	config := &xray.Config{}
	for range 10 {
		lifecycle.rejectCandidate(config, 5, false, now)
	}
	if !lifecycle.deferCandidate(config, 5, false, now.Add(59*time.Second)) ||
		lifecycle.deferCandidate(config, 5, false, now.Add(time.Minute)) {
		t.Fatal("retries should be limited by a capped cooldown")
	}
	lifecycle.rejectCandidate(config, 5, true, now)
	if !lifecycle.deferCandidate(config, 5, true, now.Add(time.Hour)) ||
		lifecycle.deferCandidate(config, 6, true, now) ||
		lifecycle.deferCandidate(&xray.Config{DNSConfig: []byte(`{}`)}, 5, true, now) {
		t.Fatal("only an unchanged rejected candidate should be held behind a restored core")
	}
}
