package service

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	routercommand "github.com/xtls/xray-core/app/router/command"
	statscommand "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func waitForTestProcessAPIPort(t *testing.T, proc *xray.Process, port int) {
	t.Helper()
	if port <= 0 {
		return
	}
	done := proc.Done()
	deadline := time.NewTimer(xrayStartupReadinessTimeout)
	defer deadline.Stop()
	delay := xrayStartupPollInitial
	var lastErr error
	diag := func() string {
		res := sanitizeXrayDiagnostic(proc.GetResult())
		var pErr, oErr string
		if err := proc.GetErr(); err != nil {
			pErr = sanitizeXrayDiagnostic(err.Error())
		}
		if lastErr != nil {
			oErr = sanitizeXrayDiagnostic(lastErr.Error())
		}
		return fmt.Sprintf("result=%q err=%q ownershipErr=%q", res, pErr, oErr)
	}
	for {
		select {
		case <-done:
			t.Fatalf("fake core (pid=%d) exited before binding TCP API port %d (%s)", proc.PID(), port, diag())
		case <-deadline.C:
			t.Fatalf("fake core (pid=%d) did not bind TCP API port %d (%s)", proc.PID(), port, diag())
		default:
		}
		sockets, err := xray.ProcessListeningSockets(proc.PID())
		if err == nil {
			for _, s := range sockets {
				if s.Listening && (s.Network == "tcp" || s.Network == "tcp6") && int(s.LocalPort) == port {
					return
				}
			}
			lastErr = nil
		} else {
			lastErr = err
		}
		poll := time.NewTimer(delay)
		select {
		case <-done:
			poll.Stop()
			t.Fatalf("fake core (pid=%d) exited before binding TCP API port %d (%s)", proc.PID(), port, diag())
		case <-deadline.C:
			poll.Stop()
			t.Fatalf("fake core (pid=%d) did not bind TCP API port %d (%s)", proc.PID(), port, diag())
		case <-poll.C:
		}
		delay = min(delay*2, xrayStartupPollMax)
	}
}

type stubXrayStatsServer struct {
	statscommand.UnimplementedStatsServiceServer
}

func (stubXrayStatsServer) GetUsersStats(context.Context, *statscommand.GetUsersStatsRequest) (*statscommand.GetUsersStatsResponse, error) {
	return &statscommand.GetUsersStatsResponse{
		Users: []*statscommand.UserStat{{
			Email: "alice@example.test",
			Ips:   []*statscommand.OnlineIPEntry{{Ip: "203.0.113.10", LastSeen: 1}},
		}},
	}, nil
}

type stubXrayRoutingServer struct {
	routercommand.UnimplementedRoutingServiceServer
	onBalancerInfo func(ctx context.Context, req *routercommand.GetBalancerInfoRequest)
}

func (s stubXrayRoutingServer) GetBalancerInfo(ctx context.Context, req *routercommand.GetBalancerInfoRequest) (*routercommand.GetBalancerInfoResponse, error) {
	if s.onBalancerInfo != nil {
		s.onBalancerInfo(ctx, req)
	}
	return &routercommand.GetBalancerInfoResponse{
		Balancer: &routercommand.BalancerMsg{
			Override:        &routercommand.OverrideInfo{Target: "direct"},
			PrincipleTarget: &routercommand.PrincipleTargetInfo{Tag: []string{"direct"}},
		},
	}, nil
}

func (stubXrayRoutingServer) OverrideBalancerTarget(context.Context, *routercommand.OverrideBalancerTargetRequest) (*routercommand.OverrideBalancerTargetResponse, error) {
	return &routercommand.OverrideBalancerTargetResponse{}, nil
}

func (stubXrayRoutingServer) TestRoute(context.Context, *routercommand.TestRouteRequest) (*routercommand.RoutingContext, error) {
	return &routercommand.RoutingContext{OutboundTag: "direct"}, nil
}

