package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	noderuntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"github.com/xtls/xray-core/app/proxyman/command"
	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

func setupDepletionCoreFixture(t *testing.T, email string) (*model.Inbound, *xray.Process) {
	t.Helper()
	setupConflictDB(t)
	setRestartOnClientDisable(t, false)
	if err := (&SettingService{}).saveSetting(restartOnDepletedKey, "true"); err != nil {
		t.Fatal(err)
	}

	wasStopped := isManuallyStopped.Swap(false)
	wasPending := pendingXraySessionDrop.Swap(false)
	ordinaryPending := pendingXrayRestart.Swap(nil)
	oldReq := sessionDropRequestedGen.Load()
	oldCov := sessionDropCoveredGen.Load()
	sessionDropCoveredGen.Store(oldReq)
	t.Cleanup(func() {
		isManuallyStopped.Store(wasStopped)
		pendingXraySessionDrop.Store(wasPending)
		pendingXrayRestart.Store(ordinaryPending)
		sessionDropRequestedGen.Store(oldReq)
		sessionDropCoveredGen.Store(oldCov)
	})

	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}

	client := model.Client{Email: email, Enable: true, ID: "00000000-0000-4000-8000-000000000011"}
	inbound := &model.Inbound{
		UserId:         1,
		Tag:            "coalesce-vless",
		Port:           freeLoopbackPort(t),
		Enable:         true,
		Protocol:       model.VLESS,
		Settings:       clientsSettings(t, []model.Client{client}),
		StreamSettings: `{"network":"tcp"}`,
	}
	db := database.GetDB()
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	useFreeXrayAPIPort(t)
	return inbound, startFakeCore(t)
}

func disableClientInInbound(t *testing.T, inbound *model.Inbound, email string) {
	t.Helper()
	disabled := model.Client{Email: email, Enable: false, ID: "00000000-0000-4000-8000-000000000011"}
	inbound.Settings = clientsSettings(t, []model.Client{disabled})
	db := database.GetDB()
	if err := db.Model(inbound).Update("settings", inbound.Settings).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
}

func TestDepletionCutoffWaitsForCoreExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "stop-timeout@test"
	inbound, previous := setupDepletionCoreFixture(t, email)
	oldPending := pendingRemoteSessionDrop.Swap(nil)
	t.Cleanup(func() { pendingRemoteSessionDrop.Store(oldPending) })
	disableClientInInbound(t, inbound, email)
	markSessionDropPending()
	target := sessionDropRequestedGen.Load()

	stopErr := errors.New("simulated core stop timeout")
	svc := &XrayService{stopCore: func(process *xray.Process) error {
		if process != previous {
			t.Fatal("attempted to stop a different core")
		}
		return stopErr
	}}
	if err := svc.DropDepletedSessions([]string{email}); !errors.Is(err, stopErr) {
		t.Fatalf("session drop returned %v, want stop error", err)
	}
	svc.retryRemoteSessionDrop()
	if pending := pendingRemoteSessionDrop.Load(); pending == nil || pending.process != previous {
		t.Fatal("lost the pending cutoff while the original core was alive")
	}
	if XrayProcess() != previous || !previous.IsRunning() || !sessionDropStillUncovered(target) {
		t.Fatal("a live core was replaced or its sessions were acknowledged")
	}
	if err := svc.RestartXrayFrom(true, XrayOriginWatchdog); !errors.Is(err, stopErr) {
		t.Fatalf("ordinary restart returned %v, want stop error", err)
	}
	if XrayProcess() != previous || !sessionDropStillUncovered(target) {
		t.Fatal("ordinary restart lost or acknowledged the original core")
	}

	svc.stopCore = nil
	svc.retryRemoteSessionDrop()
	if previous.IsRunning() || XrayProcess() == previous || !svc.IsXrayRunning() {
		t.Fatal("retry did not replace the original core after exit")
	}
	if pendingRemoteSessionDrop.Load() != nil || sessionDropStillUncovered(target) {
		t.Fatal("verified replacement did not clear and cover the pending cutoff")
	}
}

func TestRemoteDepletionRetryRetainsLiveCoreWhenManuallyStopped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	_, previous := setupDepletionCoreFixture(t, "manual-stop@test")
	pending := &remoteSessionDrop{process: previous}
	oldPending := pendingRemoteSessionDrop.Swap(pending)
	t.Cleanup(func() { pendingRemoteSessionDrop.Store(oldPending) })
	isManuallyStopped.Store(true)

	// A successful return cannot substitute for observing process exit.
	svc := &XrayService{stopCore: func(*xray.Process) error { return nil }}
	svc.retryRemoteSessionDrop()
	if pendingRemoteSessionDrop.Load() != pending || !previous.IsRunning() {
		t.Fatal("manual stop lost the pending cutoff before core exit")
	}

	svc.stopCore = nil
	svc.retryRemoteSessionDrop()
	if pendingRemoteSessionDrop.Load() != nil || previous.IsRunning() || XrayProcess() != previous {
		t.Fatal("retry failed to reap the original core without restarting it")
	}
}

