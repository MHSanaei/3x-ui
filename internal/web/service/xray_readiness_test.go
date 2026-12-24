package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestXrayReadinessProbeReasonKeepsCurrentEvidence(t *testing.T) {
	ownership := xrayReadinessProbeReason("", xray.ErrXrayEndpointOwnership)
	if !strings.Contains(ownership, "ownership could not be verified") {
		t.Fatalf("ownership failure = %q", ownership)
	}
	for _, err := range []error{
		context.DeadlineExceeded,
		status.Error(codes.DeadlineExceeded, "local timeout"),
		status.Error(codes.Unavailable, "handshake not complete"),
	} {
		if got := xrayReadinessProbeReason(ownership, err); got != ownership {
			t.Errorf("ambiguous transport failure replaced ownership evidence: %q", got)
		}
	}
	rpc := xrayReadinessProbeReason(ownership, status.Error(codes.PermissionDenied, "private RPC detail"))
	if rpc != "API readiness probe failed (PermissionDenied)" {
		t.Fatalf("verified RPC failure = %q", rpc)
	}
	if got := xrayReadinessProbeReason(rpc, context.DeadlineExceeded); strings.Contains(got, "ownership") {
		t.Fatalf("stale ownership evidence returned: %q", got)
	}
}

type fakeProbeStatsServer struct {
	statsService.UnimplementedStatsServiceServer
}

func (fakeProbeStatsServer) GetSysStats(context.Context, *statsService.SysStatsRequest) (*statsService.SysStatsResponse, error) {
	return &statsService.SysStatsResponse{Uptime: 1}, nil
}

func setupStageBReadinessFixture(t *testing.T, script string) (*XrayService, int) {
	t.Helper()
	setupConflictDB(t)
	resetXrayAdmissionGlobals(t)
	binDir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binDir)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", minimalValidXrayTemplate); err != nil {
		t.Fatal(err)
	}
	useFreeXrayAPIPort(t)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	cfg, err := svc.GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	apiPort := parseXrayAPISpec(cfg).port
	restore := SetXrayProcessForTest(nil)
	origDropPending := pendingXraySessionDrop.Load()
	origDropReq := sessionDropRequestedGen.Load()
	origDropCov := sessionDropCoveredGen.Load()
	origDropProc := pendingDropProcess.Load()
	t.Cleanup(func() {
		if child := xrayState.launchingProcess(); child != nil {
			_ = child.Stop()
			xrayState.clearLaunching(child)
		}
		if stuck := xrayState.stopUnconfirmedProcess(); stuck != nil {
			_ = stuck.Stop()
			xrayState.clearStopUnconfirmed(stuck)
		}
		if p := currentXrayProcess(); p != nil {
			_ = p.Stop()
		}
		sessionDropMu.Lock()
		pendingXraySessionDrop.Store(origDropPending)
		sessionDropRequestedGen.Store(origDropReq)
		sessionDropCoveredGen.Store(origDropCov)
		pendingDropProcess.Store(origDropProc)
		sessionDropMu.Unlock()
		isManuallyStopped.Store(false)
		restore()
	})
	return svc, apiPort
}

func waitForFileBarrier(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("barrier file %s did not appear within %s", path, timeout)
}

func TestStartupDoesNotPublishBeforeReadinessAndRejectsAliveButUnreadyChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	t.Run("normal start does not publish child before verified readiness", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		release := filepath.Join(t.TempDir(), "release")
		script := fmt.Sprintf(`#!/bin/sh
case "$*" in
-version) echo 'Xray 26.10.21 (fake)' ;;
'run -test -c '*) exit 0 ;;
'-c '*)
  : > %q
  while [ ! -e %q ]; do sleep 0.01; done
  exit 23
  ;;
*) exit 99 ;;
esac
`, started, release)
		svc, _ := setupStageBReadinessFixture(t, script)
		t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })

		errCh := make(chan error, 1)
		go func() { errCh <- svc.RestartXray(true) }()
		waitForFileBarrier(t, started, 5*time.Second)

		if published := currentXrayProcess(); published != nil {
			_ = os.WriteFile(release, nil, 0o600)
			<-errCh
			t.Fatalf("unverified launching child was published early as currentXrayProcess (apiPort=%d)", published.GetAPIPort())
		}
		if xrayState.launchingProcess() == nil {
			t.Fatal("launching child was not tracked in xrayState.launching before readiness")
		}
		_ = os.WriteFile(release, nil, 0o600)
		if err := <-errCh; err == nil {
			t.Fatal("failed launching child succeeded")
		}
	})

	t.Run("alive-but-unready child without API or listeners is rejected and reaped", func(t *testing.T) {
		prevTimeout := xrayStartupReadinessTimeout
		xrayStartupReadinessTimeout = 400 * time.Millisecond
		t.Cleanup(func() { xrayStartupReadinessTimeout = prevTimeout })
		// Stays alive past the old 250ms CheckStartup window without opening API or listeners.
		script := "#!/bin/sh\ncase \"$*\" in\n-version) echo 'Xray 26.10.21 (fake)' ;;\n'run -test -c '*) exit 0 ;;\n'-c '*) exec sleep 60 ;;\n*) exit 99 ;;\nesac\n"
		svc, _ := setupStageBReadinessFixture(t, script)

		if err := svc.RestartXray(true); err == nil {
			t.Fatal("alive-but-unready child without API/listeners was reported ready")
		}
		if svc.IsXrayRunning() || currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
			t.Fatal("unready child remained published or unreaped after startup failure")
		}
	})
}