func TestXrayServiceAPIMutexConcurrentCallsRaceFree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen gRPC: %v", err)
	}
	srv := grpc.NewServer()
	statscommand.RegisterStatsServiceServer(srv, stubXrayStatsServer{})
	routercommand.RegisterRoutingServiceServer(srv, stubXrayRoutingServer{})
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)

	port := freeLoopbackPort(t)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.11.9", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &xray.Config{
		InboundConfigs:  []xray.InboundConfig{{Tag: "api", Port: port, Protocol: "dokodemo-door"}},
		OutboundConfigs: json_util.RawMessage(`[{"tag":"direct","protocol":"freedom"}]`),
	}
	proc := xray.NewTestProcess(cfg, filepath.Join(t.TempDir(), "config.json"))
	if err := proc.Start(); err != nil {
		t.Fatalf("proc.Start: %v", err)
	}
	t.Cleanup(func() { _ = proc.Stop() })
	waitForTestProcessAPIPort(t, proc, port)
	restore := SetXrayProcessForTest(proc)
	t.Cleanup(func() {
		lock.Lock()
		if balancerOverrides.process == proc {
			balancerOverrides = balancerOverrideSet{}
		}
		lock.Unlock()
		restore()
	})

	svc := &XrayService{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(4)
		go func() {
			defer wg.Done()
			users, ok, err := svc.GetOnlineUsers()
			if err != nil || !ok || len(users) != 1 || users[0].Email != "alice@example.test" {
				t.Errorf("GetOnlineUsers() = (%v, %v, %v), want 1 user without error", users, ok, err)
			}
		}()
		go func() {
			defer wg.Done()
			statuses, err := svc.GetBalancersStatus([]string{"b1"})
			if err != nil || len(statuses) != 1 || !statuses[0].Running {
				t.Errorf("GetBalancersStatus() = (%+v, %v), want running balancer", statuses, err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := svc.OverrideBalancer("b1", "direct"); err != nil {
				t.Errorf("OverrideBalancer() error = %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			res, err := svc.TestRoute(xray.RouteTestRequest{IP: "203.0.113.10", Port: 443})
			if err != nil || res == nil || !res.Matched || res.OutboundTag != "direct" {
				t.Errorf("TestRoute() = (%+v, %v), want matched direct", res, err)
			}
		}()
	}
	wg.Wait()
}

func TestGetBalancersStatusStallDoesNotBlockOverrideBalancer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen gRPC: %v", err)
	}
	srv := grpc.NewServer()
	routercommand.RegisterRoutingServiceServer(srv, stubXrayRoutingServer{
		onBalancerInfo: func(ctx context.Context, _ *routercommand.GetBalancerInfoRequest) {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
			}
		},
	})
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() {
		releaseAll()
		srv.Stop()
	})

	port := freeLoopbackPort(t)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.11.9", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &xray.Config{
		InboundConfigs:  []xray.InboundConfig{{Tag: "api", Port: port, Protocol: "dokodemo-door"}},
		OutboundConfigs: json_util.RawMessage(`[{"tag":"direct","protocol":"freedom"}]`),
	}
	proc := xray.NewTestProcess(cfg, filepath.Join(t.TempDir(), "config.json"))
	if err := proc.Start(); err != nil {
		t.Fatalf("proc.Start: %v", err)
	}
	t.Cleanup(func() { _ = proc.Stop() })
	waitForTestProcessAPIPort(t, proc, port)
	restore := SetXrayProcessForTest(proc)
	t.Cleanup(func() {
		lock.Lock()
		if balancerOverrides.process == proc {
			balancerOverrides = balancerOverrideSet{}
		}
		lock.Unlock()
		restore()
	})
	// LIFO cleanup: release any stalled RPC first so lifecycle teardown cannot wait on it.
	t.Cleanup(releaseAll)

	svc := &XrayService{}
	statusDone := make(chan error, 1)
	go func() {
		statuses, err := svc.GetBalancersStatus([]string{"b1", "b2", "b3"})
		if err == nil && len(statuses) != 3 {
			statusDone <- os.ErrInvalid
			return
		}
		statusDone <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for GetBalancersStatus to reach GetBalancerInfo RPC")
	}

	// While GetBalancersStatus is stalled inside its per-tag RPC loop,
	// OverrideBalancer (which holds the global lifecycle lock) and subsequent
	// lifecycle lock acquisitions must complete promptly without waiting on it.
	overrideDone := make(chan error, 1)
	go func() {
		overrideDone <- svc.OverrideBalancer("b1", "direct")
	}()
	select {
	case err := <-overrideDone:
		if err != nil {
			t.Fatalf("OverrideBalancer while GetBalancersStatus stalled: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OverrideBalancer was blocked behind stalled GetBalancersStatus RPC")
	}

	// Verify the global lifecycle lock is immediately acquirable while the
	// status RPC is still blocked, and confirm the override was recorded under it.
	if !lock.TryLock() {
		t.Fatal("global Xray lifecycle lock remained held while GetBalancersStatus was stalled")
	}
	gotOverride := balancerOverrides.targets["b1"]
	lock.Unlock()
	if gotOverride != "direct" {
		t.Fatalf("recorded balancer override for b1 = %q, want %q", gotOverride, "direct")
	}

	releaseAll()
	select {
	case err := <-statusDone:
		if err != nil {
			t.Fatalf("GetBalancersStatus after release: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("GetBalancersStatus did not finish after releasing RPC")
	}
}

func TestRestartXray_SkipsUnchangedConfigEvenWhenPendingRestartArmed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	setupSettingTestDB(t)
	useFreeXrayAPIPort(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.11.9", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	first := startFakeCore(t)

	stopped := isManuallyStopped.Swap(false)
	pending := pendingXrayRestart.Swap(nil)
	reconcile := isNeedXrayReconcile.Swap(false)
	depletion := pendingXraySessionDrop.Swap(false)
	t.Cleanup(func() {
		isManuallyStopped.Store(stopped)
		pendingXrayRestart.Store(pending)
		isNeedXrayReconcile.Store(reconcile)
		pendingXraySessionDrop.Store(depletion)
	})

	svc := &XrayService{}

	t.Run("dropSessions false keeps unchanged core and preserves pending flag", func(t *testing.T) {
		const stale = "stale apply failure: address already in use"
		xrayState.setMismatchCause(stale)
		svc.SetToNeedRestartFrom(XrayOriginConfigChange)
		if err := svc.restartXrayFrom(false, XrayOriginPendingRestart, XrayOriginConfigChange, false); err != nil {
			t.Fatalf("restartXrayFrom: %v", err)
		}
		if currentXrayProcess() != first || !first.IsRunning() {
			t.Fatal("unchanged config restarted the running core because pendingXrayRestart was set")
		}
		if reason := (&XrayService{}).GetHeldBackConfig(); reason != "" {
			t.Fatalf("held-back reason %q survived the unchanged-config path of restartXrayFrom", reason)
		}
		if trigger := pendingXrayRestart.Load(); trigger == nil || *trigger != XrayOriginConfigChange {
			t.Fatalf("pendingXrayRestart = %v, want %q preserved for next tick", trigger, XrayOriginConfigChange)
		}
	})

	t.Run("dropSessions true still replaces unchanged core", func(t *testing.T) {
		pendingXrayRestart.Store(nil)
		if err := svc.restartXrayFrom(false, XrayOriginClientDepletion, "", true); err != nil {
			t.Fatalf("restartXrayFrom(dropSessions=true): %v", err)
		}
		replaced := currentXrayProcess()
		if replaced == nil || replaced == first || first.IsRunning() || !replaced.IsRunning() {
			t.Fatal("dropSessions=true did not replace the running core")
		}
	})
}