func TestDepletionRestartCoalescesLocalAndRemoteOrders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}

	t.Run("local restart first coalesces remote depletion intent", func(t *testing.T) {
		const email = "local-first@test"
		inbound, before := setupDepletionCoreFixture(t, email)
		disableClientInInbound(t, inbound, email)
		markSessionDropPending()

		svc := new(XrayService)
		svc.ApplyPendingDepletionRestart()
		afterLocal := XrayProcess()
		if afterLocal == before || afterLocal == nil || !afterLocal.IsRunning() {
			t.Fatal("local depletion did not replace the running core")
		}

		if err := svc.DropDepletedSessions([]string{email}); err != nil {
			t.Fatalf("DropDepletedSessions: %v", err)
		}
		if XrayProcess() != afterLocal {
			t.Fatal("remote depletion intent caused a duplicate restart after local depletion")
		}
	})

	t.Run("remote depletion first clears pending local restart", func(t *testing.T) {
		const email = "remote-first@test"
		inbound, before := setupDepletionCoreFixture(t, email)
		disableClientInInbound(t, inbound, email)
		markSessionDropPending()

		svc := new(XrayService)
		if err := svc.DropDepletedSessions([]string{email}); err != nil {
			t.Fatalf("DropDepletedSessions: %v", err)
		}
		afterRemote := XrayProcess()
		if afterRemote == before || afterRemote == nil || !afterRemote.IsRunning() {
			t.Fatal("remote depletion did not replace the running core")
		}

		svc.ApplyPendingDepletionRestart()
		if XrayProcess() != afterRemote {
			t.Fatal("local depletion tick caused a duplicate restart after remote depletion")
		}
	})

	t.Run("cross-node remote depletion replaces core once and deduplicates retries", func(t *testing.T) {
		const email = "remote-only@test"
		inbound, before := setupDepletionCoreFixture(t, email)
		disableClientInInbound(t, inbound, email)

		svc := new(XrayService)
		if err := svc.DropDepletedSessions([]string{email}); err != nil {
			t.Fatalf("DropDepletedSessions: %v", err)
		}
		after := XrayProcess()
		if after == before || after == nil || !after.IsRunning() {
			t.Fatal("cross-node depletion did not replace the running core")
		}
		if err := svc.DropDepletedSessions([]string{email}); err != nil {
			t.Fatalf("retry DropDepletedSessions: %v", err)
		}
		if XrayProcess() != after {
			t.Fatal("replayed remote depletion intent caused a duplicate restart")
		}
	})

	t.Run("stale depletion intent skips active renewed client", func(t *testing.T) {
		const email = "renewed@test"
		_, before := setupDepletionCoreFixture(t, email)

		svc := new(XrayService)
		if err := svc.DropDepletedSessions([]string{email}); err != nil {
			t.Fatalf("DropDepletedSessions: %v", err)
		}
		if XrayProcess() != before {
			t.Fatal("stale depletion intent restarted core for an active client")
		}
	})

	t.Run("hot-added renewed client depleted again still restarts core", func(t *testing.T) {
		const email = "readded@test"
		inbound, before := setupDepletionCoreFixture(t, email)
		disableClientInInbound(t, inbound, email)

		svc := new(XrayService)
		if err := svc.DropDepletedSessions([]string{email}); err != nil {
			t.Fatalf("first DropDepletedSessions: %v", err)
		}
		afterFirst := XrayProcess()
		if afterFirst == before {
			t.Fatal("first depletion did not replace core")
		}
		// Simulate renewal hot-adding the client into afterFirst before a second depletion.
		afterFirst.RecordServedEmail(email)
		if err := svc.DropDepletedSessions([]string{email}); err != nil {
			t.Fatalf("second DropDepletedSessions: %v", err)
		}
		if XrayProcess() == afterFirst {
			t.Fatal("second depletion of hot-added client was unsafely suppressed")
		}
	})

	t.Run("manual forced restart still replaces core and covers prior pending depletion", func(t *testing.T) {
		const email = "manual-cover@test"
		inbound, before := setupDepletionCoreFixture(t, email)
		disableClientInInbound(t, inbound, email)
		markSessionDropPending()

		if err := (&ServerService{}).RestartXrayService(); err != nil {
			t.Fatalf("RestartXrayService: %v", err)
		}
		afterManual := XrayProcess()
		if afterManual == before || afterManual == nil || !afterManual.IsRunning() {
			t.Fatal("manual forced restart did not replace the running core")
		}
		(&XrayService{}).ApplyPendingDepletionRestart()
		if XrayProcess() != afterManual {
			t.Fatal("pending depletion triggered a second restart after manual forced restart")
		}
	})
}

func TestSessionDropCoverageKeepsNewerPendingDepletion(t *testing.T) {
	wasPending := pendingXraySessionDrop.Swap(false)
	oldReq := sessionDropRequestedGen.Load()
	oldCov := sessionDropCoveredGen.Load()
	t.Cleanup(func() {
		pendingXraySessionDrop.Store(wasPending)
		sessionDropRequestedGen.Store(oldReq)
		sessionDropCoveredGen.Store(oldCov)
	})

	markSessionDropPending()
	preRestartGen := sessionDropRequestedGen.Load()
	// A second depletion arrives after the restart snapshotted preRestartGen.
	markSessionDropPending()
	markSessionDropCovered(preRestartGen)

	if !pendingXraySessionDrop.Load() {
		t.Fatal("restart cleared a newer depletion that arrived after preRestartGen")
	}
	markSessionDropCovered(sessionDropRequestedGen.Load())
	if got := pendingXraySessionDrop.Load(); got {
		t.Fatal("covered depletion stayed pending")
	}
}

func TestApplyPendingDepletionRestartCoalescesWhenCoveredWhileWaitingForLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "lock-race@test"
	inbound, before := setupDepletionCoreFixture(t, email)
	disableClientInInbound(t, inbound, email)
	markSessionDropPending()

	atLockWait := make(chan struct{})
	releaseLocal := make(chan struct{})
	var pauseOnce sync.Once
	hook := func() {
		pauseOnce.Do(func() {
			close(atLockWait)
			<-releaseLocal
		})
	}
	beforeRestartLockAcquire.Store(&hook)
	t.Cleanup(func() {
		beforeRestartLockAcquire.Store(nil)
		select {
		case <-releaseLocal:
		default:
			close(releaseLocal)
		}
	})

	svc := new(XrayService)
	localDone := make(chan struct{})
	go func() {
		defer close(localDone)
		svc.ApplyPendingDepletionRestart()
	}()

	select {
	case <-atLockWait:
	case <-time.After(3 * time.Second):
		t.Fatal("ApplyPendingDepletionRestart did not reach pre-lock wait point")
	}
	// Confirm local caller already consumed the pending bit before acquiring lock.
	if pendingXraySessionDrop.Load() {
		t.Fatal("expected pendingXraySessionDrop to be consumed before lock wait")
	}

	// Remote DropDepletedSessions acquires the Xray lock first, replaces the core,
	// and marks the consumed generation covered.
	beforeRestartLockAcquire.Store(nil)
	if err := svc.DropDepletedSessions([]string{email}); err != nil {
		t.Fatalf("DropDepletedSessions: %v", err)
	}
	afterRemote := XrayProcess()
	if afterRemote == before || afterRemote == nil || !afterRemote.IsRunning() {
		t.Fatal("remote depletion did not replace the running core")
	}

	// Release the waiting local caller; it must recheck covered generation under lock
	// and coalesce instead of replacing the core a second time.
	close(releaseLocal)
	select {
	case <-localDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ApplyPendingDepletionRestart did not finish after release")
	}
	if XrayProcess() != afterRemote {
		t.Fatal("consumed local depletion intent restarted the core a second time after remote already covered it")
	}
}