func TestStartupReadinessVariantsAndForeignAPISpoofing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}

	t.Run("delayed API readiness succeeds within deadline", func(t *testing.T) {
		t.Setenv("TESTXRAY_DELAY_MS", "150")
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
		if err := svc.RestartXray(true); err != nil {
			t.Fatalf("delayed ready child failed: %v", err)
		}
		if !svc.IsXrayRunning() || currentXrayProcess() == nil {
			t.Fatal("verified delayed child was not published")
		}
	})

	t.Run("delayed exit fails promptly before readiness timeout", func(t *testing.T) {
		prevTimeout := xrayStartupReadinessTimeout
		xrayStartupReadinessTimeout = 3 * time.Second
		t.Cleanup(func() { xrayStartupReadinessTimeout = prevTimeout })
		t.Setenv("TESTXRAY_NO_API", "1")
		t.Setenv("TESTXRAY_EXIT_AFTER_MS", "120")
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))

		start := time.Now()
		err := svc.RestartXray(true)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("exiting child reported ready")
		}
		if elapsed > 2*time.Second {
			t.Fatalf("delayed exit waited %s instead of canceling promptly on child exit", elapsed)
		}
		if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
			t.Fatal("exited child remained tracked")
		}
	})

	t.Run("missing configured inbound listener is rejected and reaped", func(t *testing.T) {
		prevTimeout := xrayStartupReadinessTimeout
		xrayStartupReadinessTimeout = 450 * time.Millisecond
		t.Cleanup(func() { xrayStartupReadinessTimeout = prevTimeout })
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
		seedInboundConflict(t, "skip-me", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
			`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
		t.Setenv("TESTXRAY_SKIP_LISTENER_TAG", "skip-me")

		err := svc.RestartXray(true)
		if err == nil || !strings.Contains(err.Error(), "skip-me") {
			t.Fatalf("missing listener error = %v, want diagnostic naming skip-me", err)
		}
		if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
			t.Fatal("child missing expected listener remained published or unreaped")
		}
	})

	t.Run("foreign process serving valid gRPC API on API port is rejected", func(t *testing.T) {
		prevTimeout := xrayStartupReadinessTimeout
		xrayStartupReadinessTimeout = 450 * time.Millisecond
		t.Cleanup(func() { xrayStartupReadinessTimeout = prevTimeout })
		script := "#!/bin/sh\ncase \"$*\" in\n-version) echo 'Xray 26.10.21 (fake)' ;;\n'run -test -c '*) exit 0 ;;\n'-c '*) exec sleep 60 ;;\n*) exit 99 ;;\nesac\n"
		svc, apiPort := setupStageBReadinessFixture(t, script)

		ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", apiPort))
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer()
		statsService.RegisterStatsServiceServer(srv, fakeProbeStatsServer{})
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(srv.Stop)

		err = svc.RestartXray(true)
		if err == nil {
			t.Fatal("foreign gRPC API listener spoofed child readiness")
		}
		if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
			t.Fatal("spoofed child remained published or unreaped")
		}
	})
}

func TestFailedStopRetainsExactLaunchingChildAndBlocksDuplicateLaunch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	prevTimeout := xrayStartupReadinessTimeout
	xrayStartupReadinessTimeout = 250 * time.Millisecond
	t.Cleanup(func() { xrayStartupReadinessTimeout = prevTimeout })

	launches := filepath.Join(t.TempDir(), "launches")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
-version) echo 'Xray 26.10.21 (fake)' ;;
'run -test -c '*) exit 0 ;;
'-c '*)
  echo x >> %q
  exec sleep 60
  ;;
*) exit 99 ;;
esac
`, launches)
	svc, _ := setupStageBReadinessFixture(t, script)

	var blockStop atomic.Bool
	blockStop.Store(true)
	svc.stopCore = func(p *xray.Process) error {
		if blockStop.Load() {
			return errors.New("simulated stop failure")
		}
		return p.Stop()
	}

	if err := svc.RestartXray(true); err == nil {
		t.Fatal("unready child with failed stop unexpectedly succeeded")
	}
	stuck := xrayState.launchingProcess()
	if stuck == nil || !stuck.IsRunning() {
		t.Fatal("exact live failed launching child was not retained")
	}
	if svc.IsXrayRunning() || currentXrayProcess() != nil {
		t.Fatal("unreaped failed child was exposed as running/published")
	}
	// Failed-stop cleanup must remain urgent even when a build cooldown is active.
	xrayState.recordBuildFailure(errors.New("transient"), database.ConnectionGeneration(), 0, xrayNow())
	if !xrayState.urgentLifecycleState(currentXrayProcess()) {
		t.Fatal("unreaped launching child did not bypass build cooldown")
	}

	// Retries must attempt to reap stuck and never spawn a second child.
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("second RestartXray succeeded while prior launching child was unreaped")
	}
	svc.SetToNeedRestart()
	svc.ApplyPendingRestart()
	raw, err := os.ReadFile(launches)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(strings.Fields(string(raw))); got != 1 {
		t.Fatalf("launch count while unreaped = %d, want 1", got)
	}
	if xrayState.launchingProcess() != stuck {
		t.Fatal("reap retry lost reference to exact live launching child")
	}

	// Allow stop: reap clears launching and next healthy binary launches cleanly.
	blockStop.Store(false)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("26.10.21", true)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("RestartXray after stop unblocked: %v", err)
	}
	if stuck.IsRunning() {
		t.Fatal("previous stuck launching child was not reaped")
	}
	if xrayState.launchingProcess() != nil || currentXrayProcess() == nil || !svc.IsXrayRunning() {
		t.Fatal("reaped replacement did not publish cleanly")
	}
}

func TestStartFencedPostLaunchErrorReapsChildAndRetainsOnFailedStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	cfg, err := svc.GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("post-launch fence error stops and reaps child", func(t *testing.T) {
		cand := xray.NewProcess(cfg)
		auth := xrayLaunchAuthority{stopSeq: xrayState.currentStopSeq(), generation: database.ConnectionGeneration()}
		stopFailed, _, startErr := svc.startAndVerifyCandidate(cand, false, func(launch func() error) error {
			if err := launch(); err != nil {
				return err
			}
			return errors.New("post-launch fence failure")
		}, nil, auth)
		if stopFailed || startErr == nil {
			t.Fatalf("startAndVerifyCandidate = (stopFailed=%v, err=%v), want (false, error)", stopFailed, startErr)
		}
		if cand.IsRunning() || xrayState.launchingProcess() != nil {
			t.Fatal("post-launch fence failure leaked a live launching child")
		}
	})

	t.Run("post-launch fence error with failed stop retains exact live child", func(t *testing.T) {
		cand := xray.NewProcess(cfg)
		svc.stopCore = func(*xray.Process) error { return errors.New("refuse stop") }
		t.Cleanup(func() {
			svc.stopCore = nil
			_ = cand.Stop()
			xrayState.clearLaunching(cand)
		})
		auth := xrayLaunchAuthority{stopSeq: xrayState.currentStopSeq(), generation: database.ConnectionGeneration()}
		stopFailed, _, startErr := svc.startAndVerifyCandidate(cand, false, func(launch func() error) error {
			if err := launch(); err != nil {
				return err
			}
			return errors.New("post-launch fence failure")
		}, nil, auth)
		if !stopFailed || startErr == nil {
			t.Fatalf("startAndVerifyCandidate = (stopFailed=%v, err=%v), want (true, error)", stopFailed, startErr)
		}
		if !cand.IsRunning() || xrayState.launchingProcess() != cand {
			t.Fatal("exact live child was not retained after failed post-launch stop")
		}
	})
}

