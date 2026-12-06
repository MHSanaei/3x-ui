package service

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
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

type recordingDepletionDropRuntime struct {
	fakeNodeRuntime
	mu          sync.Mutex
	dropped     [][]string
	restartHits int
	block       chan struct{}
	entered     chan struct{}
}

func (r *recordingDepletionDropRuntime) RestartXray(context.Context) error {
	r.mu.Lock()
	r.restartHits++
	r.mu.Unlock()
	return nil
}

func (r *recordingDepletionDropRuntime) DropDepletedSessions(ctx context.Context, emails []string) error {
	r.mu.Lock()
	r.dropped = append(r.dropped, slices.Clone(emails))
	r.mu.Unlock()
	if r.entered != nil {
		select {
		case r.entered <- struct{}{}:
		default:
		}
	}
	if r.block != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.block:
		}
	}
	return nil
}

func TestRestartRemoteNodesOnDepletionUsesCoalescedDropAndFansOut(t *testing.T) {
	setupConflictDB(t)
	setRestartOnClientDisable(t, false)
	if err := (&SettingService{}).saveSetting(restartOnDepletedKey, "true"); err != nil {
		t.Fatal(err)
	}

	slowNodeID, _ := setupNodeRuntime(t)
	fastNode := &model.Node{Name: "fast-node", Address: "127.0.0.1", Port: 2097, ApiToken: "tok", Enable: true, Status: "online"}
	if err := database.GetDB().Create(fastNode).Error; err != nil {
		t.Fatal(err)
	}

	slowRT := &recordingDepletionDropRuntime{block: make(chan struct{}), entered: make(chan struct{}, 1)}
	fastRT := &recordingDepletionDropRuntime{entered: make(chan struct{}, 1)}
	panelruntime.GetManager().SetRuntimeOverride(slowNodeID, slowRT)
	panelruntime.GetManager().SetRuntimeOverride(fastNode.Id, fastRT)
	t.Cleanup(func() {
		close(slowRT.block)
	})

	(&InboundService{}).restartRemoteNodesOnDepletion(map[int][]string{
		slowNodeID:  {"slow@test"},
		fastNode.Id: {"fast-a@test", "fast-b@test"},
	})

	select {
	case <-fastRT.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("healthy sibling node was blocked behind slow node depletion restart")
	}
	select {
	case <-slowRT.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("slow node never received DropDepletedSessions")
	}

	fastRT.mu.Lock()
	defer fastRT.mu.Unlock()
	if fastRT.restartHits != 0 {
		t.Fatalf("generic RestartXray hits = %d, want 0", fastRT.restartHits)
	}
	want := []string{"fast-a@test", "fast-b@test"}
	if len(fastRT.dropped) != 1 || !slices.Equal(fastRT.dropped[0], want) {
		t.Fatalf("DropDepletedSessions emails = %v, want [%v]", fastRT.dropped, want)
	}
}