func TestApplyPendingRestartCoalescesConsumedDepletionWhileWaitingForLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}

	for _, withReconcile := range []bool{false, true} {
		name := "depletion only"
		if withReconcile {
			name = "depletion plus unchanged reconcile"
		}
		t.Run(name, func(t *testing.T) {
			const email = "pending-restart-race@test"
			inbound, before := setupDepletionCoreFixture(t, email)
			disableClientInInbound(t, inbound, email)
			markSessionDropPending()
			if withReconcile {
				(&XrayService{}).SetToNeedReconcile()
			}

			atLockWait := make(chan struct{})
			releaseLocal := make(chan struct{})
			var pauseOnce sync.Once
			hook := func() {
				pauseOnce.Do(func() {
					close(atLockWait)
					<-releaseLocal
				})
			}
			beforeRestartLockAcquire.Store(&hook)
			t.Cleanup(func() {
				beforeRestartLockAcquire.Store(nil)
				isNeedXrayReconcile.Store(false)
				select {
				case <-releaseLocal:
				default:
					close(releaseLocal)
				}
			})

			svc := new(XrayService)
			localDone := make(chan struct{})
			go func() {
				defer close(localDone)
				svc.ApplyPendingRestart()
			}()

			select {
			case <-atLockWait:
			case <-time.After(3 * time.Second):
				t.Fatal("ApplyPendingRestart did not reach pre-lock wait point")
			}

			beforeRestartLockAcquire.Store(nil)
			if err := svc.DropDepletedSessions([]string{email}); err != nil {
				t.Fatalf("DropDepletedSessions: %v", err)
			}
			afterRemote := XrayProcess()
			if afterRemote == before || afterRemote == nil || !afterRemote.IsRunning() {
				t.Fatal("remote depletion did not replace the running core")
			}

			close(releaseLocal)
			select {
			case <-localDone:
			case <-time.After(5 * time.Second):
				t.Fatal("ApplyPendingRestart did not finish after release")
			}
			if XrayProcess() != afterRemote {
				t.Fatal("ApplyPendingRestart caused a duplicate restart after remote depletion covered the consumed generation")
			}
		})
	}
}

func TestSessionDropCoverageConcurrentPendingAndCovered(t *testing.T) {
	wasPending := pendingXraySessionDrop.Swap(false)
	oldReq := sessionDropRequestedGen.Load()
	oldCov := sessionDropCoveredGen.Load()
	t.Cleanup(func() {
		pendingXraySessionDrop.Store(wasPending)
		sessionDropRequestedGen.Store(oldReq)
		sessionDropCoveredGen.Store(oldCov)
	})

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				gen := markSessionDropPending()
				if j%3 == 0 {
					markSessionDropCovered(gen - 1)
				}
			}
		}()
	}
	wg.Wait()

	sessionDropMu.Lock()
	req := sessionDropRequestedGen.Load()
	cov := sessionDropCoveredGen.Load()
	pending := pendingXraySessionDrop.Load()
	sessionDropMu.Unlock()
	if req > cov && !pending {
		t.Fatalf("lost pending flag with req=%d > cov=%d", req, cov)
	}
	markSessionDropCovered(req)
	if pendingXraySessionDrop.Load() {
		t.Fatal("pending flag remained set after covering latest requested generation")
	}
}

func TestDropDepletedSessionsBlankOnlyEmailsFallsBackToDrop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "blank-fallback@test"
	inbound, before := setupDepletionCoreFixture(t, email)
	disableClientInInbound(t, inbound, email)

	svc := new(XrayService)
	if err := svc.DropDepletedSessions([]string{"", "   "}); err != nil {
		t.Fatalf("DropDepletedSessions: %v", err)
	}
	after := XrayProcess()
	if after == before || after == nil || !after.IsRunning() {
		t.Fatal("blank-only email slice skipped session cutoff instead of falling back to core replacement")
	}
}

func TestDepletionAdmissionAfterFailedManualStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "after-manual-stop@test"
	_, previous := setupDepletionCoreFixture(t, email)
	oldPending := pendingRemoteSessionDrop.Swap(nil)
	t.Cleanup(func() { pendingRemoteSessionDrop.Store(oldPending) })
	stopErr := errors.New("stop timed out")
	svc := &XrayService{stopCore: func(*xray.Process) error { return stopErr }}
	if err := svc.StopXray(); !errors.Is(err, stopErr) {
		t.Fatalf("manual stop: %v", err)
	}
	if err := svc.DropDepletedSessions([]string{email}); !errors.Is(err, stopErr) {
		t.Fatalf("accepted a cutoff while the core was still alive: %v", err)
	}
	if pending := pendingRemoteSessionDrop.Load(); pending == nil || pending.process != previous {
		t.Fatal("new remote request was lost")
	}
	svc.stopCore = nil
	svc.retryRemoteSessionDrop()
	if pendingRemoteSessionDrop.Load() != nil || previous.IsRunning() || XrayProcess() != previous {
		t.Fatal("remote retry did not stop the core or started a replacement")
	}
}