func TestStartupBarriersCancelAndPreventStalePublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}

	startDelayed := func(t *testing.T, svc *XrayService, started string) <-chan error {
		t.Helper()
		errCh := make(chan error, 1)
		go func() { errCh <- svc.RestartXray(true) }()
		waitForFileBarrier(t, started, 5*time.Second)
		return errCh
	}

	t.Run("manual StopXray cancels startup promptly and concurrent force cannot erase newer stop", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		t.Setenv("TESTXRAY_DELAY_MS", "2000")
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart("26.10.21", true, fmt.Sprintf(`: > %q`, started)))

		errCh := startDelayed(t, svc, started)
		// Queue a concurrent RestartXray(true) that captured an earlier stopSeq before StopXray.
		forceEntered := make(chan struct{})
		releaseForce := make(chan struct{})
		var forceOnce atomic.Bool
		hook := func() {
			if forceOnce.CompareAndSwap(false, true) {
				close(forceEntered)
				<-releaseForce
			}
		}
		beforeRestartLockAcquire.Store(&hook)
		t.Cleanup(func() { beforeRestartLockAcquire.Store(nil) })

		forceCh := make(chan error, 1)
		go func() { forceCh <- svc.RestartXray(true) }()
		<-forceEntered

		stopStart := time.Now()
		stopCh := make(chan error, 1)
		go func() { stopCh <- svc.StopXray() }()
		close(releaseForce)

		startErr := <-errCh
		stopErr := <-stopCh
		forceErr := <-forceCh
		if time.Since(stopStart) > 1500*time.Millisecond {
			t.Fatalf("StopXray waited %s instead of canceling readiness promptly", time.Since(stopStart))
		}
		if !errors.Is(startErr, ErrXrayNotRunning) {
			t.Fatalf("canceled startup err = %v, want ErrXrayNotRunning", startErr)
		}
		if stopErr != nil && !errors.Is(stopErr, ErrXrayNotRunning) {
			t.Fatalf("StopXray err = %v", stopErr)
		}
		if forceErr != nil {
			t.Fatalf("stale force restart err = %v", forceErr)
		}
		if !isManuallyStopped.Load() || currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
			t.Fatal("manual stop was erased or child was published")
		}
	})

	t.Run("cutoff during startup cancels candidate without quarantine and arms reconcile", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		t.Setenv("TESTXRAY_DELAY_MS", "2000")
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart("26.10.21", true, fmt.Sprintf(`: > %q`, started)))
		isNeedXrayReconcile.Store(false)

		errCh := startDelayed(t, svc, started)
		markStart := time.Now()
		_ = markSessionDropPending()
		err := <-errCh
		if time.Since(markStart) > 1500*time.Millisecond {
			t.Fatalf("cutoff cancellation took %s", time.Since(markStart))
		}
		if !errors.Is(err, errXrayAuthorityChanged) {
			t.Fatalf("cutoff startup err = %v, want errXrayAuthorityChanged", err)
		}
		if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
			t.Fatal("stale candidate survived cutoff during startup")
		}
		if !isNeedXrayReconcile.Load() {
			t.Fatal("cutoff during startup lost pending reconcile intent")
		}
		xrayState.mu.RLock()
		quarantined := xrayState.rejection != nil
		xrayState.mu.RUnlock()
		if quarantined {
			t.Fatal("superseded candidate was wrongly quarantined")
		}
	})

	t.Run("revocation during startup cancels candidate without quarantine and arms reconcile", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		t.Setenv("TESTXRAY_DELAY_MS", "2000")
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart("26.10.21", true, fmt.Sprintf(`: > %q`, started)))
		isNeedXrayReconcile.Store(false)

		errCh := startDelayed(t, svc, started)
		revStart := time.Now()
		xrayState.noteLocalRevocation()
		err := <-errCh
		if time.Since(revStart) > 1500*time.Millisecond {
			t.Fatalf("revocation cancellation took %s", time.Since(revStart))
		}
		if !errors.Is(err, errXrayAuthorityChanged) {
			t.Fatalf("revocation startup err = %v, want errXrayAuthorityChanged", err)
		}
		if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
			t.Fatal("stale candidate survived revocation during startup")
		}
		if !isNeedXrayReconcile.Load() {
			t.Fatal("revocation during startup lost pending reconcile intent")
		}
		xrayState.mu.RLock()
		quarantined := xrayState.rejection != nil
		xrayState.mu.RUnlock()
		if quarantined {
			t.Fatal("revocation-superseded candidate was wrongly quarantined")
		}
	})

	t.Run("database restore drain cancels startup promptly without quarantine", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		t.Setenv("TESTXRAY_DELAY_MS", "2000")
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart("26.10.21", true, fmt.Sprintf(`: > %q`, started)))

		errCh := startDelayed(t, svc, started)
		drainStart := time.Now()
		drainCtx, cancelDrain := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancelDrain()
		if drainErr := pauseDatabaseWork(drainCtx); drainErr != nil {
			t.Fatalf("pauseDatabaseWork: %v", drainErr)
		}
		defer resumeDatabaseWork()
		err := <-errCh
		if time.Since(drainStart) > 1500*time.Millisecond {
			t.Fatalf("restore drain waited %s", time.Since(drainStart))
		}
		if !errors.Is(err, ErrDatabaseRestoring) {
			t.Fatalf("restore-canceled startup err = %v, want ErrDatabaseRestoring", err)
		}
		if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
			t.Fatal("candidate survived restore drain")
		}
		xrayState.mu.RLock()
		quarantined := xrayState.rejection != nil
		xrayState.mu.RUnlock()
		if quarantined {
			t.Fatal("restore-canceled candidate was wrongly quarantined")
		}
	})

	t.Run("harmless configEpoch change publishes verified child and arms reconcile only", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		t.Setenv("TESTXRAY_DELAY_MS", "150")
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart("26.10.21", true, fmt.Sprintf(`: > %q`, started)))
		isNeedXrayReconcile.Store(false)

		errCh := startDelayed(t, svc, started)
		xrayState.noteConfigChange()
		if err := <-errCh; err != nil {
			t.Fatalf("harmless configEpoch change failed startup: %v", err)
		}
		if !svc.IsXrayRunning() || currentXrayProcess() == nil {
			t.Fatal("verified child was not published across harmless configEpoch change")
		}
		if !isNeedXrayReconcile.Load() {
			t.Fatal("harmless configEpoch change did not arm reconcile")
		}
	})
}

