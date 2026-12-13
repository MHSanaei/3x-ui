package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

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
	t.Cleanup(func() {
		if child := xrayState.launchingProcess(); child != nil {
			_ = child.Stop()
			xrayState.clearLaunching(child)
		}
		if p := currentXrayProcess(); p != nil {
			_ = p.Stop()
		}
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
		stopFailed, startErr := svc.startAndVerifyCandidate(cand, func(launch func() error) error {
			if err := launch(); err != nil {
				return err
			}
			return errors.New("post-launch fence failure")
		}, nil)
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
		stopFailed, startErr := svc.startAndVerifyCandidate(cand, func(launch func() error) error {
			if err := launch(); err != nil {
				return err
			}
			return errors.New("post-launch fence failure")
		}, nil)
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
	relay := isolationRelay(t, 991001, "relay-u@test")
	relay.Settings = []byte(`{"auth":"password","accounts":[]}`)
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