func TestDepletionStrictRequestWaitsForDisabledConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "still-active@test"
	inbound, previous := setupDepletionCoreFixture(t, email)
	svc := &XrayService{}
	if err := svc.dropDepletedSessions([]string{email}, true); !errors.Is(err, errDepletionDesiredStatePending) {
		t.Fatalf("acknowledged stale desired state: %v", err)
	}
	if XrayProcess() != previous || !previous.IsRunning() {
		t.Fatal("an active client triggered a restart")
	}
	disableClientInInbound(t, inbound, email)
	if err := svc.dropDepletedSessions([]string{email}, true); err != nil || previous.IsRunning() {
		t.Fatalf("did not complete the cutoff after disabling: %v", err)
	}
	if err := svc.dropDepletedSessions([]string{email}, true); err != nil {
		t.Fatalf("cutoff replay: %v", err)
	}
}

func TestDepletionStrictMixedActiveAndInactiveBatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const disabledEmail = "mixed-disabled@test"
	const activeEmail = "mixed-still-active@test"
	inbound, _ := setupDepletionCoreFixture(t, disabledEmail)
	both := []model.Client{
		{Email: disabledEmail, Enable: true, ID: "00000000-0000-4000-8000-000000000011"},
		{Email: activeEmail, Enable: true, ID: "00000000-0000-4000-8000-000000000012"},
	}
	inbound.Settings = clientsSettings(t, both)
	if err := database.GetDB().Model(inbound).Update("settings", inbound.Settings).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, inbound.Id, both); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("restart core with both clients: %v", err)
	}
	previous := XrayProcess()

	// Disable only the first client; strict cutoff must drop its sessions yet stay pending.
	both[0].Enable = false
	inbound.Settings = clientsSettings(t, both)
	if err := database.GetDB().Model(inbound).Update("settings", inbound.Settings).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", disabledEmail).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.dropDepletedSessions([]string{disabledEmail, activeEmail}, true); !errors.Is(err, ErrDepletionDesiredStatePending) {
		t.Fatalf("mixed batch err = %v, want ErrDepletionDesiredStatePending", err)
	}
	mid := XrayProcess()
	if mid == previous || previous.IsRunning() || !mid.IsRunning() {
		t.Fatal("mixed batch did not drop sessions for the already-disabled client")
	}

	// Disable the second client; cutoff now drops its sessions and confirms the batch.
	both[1].Enable = false
	inbound.Settings = clientsSettings(t, both)
	if err := database.GetDB().Model(inbound).Update("settings", inbound.Settings).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", activeEmail).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.dropDepletedSessions([]string{disabledEmail, activeEmail}, true); err != nil {
		t.Fatalf("converged mixed batch err = %v", err)
	}
	after := XrayProcess()
	if after == mid || mid.IsRunning() || !after.IsRunning() {
		t.Fatal("converged mixed batch did not drop sessions for the newly disabled client")
	}
	if err := svc.dropDepletedSessions([]string{disabledEmail, activeEmail}, true); err != nil || XrayProcess() != after {
		t.Fatalf("idempotent replay replaced core or failed: %v", err)
	}
}

func TestDepletionCancellationDuringStartedReplacementCompletesSafely(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "cancel-mid-replace@test"
	inbound, previous := setupDepletionCoreFixture(t, email)
	disableClientInInbound(t, inbound, email)

	reqCtx, cancelReq := context.WithCancel(t.Context())
	var stoppedOld atomic.Bool
	svc := &XrayService{stopCore: func(proc *xray.Process) error {
		// Client disconnects once irreversible core replacement has started.
		cancelReq()
		stoppedOld.Store(true)
		return proc.Stop()
	}}
	if err := svc.dropDepletedSessionsContext(reqCtx, []string{email}, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller err = %v, want context.Canceled (never acknowledge canceled caller)", err)
	}
	if !stoppedOld.Load() {
		t.Fatal("stopCore was not invoked")
	}
	after := XrayProcess()
	if after == previous || previous.IsRunning() || after == nil || !after.IsRunning() {
		t.Fatal("replacement did not complete safely after client disconnect")
	}
	if remoteDepletionInFlight.Load() {
		t.Fatal("admission leaked after mid-replacement cancellation")
	}
	// Master replay after lost acknowledgement must succeed idempotently without a second restart.
	if err := svc.dropDepletedSessionsContext(t.Context(), []string{email}, true); err != nil || XrayProcess() != after {
		t.Fatalf("idempotent replay after lost ack failed or restarted core: %v", err)
	}
}

func TestDepletionSlowAdmittedReceiverReplacesCoreAfterCallerTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	for _, tc := range []struct {
		name            string
		requireInactive bool
	}{
		{name: "modern_strict", requireInactive: true},
		{name: "legacy_client_depletion", requireInactive: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const email = "slow-cutoff-real@test"
			inbound, previous := setupDepletionCoreFixture(t, email)
			disableClientInInbound(t, inbound, email)

			db := database.GetDB()
			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			const hook = "test:slow_get_xray_config_barrier"
			if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
				if tx.Statement != nil && tx.Statement.Table == "inbounds" && remoteDepletionInFlight.Load() {
					once.Do(func() {
						close(entered)
						<-release
					})
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
				_ = db.Callback().Query().Remove(hook)
			})

			svc := &XrayService{}
			shortCtx, cancelShort := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancelShort()
			errCh := make(chan error, 1)
			go func() {
				errCh <- svc.dropDepletedSessionsContext(shortCtx, []string{email}, tc.requireInactive)
			}()
			<-entered
			<-shortCtx.Done()

			// Concurrent retry while admitted op is still working must fail fast without queuing.
			if err := svc.dropDepletedSessionsContext(t.Context(), []string{email}, true); !errors.Is(err, ErrDepletionReceiverBusy) {
				t.Fatalf("concurrent cutoff err = %v, want ErrDepletionReceiverBusy", err)
			}

			// Release barrier: admitted op completes core replacement despite expired caller context.
			close(release)
			if err := <-errCh; !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expired caller err = %v, want context.DeadlineExceeded", err)
			}
			after := XrayProcess()
			if after == previous || previous.IsRunning() || after == nil || !after.IsRunning() {
				t.Fatal("slow admitted receiver failed to replace core and cut depleted session after caller timeout")
			}
			if remoteDepletionInFlight.Load() {
				t.Fatal("remoteDepletionInFlight remained set after slow completion")
			}

			// Subsequent strict retry confirms immediately without a second core replacement.
			if err := svc.dropDepletedSessionsContext(t.Context(), []string{email}, true); err != nil {
				t.Fatalf("post-cutoff strict retry err = %v", err)
			}
			if XrayProcess() != after {
				t.Fatal("strict retry unnecessarily replaced already-converged core")
			}
		})
	}
}