func TestRecoveryStartupVerificationOnOneSlotSQLitePool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	sqlDB, err := database.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)

	seedInboundConflict(t, "base-ok", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("seed working core: %v", err)
	}
	first := currentXrayProcess()

	// Add an additive inbound whose candidate exits during startup so recovery restores prior config.
	seedInboundConflict(t, "broken-added", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
	script := testxray.CoreScriptWithPreStart("26.10.21", true,
		`if grep -q 'broken-added' "$2"; then exit 23; fi`)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(true); err == nil {
		t.Fatal("broken additive candidate unexpectedly succeeded")
	}
	restored := currentXrayProcess()
	if restored == nil || restored == first || !restored.IsRunning() {
		t.Fatal("recovery did not publish verified prior config on 1-slot SQLite pool")
	}
	if xrayState.launchingProcess() != nil {
		t.Fatal("launching was not cleared after verified recovery publication")
	}

	// Recovery with a failed-readiness child whose stop fails must NOT clear launching.
	prevTimeout := xrayStartupReadinessTimeout
	xrayStartupReadinessTimeout = 250 * time.Millisecond
	t.Cleanup(func() { xrayStartupReadinessTimeout = prevTimeout })
	if err := os.WriteFile(xray.GetBinaryPath(), []byte("#!/bin/sh\ncase \"$*\" in\n-version) echo 'Xray 26.10.21 (fake)' ;;\n'run -test -c '*) exit 0 ;;\n'-c '*) exec sleep 60 ;;\n*) exit 99 ;;\nesac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = restored.Stop()
	svc.stopCore = func(*xray.Process) error { return errors.New("recovery stop blocked") }
	t.Cleanup(func() { svc.stopCore = nil })
	got, recErr := svc.restoreAdditiveXrayConfig(&xrayRecoveryCandidate{
		config:     restored.GetConfig(),
		generation: database.ConnectionGeneration(),
	})
	if got != nil || recErr == nil {
		t.Fatalf("unready recovery = (%v, %v), want (nil, error)", got, recErr)
	}
	if stuck := xrayState.launchingProcess(); stuck == nil || !stuck.IsRunning() {
		t.Fatal("recovery cleared launching while failed recovered child was still alive")
	}
}

func TestStartupDegradedTuicRelayRetainsVerifiedCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	cfg, err := svc.GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	// Inject a managed TUIC relay whose settings fail publishTuicRelayReadiness after core verification.
	relay := isolationRelay(t, 991001, strings.Repeat("x", 256))
	cfg.InboundConfigs = append(cfg.InboundConfigs, relay)

	lock.Lock()
	applyErr := svc.restartXrayFromLocked(true, XrayOriginManual, "", false, 0, cfg)
	lock.Unlock()
	if applyErr == nil {
		t.Fatal("unresponsive TUIC relay unexpectedly reported full success")
	}
	if !svc.IsXrayRunning() || currentXrayProcess() == nil {
		t.Fatal("degraded TUIC relay tore down verified running core")
	}
	if !isNeedXrayReconcile.Load() {
		t.Fatal("degraded TUIC relay did not arm reconcile")
	}
	if reason := xrayState.heldBackReason(); !strings.Contains(reason, "TUIC relay") {
		t.Fatalf("heldBackReason = %q, want TUIC relay diagnostic", reason)
	}
	xrayState.mu.RLock()
	quarantined := xrayState.rejection != nil
	xrayState.mu.RUnlock()
	if quarantined {
		t.Fatal("degraded TUIC relay wrongly quarantined verified config")
	}
}

func TestStartupSanitizesFailedChildDiagnostics(t *testing.T) {
	if got := sanitizeXrayDiagnostic("fatal: password=super-secret-value\nsecond line"); strings.Contains(got, "super-secret") {
		t.Fatalf("sanitizeXrayDiagnostic leaked secret: %q", got)
	}
	if got := sanitizeXrayDiagnostic(`{"clients":[{"id":"11111111-1111-4111-8111-111111111111"}]}`); strings.Contains(got, "11111111") {
		t.Fatalf("sanitizeXrayDiagnostic leaked client id: %q", got)
	}
	if got := sanitizeXrayDiagnostic("bind: address already in use\nstack trace"); got != "bind: address already in use" {
		t.Fatalf("sanitizeXrayDiagnostic = %q, want first line only", got)
	}
}

func TestExpectedXrayListenersPinnedCoreSemantics(t *testing.T) {
	cfg := &xray.Config{
		InboundConfigs: []xray.InboundConfig{
			{Tag: "xhttp-h3", Port: 20443, Protocol: "vless", StreamSettings: []byte(`{"network":"xhttp","security":"tls","tlsSettings":{"alpn":["h3"]}}`)},
			{Tag: "xhttp-h2h3", Port: 20444, Protocol: "vless", StreamSettings: []byte(`{"network":"xhttp","security":"tls","tlsSettings":{"alpn":["h3","h2"]}}`)},
			{Tag: "unix-perm", Listen: []byte(`"/dev/shm/xui.sock,0666"`), Protocol: "vless"},
			{Tag: "unix-abs", Listen: []byte(`"@xui-abs"`), Protocol: "vless"},
			{Tag: "unix-pad", Listen: []byte(`"@@xui-pad"`), Protocol: "vless"},
			{Tag: "socks-udp", Port: 20445, Protocol: "socks", Settings: []byte(`{"auth":"noauth","udp":true}`)},
			{Tag: "tun-nonlisten", Port: 20446, Protocol: "tun"},
			{Tag: "xdrive-nonlisten", Listen: []byte(`"127.0.0.1"`), Port: 23889, Protocol: "vless", StreamSettings: []byte(`{"network":"xdrive","security":"none"}`)},
			{Tag: "xdrive-method-nonlisten", Listen: []byte(`"127.0.0.1"`), Port: 23890, Protocol: "vless", StreamSettings: []byte(`{"network":"tcp","method":"xdrive","security":"none"}`)},
			{Tag: "xdrive-overridden-tcp", Listen: []byte(`"127.0.0.1"`), Port: 23891, Protocol: "vless", StreamSettings: []byte(`{"network":"xdrive","method":"tcp","security":"none"}`)},
			{Tag: "xdrive-unix-nonlisten", Listen: []byte(`"/dev/shm/xdrive.sock"`), Protocol: "vless", StreamSettings: []byte(`{"network":"XDRIVE","security":"none"}`)},
		},
	}
	got := expectedXrayListeners(cfg)
	byTag := make(map[string]xrayExpectedListener, len(got))
	for _, l := range got {
		byTag[l.tag] = l
	}
	if _, hasTun := byTag["tun-nonlisten"]; hasTun {
		t.Fatal("non-listening tun handler was required as a bound socket")
	}
	if _, hasXDrive := byTag["xdrive-nonlisten"]; hasXDrive {
		t.Fatal("non-listening xdrive inbound was required as a bound socket")
	}
	if _, hasXDriveMethod := byTag["xdrive-method-nonlisten"]; hasXDriveMethod {
		t.Fatal("non-listening xdrive inbound using method key was required as a bound socket")
	}
	if ov, hasOverridden := byTag["xdrive-overridden-tcp"]; !hasOverridden || !ov.tcp || ov.udp {
		t.Fatalf("xdrive-overridden-tcp = (present=%v, tcp=%v, udp=%v), want (true, true, false)", hasOverridden, ov.tcp, ov.udp)
	}
	if _, hasXDriveUnix := byTag["xdrive-unix-nonlisten"]; hasXDriveUnix {
		t.Fatal("non-listening xdrive unix inbound was required as a bound socket")
	}
	if h3 := byTag["xhttp-h3"]; h3.tcp || !h3.udp {
		t.Fatalf("xhttp-h3 transports = (tcp=%v, udp=%v), want (false, true)", h3.tcp, h3.udp)
	}
	if h2h3 := byTag["xhttp-h2h3"]; !h2h3.tcp || h2h3.udp {
		t.Fatalf("xhttp-h2h3 transports = (tcp=%v, udp=%v), want (true, false)", h2h3.tcp, h2h3.udp)
	}
	if socks := byTag["socks-udp"]; !socks.tcp || socks.udp {
		t.Fatalf("socks-udp transports = (tcp=%v, udp=%v), want (true, false)", socks.tcp, socks.udp)
	}
	owned := []xray.OwnedSocket{
		{Network: "unix", UnixPath: "/dev/shm/xui.sock", Listening: true},
		{Network: "unix", UnixPath: "@xui-abs", Listening: true},
		{Network: "unix", UnixPath: "@xui-pad" + strings.Repeat("@", 99), Listening: true},
	}
	for _, tag := range []string{"unix-perm", "unix-abs", "unix-pad"} {
		if !hasOwnedUnixListener(owned, byTag[tag]) {
			t.Fatalf("unix listener %s (%+v) did not match /proc/net/unix entry", tag, byTag[tag])
		}
	}
}

// The core opens a v6only wildcard as [::], whether the inbound says 0.0.0.0 or "::".
func TestReadinessAcceptsTheIPv6SocketOfAV6OnlyWildcard(t *testing.T) {
	tcp, err := net.Listen("tcp6", "[::]:0")
	if err != nil {
		if ipv6FamilyUnavailable(err) {
			t.Skipf("IPv6 family unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	udp, err := net.ListenPacket("udp6", "[::]:0")
	if err != nil {
		if ipv6FamilyUnavailable(err) {
			t.Skipf("IPv6 family unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	owned, err := xray.ProcessListeningSockets(os.Getpid())
	if errors.Is(err, xray.ErrSocketOwnershipUnavailable) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	tcpPort, udpPort := tcp.Addr().(*net.TCPAddr).Port, udp.LocalAddr().(*net.UDPAddr).Port
	for _, transport := range []struct {
		name, network string
		port          int
	}{
		{"tcp", "tcp", tcpPort},
		{"udp", "kcp", udpPort},
	} {
		for _, listen := range []string{"", "0.0.0.0", "::"} {
			for _, flag := range []string{"v6only", "V6Only"} {
				t.Run(transport.name+" "+listen+" "+flag, func(t *testing.T) {
					cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{{
						Tag: "v6", Listen: []byte(strconv.Quote(listen)), Port: transport.port, Protocol: "vless",
						StreamSettings: []byte(`{"network":"` + transport.network + `","sockopt":{"` + flag + `":true}}`),
					}}}
					if missing := missingExpectedListener(owned, expectedXrayListeners(cfg)); missing != "" {
						t.Fatal(missing)
					}
				})
			}
		}
	}
}

func ipv6FamilyUnavailable(err error) bool {
	if errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPROTONOSUPPORT) {
		return true
	}
	return runtime.GOOS == "windows" &&
		(errors.Is(err, syscall.Errno(10047)) || errors.Is(err, syscall.Errno(10043)))
}

func TestAtomicPromotionBarriersBeforePublishAndDuringRecoveryRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	for _, barrier := range []string{"stop", "revoke", "cutoff"} {
		t.Run("normal_before_promote_"+barrier, func(t *testing.T) {
			svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
			svc.beforePromoteLaunching = func() {
				switch barrier {
				case "stop":
					xrayState.requestStop()
				case "revoke":
					xrayState.noteLocalRevocation()
				case "cutoff":
					markSessionDropPending()
				}
			}
			err := svc.RestartXray(true)
			if err == nil {
				t.Fatalf("barrier %s before promotion allowed stale publication", barrier)
			}
			if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
				t.Fatalf("barrier %s left child published or unreaped", barrier)
			}
		})
	}

	t.Run("recovery_revocation_during_post_readiness_db_read", func(t *testing.T) {
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
		seedInboundConflict(t, "rec-base", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
			`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
		if err := svc.RestartXray(true); err != nil {
			t.Fatalf("seed base: %v", err)
		}
		priorCfg := currentXrayProcess().GetConfig()
		seedInboundConflict(t, "rec-added", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
			`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
		_ = currentXrayProcess().Stop()

		// Fire a revocation right before atomic recovery promotion (after fresh DB read).
		svc.beforePromoteLaunching = func() {
			xrayState.noteLocalRevocation()
		}
		got, err := svc.restoreAdditiveXrayConfig(&xrayRecoveryCandidate{
			config:     priorCfg,
			generation: database.ConnectionGeneration(),
		})
		if got != nil || err == nil {
			t.Fatalf("recovery promoted stale core across late revocation: got=%v err=%v", got, err)
		}
		if xrayState.launchingProcess() != nil {
			t.Fatal("rejected recovery child was not reaped")
		}
	})
}

func TestSteadyStateTrafficAndOnlinePollsZeroOwnershipScansAndBoundedHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	statsService.RegisterStatsServiceServer(srv, steadyStateStatsServer{})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	t.Setenv("TESTXRAY_API_FORWARD_ADDR", ln.Addr().String())
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("start core: %v", err)
	}
	proc := currentXrayProcess()
	// Warm both persistent transports (traffic + shared read-only).
	if _, _, p, err := svc.GetXrayTrafficWithProcess(); err != nil || p != proc {
		t.Fatalf("warm traffic poll: procMatch=%v err=%v", p == proc, err)
	}
	if _, ok, p, err := svc.GetOnlineUsersWithProcess(); err != nil || !ok || p != proc {
		t.Fatalf("warm online poll: ok=%v procMatch=%v err=%v", ok, p == proc, err)
	}
	scansAfterWarm := xray.PeerOwnershipScanCount()
	hooksAfterWarm := proc.RetireHookCount()

	for range 15 {
		if _, _, p, err := svc.GetXrayTrafficWithProcess(); err != nil || p != proc {
			t.Fatalf("steady traffic poll: procMatch=%v err=%v", p == proc, err)
		}
		if _, ok, p, err := svc.GetOnlineUsersWithProcess(); err != nil || !ok || p != proc {
			t.Fatalf("steady online poll: ok=%v procMatch=%v err=%v", ok, p == proc, err)
		}
	}
	if got := xray.PeerOwnershipScanCount(); got != scansAfterWarm {
		t.Fatalf("steady-state polls triggered %d peer-ownership kernel scans, want 0", got-scansAfterWarm)
	}
	if got := proc.RetireHookCount(); got != hooksAfterWarm || got > 2 {
		t.Fatalf("RetireHookCount grew across steady polls: got %d (after warm %d), want <= 2", got, hooksAfterWarm)
	}
}

type steadyStateStatsServer struct {
	statsService.UnimplementedStatsServiceServer
}

func (steadyStateStatsServer) GetSysStats(context.Context, *statsService.SysStatsRequest) (*statsService.SysStatsResponse, error) {
	return &statsService.SysStatsResponse{Uptime: 1}, nil
}

func (steadyStateStatsServer) QueryStats(context.Context, *statsService.QueryStatsRequest) (*statsService.QueryStatsResponse, error) {
	return &statsService.QueryStatsResponse{}, nil
}

func (steadyStateStatsServer) GetUsersStats(context.Context, *statsService.GetUsersStatsRequest) (*statsService.GetUsersStatsResponse, error) {
	return &statsService.GetUsersStatsResponse{}, nil
}

func TestSlowAcceptSettlesWithinDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	// Exceeds the old fixed ~40ms settle loop; deadline-bounded settle must accept cleanly.
	t.Setenv("TESTXRAY_ACCEPT_DELAY_MS", "90")
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("slow-accept child (>40ms) failed readiness: %v", err)
	}
	if !svc.IsXrayRunning() || currentXrayProcess() == nil {
		t.Fatal("slow-accept child was not published")
	}
}