type lostDepletionAddReply struct {
	command.UnimplementedHandlerServiceServer
	added   chan string
	partial bool
	calls   atomic.Int32
}

type depletionInboundAddCore struct {
	command.UnimplementedHandlerServiceServer
	lostReply bool
	added     chan string
	calls     atomic.Int32
}

func (c *depletionInboundAddCore) AddInbound(_ context.Context, req *command.AddInboundRequest) (*command.AddInboundResponse, error) {
	if c.calls.Add(1) > 1 {
		return nil, status.Error(codes.InvalidArgument, "subsequent add rejected")
	}
	c.added <- req.GetInbound().GetTag()
	if c.lostReply {
		return nil, status.Error(codes.Unavailable, "committed inbound add reply lost")
	}
	return &command.AddInboundResponse{}, nil
}

func TestDepletionCutoffAfterWholeInboundAdd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	for _, mode := range []string{"runtime-retry", "hot-lost-reply", "hot-partial"} {
		t.Run(mode, func(t *testing.T) {
			const email = "added-inbound@test"
			const rejectedEmail = "rejected-inbound@test"
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			core := grpc.NewServer()
			handler := &depletionInboundAddCore{lostReply: mode != "hot-partial", added: make(chan string, 1)}
			command.RegisterHandlerServiceServer(core, handler)
			statsService.RegisterStatsServiceServer(core, fakeProbeStatsServer{})
			go func() { _ = core.Serve(listener) }()
			t.Cleanup(core.Stop)
			t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
			_, previous := setupDepletionCoreFixture(t, "existing@test")
			before := previous.GetConfig()

			client := model.Client{ID: "00000000-0000-4000-8000-000000000012", Email: email, Enable: true}
			settings, err := json.Marshal(map[string]any{
				"decryption": "none",
				"clients": []model.Client{
					client,
					{ID: "00000000-0000-4000-8000-000000000013", Enable: true},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			inbound := &model.Inbound{
				UserId: 1, Tag: "possibly-added", Port: freeLoopbackPort(t), Enable: true,
				Protocol: model.VLESS, Settings: string(settings), StreamSettings: `{"network":"tcp"}`,
			}
			if err := database.GetDB().Create(inbound).Error; err != nil {
				t.Fatal(err)
			}
			if err := (&ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{client}); err != nil {
				t.Fatal(err)
			}
			port := previous.GetAPIPort()
			svc := &XrayService{}
			wantCode, wantCalls := codes.InvalidArgument, int32(2)
			if mode == "runtime-retry" {
				err = noderuntime.NewLocal(svc.LocalRuntimeDeps()).AddInbound(t.Context(), inbound)
			} else {
				var api xray.XrayAPI
				if err := api.Init(port); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(api.Close)
				config := inbound.GenXrayInboundConfig()
				raw, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				diff := &xray.HotDiff{AddedInbounds: []xray.InboundAddition{{Inbound: config, JSON: raw}}}
				if mode == "hot-partial" {
					rejected := *config
					rejected.Tag = "rejected"
					rejected.Settings = []byte(`{"decryption":"none","clients":[{"email":"` + rejectedEmail + `","id":"00000000-0000-4000-8000-000000000014"}]}`)
					raw, err := json.Marshal(&rejected)
					if err != nil {
						t.Fatal(err)
					}
					diff.AddedInbounds = append(diff.AddedInbounds, xray.InboundAddition{Inbound: &rejected, JSON: raw})
				} else {
					wantCode, wantCalls = codes.Unavailable, 1
				}
				failure := applyXrayHotDiffForProcess(previous, &api, diff)
				if failure.step != "add_inbound" || status.Code(failure.err) != wantCode {
					t.Fatalf("hot add failure = %+v, want %v from add_inbound", failure, wantCode)
				}
			}
			if mode == "runtime-retry" && status.Code(err) != wantCode {
				t.Fatalf("runtime add error = %v, want %v", err, wantCode)
			}
			if got := handler.calls.Load(); got != wantCalls {
				t.Fatalf("inbound add calls = %d, want %d", got, wantCalls)
			}
			select {
			case tag := <-handler.added:
				if tag != inbound.Tag {
					t.Fatalf("core accepted inbound %q, want %q", tag, inbound.Tag)
				}
			default:
				t.Fatal("core did not accept the first inbound")
			}
			if XrayProcess() != previous || !previous.IsRunning() || previous.GetConfig() != before ||
				slices.ContainsFunc(before.InboundConfigs, func(config xray.InboundConfig) bool { return config.Tag == inbound.Tag }) {
				t.Fatal("failed add changed the core or published an unverified config")
			}
			if previous.HasServedInactiveEmail(nil, []string{rejectedEmail}) {
				t.Fatal("definitively rejected inbound entered served history")
			}

			disableClientInInbound(t, inbound, email)
			if err := svc.dropDepletedSessions([]string{email}, true); err != nil {
				t.Fatal(err)
			}
			replacement := XrayProcess()
			if previous.IsRunning() || replacement == previous || !replacement.IsRunning() {
				t.Fatal("acknowledged the cutoff without replacing the core that accepted the inbound")
			}
			if err := svc.dropDepletedSessions([]string{email}, true); err != nil || XrayProcess() != replacement {
				t.Fatalf("replayed verified cutoff replaced the core: %v", err)
			}
		})
	}
}

func (s *lostDepletionAddReply) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	op, err := req.Operation.GetInstance()
	if err != nil {
		return nil, err
	}
	add, ok := op.(*command.AddUserOperation)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "unexpected mutation")
	}
	if s.partial {
		if s.calls.Add(1) > 1 {
			return nil, status.Error(codes.InvalidArgument, "second peer rejected")
		}
		s.added <- add.User.Email
		return &command.AlterInboundResponse{}, nil
	}
	s.added <- add.User.Email
	return nil, status.Error(codes.Unavailable, "committed add reply lost")
}