func TestFailedStopOfPublishedCoreAndStopSeqSerialization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("seed published core: %v", err)
	}
	published := currentXrayProcess()

	// Failed stop of previously published core: no healthy report, accounting preserved, unchanged config cannot bypass reap.
	var blockStop atomic.Bool
	blockStop.Store(true)
	svc.stopCore = func(p *xray.Process) error {
		if blockStop.Load() {
			return errors.New("simulated stop failure")
		}
		return p.Stop()
	}
	if err := svc.RestartXray(true); err == nil {
		t.Fatal("RestartXray succeeded despite failed stop")
	}
	if svc.IsXrayRunning() {
		t.Fatal("IsXrayRunning reported healthy while previous core failed to stop")
	}
	if !published.IsRunning() || currentXrayProcess() != published || published.Retired() {
		t.Fatal("failed stop lost or prematurely retired the still-serving core")
	}
	if _, _, gotProc, err := svc.GetXrayTrafficWithProcess(); err != nil || gotProc != published {
		t.Fatalf("traffic accounting broke on still-serving unstopped core: procMatch=%v err=%v", gotProc == published, err)
	}
	// Unchanged-config restart must NOT treat the unstopped core as healthy.
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("unchanged-config restart treated unstopped core as healthy")
	}
	if !xrayState.urgentLifecycleState(currentXrayProcess()) {
		t.Fatal("unreaped failed stop did not stay urgent across cooldown")
	}
	// Even under manual stop, ReapUnreapedXray retries stop until reaped without starting a new core.
	xrayState.requestStop()
	svc.ReapUnreapedXray()
	if !published.IsRunning() {
		t.Fatal("blocked stop exited unexpectedly")
	}
	blockStop.Store(false)
	svc.ReapUnreapedXray()
	if published.IsRunning() || xrayState.hasUnreapedStop() {
		t.Fatal("ReapUnreapedXray did not reap stuck core after stop unblocked")
	}
	if !isManuallyStopped.Load() {
		t.Fatal("ReapUnreapedXray cleared manual stop")
	}
	// Serialized stopSeq check: stale force restart cannot erase a newer requestStop.
	staleSeq := xrayState.currentStopSeq() - 1
	if xrayState.tryBeginRestart(true, staleSeq) {
		t.Fatal("stale force stopSeq bypassed newer requestStop")
	}
	if !isManuallyStopped.Load() {
		t.Fatal("stale force restart overwrote isManuallyStopped")
	}
	// Fresh manual restart succeeds cleanly after reap.
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("fresh launch after reap: %v", err)
	}
	if !svc.IsXrayRunning() || currentXrayProcess() == published {
		t.Fatal("fresh launch after reap did not publish new healthy core")
	}
}