func TestDepletionCutoffAfterCommittedAddLostReply(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	for _, mode := range []string{"single", "batch", "hot-diff", "wireguard", "wireguard-partial"} {
		t.Run(mode, func(t *testing.T) {
			const email = "ambiguous-add@test"
			const clientID = "00000000-0000-4000-8000-000000000012"
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			core := grpc.NewServer()
			handler := &lostDepletionAddReply{added: make(chan string, 2), partial: mode == "wireguard-partial"}
			command.RegisterHandlerServiceServer(core, handler)
			statsService.RegisterStatsServiceServer(core, fakeProbeStatsServer{})
			go func() { _ = core.Serve(listener) }()
			t.Cleanup(core.Stop)
			t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
			inbound, previous := setupDepletionCoreFixture(t, "existing@test")
			if previous.HasServedInactiveEmail(nil, []string{email}) {
				t.Fatal("test client must not be in the initial roster")
			}
			port := previous.GetAPIPort()
			svc := &XrayService{}
			local := noderuntime.NewLocal(svc.LocalRuntimeDeps())
			user := map[string]any{"email": email, "id": clientID}
			wantCode := codes.Unavailable
			switch mode {
			case "wireguard", "wireguard-partial":
				wireguardInbound := &model.Inbound{Protocol: model.WireGuard, Tag: inbound.Tag}
				user["publicKey"] = base64.StdEncoding.EncodeToString(make([]byte, 32))
				user["allowedIPs"] = []string{"10.0.0.2/32"}
				if mode == "wireguard-partial" {
					var deviceKey [32]byte
					deviceKey[0] = 1
					user["wireguardDevices"] = []model.WireguardDevice{{
						Id: "second", Enable: true, PublicKey: base64.StdEncoding.EncodeToString(deviceKey[:]),
						AllowedIPs: []string{"10.0.0.3/32"},
					}}
					wantCode = codes.InvalidArgument
				}
				err = local.AddUsers(t.Context(), wireguardInbound, []noderuntime.UserAddOp{{User: user}})[0]
			case "single":
				err = local.AddUser(t.Context(), inbound, user)
			case "batch":
				err = local.AddUsers(t.Context(), inbound, []noderuntime.UserAddOp{{User: user}})[0]
			case "hot-diff":
				var api xray.XrayAPI
				if err := api.Init(port); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(api.Close)
				diff := &xray.HotDiff{AddedUsers: []xray.UserOp{{
					Email: email, Protocol: string(inbound.Protocol), Tag: inbound.Tag, User: user,
				}}}
				err = applyXrayHotDiffForProcess(previous, &api, diff).err
			}
			if status.Code(err) != wantCode {
				t.Fatalf("add returned %v, want %s", err, wantCode)
			}
			select {
			case got := <-handler.added:
				if got != email || len(handler.added) != 0 {
					t.Fatalf("unexpected committed adds: got %q, pending %d", got, len(handler.added))
				}
			default:
				t.Fatal("add did not reach the core")
			}
			if err := (&ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{{Email: email, ID: clientID, Enable: true}}); err != nil {
				t.Fatal(err)
			}
			disableClientInInbound(t, inbound, email)

			if err := svc.dropDepletedSessions([]string{email}, true); err != nil {
				t.Fatal(err)
			}
			replacement := XrayProcess()
			if previous.IsRunning() || replacement == previous || !replacement.IsRunning() {
				t.Fatal("acknowledged the cutoff without replacing the core that accepted the add")
			}
			if err := svc.dropDepletedSessions([]string{email}, true); err != nil || XrayProcess() != replacement {
				t.Fatalf("replayed verified cutoff replaced the core: %v", err)
			}
		})
	}
}

func TestTrafficRemovalReconcilesOnlyConfirmedAbsence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "traffic-absent@test"
	for _, code := range []codes.Code{codes.Unknown, codes.Unavailable} {
		t.Run(code.String(), func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			core := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
				if _, ok := req.(*statsService.SysStatsRequest); ok {
					return &statsService.SysStatsResponse{}, nil
				}
				if _, ok := req.(*command.AlterInboundRequest); !ok {
					return nil, status.Error(codes.InvalidArgument, "unexpected RPC")
				}
				return nil, status.Error(code, "user not found")
			}))
			command.RegisterHandlerServiceServer(core, command.UnimplementedHandlerServiceServer{})
			statsService.RegisterStatsServiceServer(core, statsService.UnimplementedStatsServiceServer{})
			go func() { _ = core.Serve(listener) }()
			t.Cleanup(core.Stop)
			t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
			inbound, process := setupDepletionCoreFixture(t, email)
			manager := noderuntime.GetManager()
			noderuntime.SetManager(noderuntime.NewManager((&XrayService{}).LocalRuntimeDeps()))
			t.Cleanup(func() { noderuntime.SetManager(manager) })
			original := process.GetConfig()
			desired := *original
			desired.InboundConfigs = slices.Clone(original.InboundConfigs)
			for i := range desired.InboundConfigs {
				if desired.InboundConfigs[i].Tag == inbound.Tag {
					desired.InboundConfigs[i].Settings = []byte(`{"clients":[],"decryption":"none"}`)
				}
			}
			batch := &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{
				action: trafficRemoveUser, inbound: *inbound, email: email,
			}}}
			restart := (&InboundService{}).applyTrafficMutationBatch(batch)
			lost, _ := process.AuthorizationLoss(&desired, false)
			ambiguous := code == codes.Unavailable
			if restart != ambiguous || lost != ambiguous || (process.GetConfig() == original) != ambiguous {
				t.Fatalf("restart=%t lost=%t snapshot unchanged=%t, ambiguous=%t",
					restart, lost, process.GetConfig() == original, ambiguous)
			}
			if !ambiguous {
				if lost, _ := process.AuthorizationLoss(process.GetConfig(), true); lost {
					t.Fatal("confirmed absence left a stale grant on an unchanged snapshot")
				}
			}
			if !process.HasServedInactiveEmail(nil, []string{email}) {
				t.Fatal("removal must preserve the evidence for a separate session cutoff")
			}
		})
	}
}