type countingStatsServer struct {
	statsService.UnimplementedStatsServiceServer
	userUp    atomic.Int64
	inboundUp atomic.Int64
}

func (c *countingStatsServer) GetSysStats(context.Context, *statsService.SysStatsRequest) (*statsService.SysStatsResponse, error) {
	return &statsService.SysStatsResponse{Uptime: 1}, nil
}

func (c *countingStatsServer) QueryStats(_ context.Context, req *statsService.QueryStatsRequest) (*statsService.QueryStatsResponse, error) {
	var out []*statsService.Stat
	switch req.GetPattern() {
	case "user>>>":
		if v := c.userUp.Load(); v > 0 {
			out = append(out, &statsService.Stat{Name: "user>>>allowed@stageb.test>>>traffic>>>uplink", Value: v})
		}
	case "inbound>>>":
		if v := c.inboundUp.Load(); v > 0 {
			out = append(out, &statsService.Stat{Name: "inbound>>>managed-in>>>traffic>>>uplink", Value: v})
		}
	}
	return &statsService.QueryStatsResponse{Stat: out}, nil
}

func (c *countingStatsServer) GetUsersStats(context.Context, *statsService.GetUsersStatsRequest) (*statsService.GetUsersStatsResponse, error) {
	return &statsService.GetUsersStatsResponse{}, nil
}

func TestOwnershipUnavailableDegradesSafelyAndFailsClosedOnRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	// Run a counting stats backend forwarded by fakecore once ownership verification is available.
	statsLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	statsBackend := &countingStatsServer{}
	statsSrv := grpc.NewServer()
	statsService.RegisterStatsServiceServer(statsSrv, statsBackend)
	go func() { _ = statsSrv.Serve(statsLn) }()
	t.Cleanup(statsSrv.Stop)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", statsLn.Addr().String())

	svc, apiPort := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	seedInboundConflict(t, "managed-in", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"allowed@stageb.test","enable":true,"totalGB":1024}],"decryption":"none"}`)

	now := time.Now()
	prevNow := xrayNow
	xrayNow = func() time.Time { return now }
	t.Cleanup(func() { xrayNow = prevNow })

	// Run a foreign gRPC server on apiPort to prove fail-closed never sends unbound RPCs.
	var foreignCalls atomic.Int32
	foreignLn, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", apiPort))
	if err != nil {
		t.Fatal(err)
	}
	foreignSrv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		foreignCalls.Add(1)
		return handler(ctx, req)
	}))
	statsService.RegisterStatsServiceServer(foreignSrv, fakeProbeStatsServer{})
	go func() { _ = foreignSrv.Serve(foreignLn) }()
	t.Cleanup(foreignSrv.Stop)

	prevSocketsFn := processListeningSocketsFn
	processListeningSocketsFn = func(int) ([]xray.OwnedSocket, error) {
		return nil, xray.ErrSocketOwnershipUnavailable
	}
	t.Cleanup(func() { processListeningSocketsFn = prevSocketsFn })

	// Panel-managed API config must fail closed: no unaccounted core, no foreign RPC, no orphan.
	beforeSeq := xrayLastCompletedSeq.Load()
	if err := svc.RestartXray(true); !errors.Is(err, xray.ErrSocketOwnershipUnavailable) {
		t.Fatalf("managed API start under ownership-unavailable = %v, want ErrSocketOwnershipUnavailable", err)
	}
	if foreignCalls.Load() != 0 {
		t.Fatalf("unbound probe contacted foreign listener %d time(s)", foreignCalls.Load())
	}
	if svc.IsXrayRunning() || currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
		t.Fatal("unverified managed core was published or left unreaped")
	}
	if gotPort := svc.GetXrayAPIPort(); gotPort != 0 {
		t.Fatalf("GetXrayAPIPort() = %d, want 0", gotPort)
	}
	if xrayLastCompletedSeq.Load() != beforeSeq {
		t.Fatal("failed ownership-unavailable start advanced xrayLastCompletedSeq")
	}
	if !strings.Contains(xrayState.heldBackReason(), "ownership verification is unavailable") {
		t.Fatalf("heldBackReason = %q, want ownership-unavailable notice", xrayState.heldBackReason())
	}
	// Bounded existing retry policy defers immediate retry without permanent config quarantine.
	if err := svc.RestartXray(false); !errors.Is(err, ErrXrayCandidateDeferred) {
		t.Fatalf("immediate retry = %v, want ErrXrayCandidateDeferred", err)
	}
	now = now.Add(2 * time.Minute)
	if err := svc.RestartXray(false); !errors.Is(err, xray.ErrSocketOwnershipUnavailable) {
		t.Fatalf("post-cooldown retry = %v, want ErrSocketOwnershipUnavailable (no permanent quarantine)", err)
	}

	// Free apiPort, seed a verified core, then break ownership across a pending cutoff reconcile.
	foreignSrv.Stop()
	processListeningSocketsFn = prevSocketsFn
	now = now.Add(2 * time.Minute)
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("seed verified core: %v", err)
	}
	priorCfg := currentXrayProcess().GetConfig()
	processListeningSocketsFn = func(int) ([]xray.OwnedSocket, error) {
		return nil, xray.ErrSocketOwnershipUnavailable
	}
	dropGen := markSessionDropPending()
	svc.SetToNeedReconcile()
	seqBeforeCutoff := xrayLastCompletedSeq.Load()
	svc.ApplyPendingRestart()
	if svc.IsXrayRunning() || xrayState.launchingProcess() != nil || svc.GetXrayAPIPort() != 0 {
		t.Fatal("cutoff reconcile under ownership-unavailable left core running or unreaped")
	}
	if !sessionDropStillUncovered(dropGen) {
		t.Fatal("failed ownership-unavailable reconcile emitted a false session-drop cutoff receipt")
	}
	if xrayLastCompletedSeq.Load() != seqBeforeCutoff {
		t.Fatal("failed ownership-unavailable reconcile falsely marked completion")
	}
	if !isNeedXrayReconcile.Load() {
		t.Fatal("failed ownership-unavailable reconcile did not re-arm pending reconcile")
	}

	// Once ownership becomes available and cooldown elapses, existing reconcile converges and accounts deltas.
	processListeningSocketsFn = prevSocketsFn
	now = now.Add(2 * time.Minute)
	svc.ApplyPendingRestart()
	if !svc.IsXrayRunning() || svc.GetXrayAPIPort() != apiPort {
		t.Fatalf("existing reconcile after ownership recovery failed: running=%v apiPort=%d want=%d",
			svc.IsXrayRunning(), svc.GetXrayAPIPort(), apiPort)
	}
	if sessionDropStillUncovered(dropGen) {
		t.Fatal("successful reconciled start did not cover pending session drop")
	}
	if xrayState.heldBackReason() != "" {
		t.Fatalf("heldBackReason = %q after verified reconcile, want empty", xrayState.heldBackReason())
	}
	traffics, clientTraffics, proc, err := svc.GetXrayTrafficWithProcess()
	if err != nil || proc != currentXrayProcess() || len(traffics) != 0 || len(clientTraffics) != 0 {
		t.Fatalf("initial baseline poll = (inbounds=%d clients=%d procMatch=%v err=%v), want zero baseline",
			len(traffics), len(clientTraffics), proc == currentXrayProcess(), err)
	}
	statsBackend.userUp.Store(4096)
	statsBackend.inboundUp.Store(4096)
	traffics, clientTraffics, proc, err = svc.GetXrayTrafficWithProcess()
	if err != nil || proc != currentXrayProcess() || len(traffics) != 1 || len(clientTraffics) != 1 || clientTraffics[0].Up != 4096 {
		t.Fatalf("delta traffic poll = (inbounds=%d clients=%+v procMatch=%v err=%v), want Up=4096",
			len(traffics), clientTraffics, proc == currentXrayProcess(), err)
	}
	if err := svc.StopXray(); err != nil {
		t.Fatalf("StopXray before recovery check: %v", err)
	}
	isManuallyStopped.Store(false)

	// Recovery MUST also fail closed when ownership proof is unavailable (with no pending cutoff).
	processListeningSocketsFn = func(int) ([]xray.OwnedSocket, error) {
		return nil, xray.ErrSocketOwnershipUnavailable
	}
	seedInboundConflict(t, "rec-extra", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
	got, recErr := svc.restoreAdditiveXrayConfig(&xrayRecoveryCandidate{
		config:     priorCfg,
		generation: database.ConnectionGeneration(),
	})
	if got != nil || !errors.Is(recErr, xray.ErrSocketOwnershipUnavailable) {
		t.Fatalf("recovery under ownership-unavailable = (%v, %v), want (nil, ErrSocketOwnershipUnavailable)", got, recErr)
	}
	if xrayState.launchingProcess() != nil || (currentXrayProcess() != nil && currentXrayProcess().IsRunning()) {
		t.Fatal("unverified recovery child was published or left unreaped")
	}

	// Explicitly custom no-API/no-listener config remains compatible on normal start, fail-closed on recovery.
	if err := database.GetDB().Where("1 = 1").Delete(&model.Inbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":{"loglevel":"warning"},"inbounds":[],"outbounds":[{"protocol":"freedom","tag":"direct"}]}`); err != nil {
		t.Fatal(err)
	}
	processListeningSocketsFn = func(int) ([]xray.OwnedSocket, error) {
		return nil, xray.ErrSocketOwnershipUnavailable
	}
	now = now.Add(2 * time.Minute)
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("custom no-API/no-listener start failed: %v", err)
	}
	customCfg := currentXrayProcess().GetConfig()
	if err := svc.StopXray(); err != nil {
		t.Fatalf("StopXray custom no-API: %v", err)
	}
	isManuallyStopped.Store(false)
	seedInboundConflict(t, "custom-extra", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
	if gotCustom, customRecErr := svc.restoreAdditiveXrayConfig(&xrayRecoveryCandidate{
		config:     customCfg,
		generation: database.ConnectionGeneration(),
	}); gotCustom != nil || customRecErr == nil || !strings.Contains(customRecErr.Error(), "unverified") {
		t.Fatalf("recovery of custom no-API/no-listener config = (%v, %v), want fail-closed unverified error", gotCustom, customRecErr)
	}
}

func TestParentServerContextCancelBeforePromotePreventsPublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	parentCtx, cancelParent := context.WithCancel(t.Context())
	SetServerContext(parentCtx)
	t.Cleanup(func() {
		cancelParent()
		ClearServerContext(parentCtx)
	})

	// Cancel parent server context right after readiness verification, immediately before promotion.
	svc.beforePromoteLaunching = func() {
		cancelParent()
	}
	err := svc.RestartXray(true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RestartXray after parent server cancel = %v, want context.Canceled", err)
	}
	if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
		t.Fatal("parent server context cancellation still published or leaked launching child")
	}
}