func TestTrafficDisableReconcilesOnlyConfirmedHandlerAbsence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	for _, tc := range []struct {
		name        string
		code        codes.Code
		message     string
		wantRestart bool
	}{
		{"successful removal", codes.OK, "", false},
		{"confirmed unknown", codes.Unknown, "not enough information for making a decision", false},
		{"unavailable with absence text", codes.Unavailable, "not enough information for making a decision", true},
		{"unknown not-found text", codes.Unknown, "handler not found", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			core := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
				if _, ok := req.(*statsService.SysStatsRequest); ok {
					return &statsService.SysStatsResponse{}, nil
				}
				if _, ok := req.(*command.RemoveInboundRequest); !ok {
					return nil, status.Error(codes.InvalidArgument, "unexpected RPC")
				}
				if tc.code == codes.OK {
					return &command.RemoveInboundResponse{}, nil
				}
				return nil, status.Error(tc.code, tc.message)
			}))
			command.RegisterHandlerServiceServer(core, command.UnimplementedHandlerServiceServer{})
			statsService.RegisterStatsServiceServer(core, statsService.UnimplementedStatsServiceServer{})
			go func() { _ = core.Serve(listener) }()
			t.Cleanup(core.Stop)
			t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
			inbound, process := setupDepletionCoreFixture(t, "handler-absent@test")
			manager := noderuntime.GetManager()
			noderuntime.SetManager(noderuntime.NewManager((&XrayService{}).LocalRuntimeDeps()))
			t.Cleanup(func() { noderuntime.SetManager(manager) })

			other := liveTestInbound(t)
			process.PutInbound(other.GenXrayInboundConfig())
			desired := *process.GetConfig()
			desired.InboundConfigs = slices.DeleteFunc(slices.Clone(desired.InboundConfigs), func(row xray.InboundConfig) bool {
				return row.Tag == inbound.Tag
			})
			batch := &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{
				action: trafficDisableInbound, inbound: *inbound,
			}}}
			if restart := (&InboundService{}).applyTrafficMutationBatch(batch); restart != tc.wantRestart {
				t.Fatalf("restart = %t, want %t for %s %q", restart, tc.wantRestart, tc.code, tc.message)
			}
			if got := hasSnapshotInbound(process.GetConfig(), inbound.Tag); got != tc.wantRestart {
				t.Fatalf("target remains in applied snapshot = %t, want %t", got, tc.wantRestart)
			}
			if !hasSnapshotInbound(process.GetConfig(), other.Tag) {
				t.Fatal("removal changed an unrelated handler")
			}
			if lost, _ := process.AuthorizationLoss(&desired, false); lost != tc.wantRestart {
				t.Fatalf("target still authorized = %t, want %t", lost, tc.wantRestart)
			}
		})
	}
}

func TestDepletionReceiverFastPathHelpers(t *testing.T) {
	db := setupDepletionConvergenceDB(t, "depletion_fastpath_helpers")
	nodeID := 42
	node := &model.Node{Id: nodeID, Name: "peer", Scheme: "http", Address: "127.0.0.1", Port: 2053, ApiToken: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}

	makeInbound := func(tag string, port int, enable bool, remote *int, proto model.Protocol, stream string) *model.Inbound {
		ib := &model.Inbound{
			UserId: 1, NodeID: remote, Tag: tag, Enable: true, Port: port,
			Protocol: proto, Settings: `{"clients":[]}`, StreamSettings: stream,
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		if !enable {
			if err := db.Model(ib).Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
		}
		return ib
	}

	localVLESS := makeInbound("local-vless", 42001, true, nil, model.VLESS, `{"network":"tcp"}`)
	localSecond := makeInbound("local-trojan", 42002, true, nil, model.Trojan, `{"network":"tcp"}`)
	disabledInbound := makeInbound("disabled-vless", 42003, false, nil, model.VLESS, `{"network":"tcp"}`)
	remoteInbound := makeInbound("remote-vless", 42004, true, &nodeID, model.VLESS, `{"network":"tcp"}`)
	wgInbound := makeInbound("local-wg", 42005, true, nil, model.WireGuard, `{}`)
	badSSInbound := makeInbound("bad-ss-reality", 42006, true, nil, model.Shadowsocks, `{"network":"tcp","security":"reality"}`)

	attach := func(email string, enable bool, inbounds ...*model.Inbound) {
		cl := &model.ClientRecord{Email: email, UUID: "00000000-0000-4000-8000-000000000001", Password: "pw", Enable: true}
		if err := db.Create(cl).Error; err != nil {
			t.Fatal(err)
		}
		if !enable {
			if err := db.Model(cl).Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
		}
		for _, ib := range inbounds {
			if err := db.Create(&model.ClientInbound{ClientId: cl.Id, InboundId: ib.Id}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}

	attach("active@test", true, localVLESS)
	attach("no-traffic-row@test", true, localSecond)
	attach("client-disabled@test", false, localVLESS)
	attach("traffic-disabled@test", true, localVLESS)
	attach("mixed-traffic@test", true, localVLESS, localSecond)
	attach("inbound-disabled@test", true, disabledInbound)
	attach("remote-only@test", true, remoteInbound)
	attach("wg-only@test", true, wgInbound)
	attach("bad-ss@test", true, badSSInbound)

	// Disable client_traffics on localVLESS for traffic-disabled and mixed-traffic.
	for _, em := range []string{"traffic-disabled@test", "mixed-traffic@test"} {
		ct := &xray.ClientTraffic{InboundId: localVLESS.Id, Email: em, Enable: true, Total: 1000}
		if err := db.Create(ct).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(ct).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: localVLESS.Id, Email: "active@test", Enable: true, Total: 1000, Up: 100}).Error; err != nil {
		t.Fatal(err)
	}

	all := []string{
		"active@test", "no-traffic-row@test", "client-disabled@test", "traffic-disabled@test", "mixed-traffic@test",
		"inbound-disabled@test", "remote-only@test", "wg-only@test", "bad-ss@test", "missing@test",
	}
	got, err := activeDepletionEmails(t.Context(), all)
	if err != nil {
		t.Fatalf("activeDepletionEmails: %v", err)
	}
	cfg, err := (&XrayService{}).getXrayConfig(db, false)
	if err != nil {
		t.Fatalf("getXrayConfig: %v", err)
	}
	wantFull := xray.ClientEmails(cfg)
	want := make(map[string]struct{})
	for _, em := range all {
		if _, ok := wantFull[em]; ok {
			want[em] = struct{}{}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("activeDepletionEmails = %v, want %v (must match getXrayConfig)", got, want)
	}

	// shouldMaintainBeforeDepletion: empty falls back to true, healthy & disabled rows skip writer.
	if ok, err := shouldMaintainBeforeDepletion(t.Context(), nil); err != nil || !ok {
		t.Fatalf("empty emails maintain = (%t, %v), want (true, nil)", ok, err)
	}
	if ok, err := shouldMaintainBeforeDepletion(t.Context(), []string{"active@test", "traffic-disabled@test"}); err != nil || ok {
		t.Fatalf("non-depleted maintain = (%t, %v), want (false, nil)", ok, err)
	}
	// Exceeding local quota triggers maintenance.
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "active@test").Update("up", 1000).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := shouldMaintainBeforeDepletion(t.Context(), []string{"active@test"}); err != nil || !ok {
		t.Fatalf("over-quota maintain = (%t, %v), want (true, nil)", ok, err)
	}
	// Fresh global traffic exceeding quota also triggers maintenance; stale does not.
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "active@test").Update("up", 10).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	gt := &model.ClientGlobalTraffic{Email: "active@test", Up: 1200, UpdatedAt: now}
	if err := db.Create(gt).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := shouldMaintainBeforeDepletion(t.Context(), []string{"active@test"}); err != nil || !ok {
		t.Fatalf("fresh global quota maintain = (%t, %v), want (true, nil)", ok, err)
	}
	if err := db.Model(gt).Where("email = ?", "active@test").UpdateColumn("updated_at", now-int64((globalTrafficFreshWindow+time.Minute)/time.Millisecond)).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := shouldMaintainBeforeDepletion(t.Context(), []string{"active@test"}); err != nil || ok {
		t.Fatalf("stale global quota maintain = (%t, %v), want (false, nil)", ok, err)
	}
}

func TestDepletionStrictConfirmFastPathSkipsConfigAndTrafficWriter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "fastpath-strict@test"
	inbound, previous := setupDepletionCoreFixture(t, email)
	db := database.GetDB()
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true, Total: 1000, Up: 10}).Error; err != nil {
		t.Fatal(err)
	}

	var fullInboundReads atomic.Int32
	const readHook = "test:count_full_inbound_reads"
	if err := db.Callback().Query().After("gorm:query").Register(readHook, func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		sql := tx.Statement.SQL.String()
		if tx.Statement.Table == "inbounds" && (strings.Contains(sql, "SELECT * FROM \"inbounds\"") || strings.Contains(sql, "SELECT * FROM `inbounds`")) {
			fullInboundReads.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(readHook) })

	parkWriter := func() func() {
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = submitTrafficWriteContext(context.Background(), func() error {
				close(entered)
				<-release
				return nil
			}, false)
		}()
		<-entered
		return func() {
			close(release)
			<-done
		}
	}

	svc := &XrayService{}
	// 1. Dirty/pending peer: still-active client returns pending fast while writer is blocked.
	unpark := parkWriter()
	shortCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	err := svc.dropDepletedSessionsContext(shortCtx, []string{email}, true)
	cancel()
	unpark()
	if !errors.Is(err, ErrDepletionDesiredStatePending) {
		t.Fatalf("dirty peer strict confirm err = %v, want ErrDepletionDesiredStatePending", err)
	}
	if fullInboundReads.Load() != 0 {
		t.Fatalf("dirty peer strict confirm read full inbounds %d times, want 0", fullInboundReads.Load())
	}
	if XrayProcess() != previous {
		t.Fatal("dirty peer strict confirm restarted core unexpectedly")
	}

	// 2. Disable client: real cutoff reads full inbounds and replaces core once.
	disableClientInInbound(t, inbound, email)
	if err := svc.dropDepletedSessionsContext(t.Context(), []string{email}, true); err != nil {
		t.Fatalf("cutoff after disable failed: %v", err)
	}
	after := XrayProcess()
	if after == previous || after == nil || !after.IsRunning() {
		t.Fatal("cutoff after disable did not replace running core")
	}
	if fullInboundReads.Load() == 0 {
		t.Fatal("expected full inbounds read during actual core replacement")
	}

	// 3. Post-cutoff replay acknowledges fast while writer is blocked, with 0 full inbound reads.
	fullInboundReads.Store(0)
	unpark = parkWriter()
	shortCtx, cancel = context.WithTimeout(t.Context(), 500*time.Millisecond)
	err = svc.dropDepletedSessionsContext(shortCtx, []string{email}, true)
	cancel()
	unpark()
	if err != nil {
		t.Fatalf("post-cutoff replay err = %v, want nil", err)
	}
	if fullInboundReads.Load() != 0 || XrayProcess() != after {
		t.Fatalf("post-cutoff replay reads=%d sameCore=%t, want 0 and true", fullInboundReads.Load(), XrayProcess() == after)
	}

	// 4. Unapplied over-quota client_traffics still runs maintenance, disables, and replaces core.
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", true).Error; err != nil {
		t.Fatal(err)
	}
	enabled := model.Client{Email: email, Enable: true, ID: "00000000-0000-4000-8000-000000000011"}
	if err := db.Model(inbound).Update("settings", clientsSettings(t, []model.Client{enabled})).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("restart with re-enabled client: %v", err)
	}
	servingAgain := XrayProcess()
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Updates(map[string]any{"enable": true, "up": 1500}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.dropDepletedSessionsContext(t.Context(), []string{email}, true); err != nil {
		t.Fatalf("over-quota strict cutoff failed: %v", err)
	}
	if XrayProcess() == servingAgain {
		t.Fatal("over-quota client was not cut off after maintenance")
	}
}
