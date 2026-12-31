package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// launchCoreAPI answers behind the fake core's API port and records the users it is asked to remove.
type launchCoreAPI struct {
	command.UnimplementedHandlerServiceServer
	statsService.UnimplementedStatsServiceServer
	mu       sync.Mutex
	removed  []string
	onRemove func(email string) error
}

func (a *launchCoreAPI) GetSysStats(context.Context, *statsService.SysStatsRequest) (*statsService.SysStatsResponse, error) {
	return &statsService.SysStatsResponse{Uptime: 1}, nil
}

func (a *launchCoreAPI) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	op, err := req.GetOperation().GetInstance()
	if err != nil {
		return nil, err
	}
	if remove, ok := op.(*command.RemoveUserOperation); ok {
		if a.onRemove != nil {
			if err := a.onRemove(remove.GetEmail()); err != nil {
				return nil, err
			}
		}
		a.mu.Lock()
		a.removed = append(a.removed, req.GetTag()+":"+remove.GetEmail())
		a.mu.Unlock()
	}
	return &command.AlterInboundResponse{}, nil
}

func (a *launchCoreAPI) removals() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.removed)
}

type launchRemovalFixture struct {
	svc      *XrayService
	api      *launchCoreAPI
	launches string
}

const launchRemovalTag = "launch-removal"

// newLaunchRemovalFixture seeds one VLESS inbound holding emails behind a core that needs delay to start.
func newLaunchRemovalFixture(t *testing.T, delay time.Duration, emails ...string) *launchRemovalFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	api := &launchCoreAPI{}
	server := grpc.NewServer()
	command.RegisterHandlerServiceServer(server, api)
	statsService.RegisterStatsServiceServer(server, api)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
	t.Setenv("TESTXRAY_DELAY_MS", strconv.FormatInt(delay.Milliseconds(), 10))

	launches := t.TempDir()
	svc, _ := setupStageBReadinessFixture(t,
		testxray.CoreScriptWithPreStart("26.10.21", true, fmt.Sprintf(`: > "%s/$$"`, launches)))
	previous := panelruntime.GetManager()
	panelruntime.SetManager(panelruntime.NewManager(svc.LocalRuntimeDeps()))
	t.Cleanup(func() { panelruntime.SetManager(previous) })

	seedLaunchRemovalInbound(t, emails...)
	return &launchRemovalFixture{svc: svc, api: api, launches: launches}
}

// seedLaunchRemovalInbound stores one local VLESS inbound whose clients are emails.
func seedLaunchRemovalInbound(t *testing.T, emails ...string) {
	t.Helper()
	clients := make([]model.Client, len(emails))
	for i, email := range emails {
		clients[i] = model.Client{Email: email, Enable: true, ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)}
	}
	inbound := &model.Inbound{
		UserId: 1, Tag: launchRemovalTag, Listen: "127.0.0.1", Port: freeLoopbackPort(t), Enable: true, Protocol: model.VLESS,
		Settings:       string(mustJSON(t, map[string]any{"clients": clients, "decryption": "none"})),
		StreamSettings: `{"network":"tcp"}`,
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, inbound.Id, clients); err != nil {
		t.Fatal(err)
	}
}

func (f *launchRemovalFixture) launchCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(f.launches)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// startLaunch returns once the core process of launch number n exists and is still starting.
func (f *launchRemovalFixture) startLaunch(t *testing.T, n int) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f.svc.RestartXrayFrom(false, XrayOriginWatchdog) }()
	deadline := time.Now().Add(5 * time.Second)
	for f.launchCount(t) < n {
		if time.Now().After(deadline) {
			t.Fatalf("launch %d never started", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return done
}

// removeClient deletes a client the way the panel's delete request does, restart flag included.
func (f *launchRemovalFixture) removeClient(email string) error {
	needRestart, err := (&ClientService{}).DeleteByEmail(&InboundService{}, email, false)
	if needRestart {
		f.svc.SetToNeedRestart()
	}
	return err
}

func (f *launchRemovalFixture) deleteClient(t *testing.T, email string) {
	t.Helper()
	if err := f.removeClient(email); err != nil {
		t.Fatalf("delete %s: %v", email, err)
	}
}

func servedEmails(process *xray.Process) []string {
	emails := make([]string, 0)
	for email := range xray.ClientEmails(process.GetConfig()) {
		emails = append(emails, email)
	}
	slices.Sort(emails)
	return emails
}

func TestClientDeletedDuringStartupIsRemovedFromTheStartingCore(t *testing.T) {
	for _, restartOnDisable := range []bool{true, false} {
		t.Run(fmt.Sprintf("restart_on_disable_%t", restartOnDisable), func(t *testing.T) {
			f := newLaunchRemovalFixture(t, 400*time.Millisecond, "keep@test", "gone@test")
			setRestartOnClientDisable(t, restartOnDisable)

			launch := f.startLaunch(t, 1)
			f.deleteClient(t, "gone@test")
			if err := <-launch; err != nil {
				t.Fatalf("launch with a delete during startup = %v, want the core published", err)
			}
			core := currentXrayProcess()
			if !f.svc.IsXrayRunning() || f.launchCount(t) != 1 {
				t.Fatalf("running=%t after %d launches, want the first launch serving", f.svc.IsXrayRunning(), f.launchCount(t))
			}
			if got, want := f.api.removals(), []string{launchRemovalTag + ":gone@test"}; !slices.Equal(got, want) {
				t.Fatalf("users removed over the core API = %v, want %v", got, want)
			}
			if got, want := servedEmails(core), []string{"keep@test"}; !slices.Equal(got, want) {
				t.Fatalf("published core serves %v, want %v", got, want)
			}
			if xrayState.hasUnresolvedRevocation(core) {
				t.Fatal("the removal is still recorded as unresolved on a core that no longer grants it")
			}

			// The deleted client could reach the core before the removal: its sessions end with one replacement.
			f.svc.ApplyPendingRestart()
			wantLaunches := 1
			if restartOnDisable {
				wantLaunches = 2
			}
			if f.launchCount(t) != wantLaunches || !f.svc.IsXrayRunning() {
				t.Fatalf("after the tick: %d launches running=%t, want %d launches and a running core",
					f.launchCount(t), f.svc.IsXrayRunning(), wantLaunches)
			}
			f.svc.ApplyPendingRestart()
			if f.launchCount(t) != wantLaunches {
				t.Fatalf("a second tick launched again: %d launches, want %d", f.launchCount(t), wantLaunches)
			}
		})
	}
}

// Seventeen removals, each landing while a launch is in flight, used to end seventeen launches (authority_changed).
func TestRemovalsDuringStartupCostOneLaunch(t *testing.T) {
	writers := map[string]func(){
		"session_drop_request": func() { _ = markSessionDropPending() },
		"unapplied_revocation": func() { xrayState.noteLocalRevocation() },
	}
	for name, removal := range writers {
		t.Run(name, func(t *testing.T) {
			f := newLaunchRemovalFixture(t, 400*time.Millisecond, "keep@test")

			launch := f.startLaunch(t, 1)
			for range 17 {
				removal()
			}
			if err := <-launch; err != nil {
				t.Fatalf("launch with removals during startup = %v, want the core published", err)
			}
			if !f.svc.IsXrayRunning() || f.launchCount(t) != 1 || xrayState.launchingProcess() != nil {
				t.Fatalf("running=%t launches=%d, want one launch serving", f.svc.IsXrayRunning(), f.launchCount(t))
			}
			// The core started after every request and never granted what they removed.
			f.svc.ApplyPendingRestart()
			if f.launchCount(t) != 1 {
				t.Fatalf("the tick replaced a core that already satisfied the requests: %d launches", f.launchCount(t))
			}
		})
	}
}

func TestRemovalWhileEarlierRemovalsAreAppliedIsTakenOutAfterPublication(t *testing.T) {
	f := newLaunchRemovalFixture(t, 400*time.Millisecond, "keep@test", "first@test", "second@test")
	setRestartOnClientDisable(t, false)
	var once sync.Once
	f.api.onRemove = func(string) (err error) {
		once.Do(func() { err = f.removeClient("second@test") })
		return err
	}

	launch := f.startLaunch(t, 1)
	f.deleteClient(t, "first@test")
	if err := <-launch; err != nil {
		t.Fatalf("launch = %v, want the core published", err)
	}
	if f.launchCount(t) != 1 || !f.svc.IsXrayRunning() {
		t.Fatalf("running=%t launches=%d, want one launch serving", f.svc.IsXrayRunning(), f.launchCount(t))
	}
	want := []string{launchRemovalTag + ":first@test", launchRemovalTag + ":second@test"}
	if got := f.api.removals(); !slices.Equal(got, want) {
		t.Fatalf("users removed over the core API = %v, want %v", got, want)
	}
	if got := servedEmails(currentXrayProcess()); !slices.Equal(got, []string{"keep@test"}) {
		t.Fatalf("published core serves %v, want only keep@test", got)
	}
}

func TestLaterPassWithNothingToRemoveKeepsTheReplacementOfTheEarlierOne(t *testing.T) {
	f := newLaunchRemovalFixture(t, 400*time.Millisecond, "keep@test", "gone@test")
	setRestartOnClientDisable(t, true)
	// A removal elsewhere lands while gone@test is taken out, so the published core is checked again.
	f.api.onRemove = func(string) error {
		xrayState.noteLocalRevocation()
		return nil
	}

	launch := f.startLaunch(t, 1)
	f.deleteClient(t, "gone@test")
	if err := <-launch; err != nil {
		t.Fatalf("launch = %v, want the core published", err)
	}
	f.svc.ApplyPendingRestart()
	if f.launchCount(t) != 2 || !f.svc.IsXrayRunning() {
		t.Fatalf("after the tick: %d launches running=%t, want the core that granted gone@test replaced once",
			f.launchCount(t), f.svc.IsXrayRunning())
	}
}

func TestRemovalThePublishedCoreRefusesIsLeftToTheReconcile(t *testing.T) {
	f := newLaunchRemovalFixture(t, 400*time.Millisecond, "keep@test", "first@test", "second@test")
	setRestartOnClientDisable(t, false)
	isNeedXrayReconcile.Store(false)
	var calls atomic.Int32
	f.api.onRemove = func(string) error {
		if calls.Add(1) == 1 {
			return f.removeClient("second@test")
		}
		return status.Error(codes.Internal, "injected removal failure")
	}

	launch := f.startLaunch(t, 1)
	f.deleteClient(t, "first@test")
	if err := <-launch; err != nil {
		t.Fatalf("launch = %v, want the core that took the first removal kept serving", err)
	}
	core := currentXrayProcess()
	if f.launchCount(t) != 1 || !f.svc.IsXrayRunning() {
		t.Fatalf("running=%t launches=%d, want one launch serving", f.svc.IsXrayRunning(), f.launchCount(t))
	}
	if got, want := servedEmails(core), []string{"keep@test", "second@test"}; !slices.Equal(got, want) {
		t.Fatalf("published core is recorded as serving %v, want %v until the reconcile", got, want)
	}
	if !isNeedXrayReconcile.Load() || !xrayState.hotStateUnconfirmed() || !xrayState.hasUnresolvedRevocation(core) {
		t.Fatalf("reconcile armed=%t unconfirmed=%t unresolved=%t, want the refused removal left to an urgent reconcile",
			isNeedXrayReconcile.Load(), xrayState.hotStateUnconfirmed(), xrayState.hasUnresolvedRevocation(core))
	}
}

// Relay readiness needs a real core, so this drives the step on a started core instead of a whole launch.
func TestTuicRelayChangeDuringStartupIsLeftToTheReconcile(t *testing.T) {
	f := newLaunchRemovalFixture(t, 0, "keep@test", "gone@test")
	isNeedXrayReconcile.Store(false)
	tuicClients := func(emails ...string) string {
		clients := make([]map[string]string, len(emails))
		for i, email := range emails {
			clients[i] = map[string]string{"id": fmt.Sprintf("10000000-0000-4000-8000-%012d", i+1), "password": "relay-secret", "email": email}
		}
		return string(mustJSON(t, map[string]any{"clients": clients}))
	}
	tuicInbound := &model.Inbound{
		UserId: 1, Tag: "launch-tuic", Listen: "127.0.0.1", Port: freeLoopbackPort(t), Enable: true,
		Protocol: model.TUIC, Settings: tuicClients("keep@test", "gone@test"),
	}
	if err := database.GetDB().Create(tuicInbound).Error; err != nil {
		t.Fatal(err)
	}
	launched, err := f.svc.GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	core := xray.NewTestProcess(launched, filepath.Join(t.TempDir(), "config.json"))
	if err := core.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Stop() })
	if _, _, err := f.svc.verifyXrayStartup(t.Context(), core, false); err != nil {
		t.Fatalf("core did not become ready: %v", err)
	}

	if err := database.GetDB().Model(tuicInbound).Update("settings", tuicClients("keep@test")).Error; err != nil {
		t.Fatal(err)
	}
	f.deleteClient(t, "gone@test")
	var failure hotApplyFailure
	state, err := f.svc.applyChangesToLaunchedCore(t.Context(), core, &failure)
	if err != nil {
		t.Fatalf("applying the removal = %v, want the relay change set aside", err)
	}
	if got, want := f.api.removals(), []string{launchRemovalTag + ":gone@test"}; !slices.Equal(got, want) {
		t.Fatalf("users removed over the core API = %v, want %v", got, want)
	}
	relays := 0
	for _, inbound := range state.config.InboundConfigs {
		if inbound.TuicRelay {
			relays++
			if !strings.Contains(string(inbound.Settings), "gone@test") {
				t.Fatalf("recorded relay settings = %s, want the relay the core started with, gone@test included", inbound.Settings)
			}
		}
	}
	if relays != 1 || core.GetConfig() != state.config {
		t.Fatalf("recorded config holds %d relays (adopted=%t), want the one launched relay", relays, core.GetConfig() == state.config)
	}
	if !isNeedXrayReconcile.Load() {
		t.Fatal("the relay still differs from the desired one and no reconcile was armed")
	}
}

func TestStartingCoreThatCannotTakeTheRemovalIsReplaced(t *testing.T) {
	cases := map[string]func(t *testing.T, f *launchRemovalFixture){
		"change_without_a_runtime_api": func(t *testing.T, _ *launchRemovalFixture) {
			settings := &SettingService{}
			template, err := settings.GetXrayConfigTemplate()
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(template, `"loglevel":"warning"`, `"loglevel":"error"`, 1)
			if changed == template {
				t.Fatal("the template has no loglevel to change")
			}
			if err := settings.saveSetting("xrayTemplateConfig", changed); err != nil {
				t.Fatal(err)
			}
		},
		"core_refuses_the_removal": func(_ *testing.T, f *launchRemovalFixture) {
			f.api.onRemove = func(string) error { return status.Error(codes.Internal, "injected removal failure") }
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			f := newLaunchRemovalFixture(t, 400*time.Millisecond, "keep@test", "gone@test")
			isNeedXrayReconcile.Store(false)

			launch := f.startLaunch(t, 1)
			arrange(t, f)
			f.deleteClient(t, "gone@test")
			if err := <-launch; !errors.Is(err, errXrayAuthorityChanged) {
				t.Fatalf("launch = %v, want errXrayAuthorityChanged", err)
			}
			if currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
				t.Fatal("a core still granting the deleted client was published or left running")
			}
			if !isNeedXrayReconcile.Load() {
				t.Fatal("the replaced launch did not arm a reconcile")
			}

			f.api.onRemove = nil
			if err := f.svc.RestartXrayFrom(false, XrayOriginWatchdog); err != nil {
				t.Fatalf("launch from the current config = %v", err)
			}
			if got := servedEmails(currentXrayProcess()); !slices.Equal(got, []string{"keep@test"}) || f.launchCount(t) != 2 {
				t.Fatalf("second launch serves %v after %d launches, want keep@test after 2", got, f.launchCount(t))
			}
		})
	}
}

func TestRevocationStillCancelsARecoveryLaunchPromptly(t *testing.T) {
	f := newLaunchRemovalFixture(t, 0, "keep@test")
	if err := f.svc.RestartXray(true); err != nil {
		t.Fatalf("start the core whose config is restored: %v", err)
	}
	prior := currentXrayProcess().GetConfig()
	// Recovery only restores a config the desired one still contains in full.
	seedInboundConflict(t, "added-after-start", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
	_ = currentXrayProcess().Stop()
	t.Setenv("TESTXRAY_DELAY_MS", "2000")

	restored := make(chan error, 1)
	go func() {
		lock.Lock()
		defer lock.Unlock()
		_, err := f.svc.restoreAdditiveXrayConfig(&xrayRecoveryCandidate{config: prior, generation: database.ConnectionGeneration()})
		restored <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for f.launchCount(t) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("recovery launch never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	revoked := time.Now()
	xrayState.noteLocalRevocation()
	if err := <-restored; !errors.Is(err, errXrayRecoveryStale) {
		t.Fatalf("recovery across a revocation = %v, want errXrayRecoveryStale", err)
	}
	if waited := time.Since(revoked); waited > 1500*time.Millisecond {
		t.Fatalf("recovery ran %s after the revocation instead of being canceled", waited)
	}
	if currentXrayProcess().IsRunning() || xrayState.launchingProcess() != nil {
		t.Fatal("a restored core predating the revocation was published or left running")
	}
}

// The stand-in API only records the request: the pinned core says whether the user is gone.
func TestXrayE2EClientDeletedDuringStartupIsRemovedFromTheStartingCore(t *testing.T) {
	prepareXrayMoveE2E(t)
	resetXrayAdmissionGlobals(t)
	svc := new(XrayService)
	previous := panelruntime.GetManager()
	panelruntime.SetManager(panelruntime.NewManager(svc.LocalRuntimeDeps()))
	t.Cleanup(func() { panelruntime.SetManager(previous) })
	seedLaunchRemovalInbound(t, "keep@test", "gone@test")

	// The core is ready and not yet published, so the delete finds no core to remove the client from.
	var deleteErr error
	deleted := false
	svc.beforePromoteLaunching = func() {
		if !deleted {
			deleted = true
			_, deleteErr = (&ClientService{}).DeleteByEmail(&InboundService{}, "gone@test", false)
		}
	}
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil || deleteErr != nil || !deleted {
		t.Fatalf("launch = %v, delete = %v (ran=%t), want the core published after the delete", err, deleteErr, deleted)
	}
	core := currentXrayProcess()
	api := xray.XrayAPI{}
	if err := api.InitForProcess(core.GetAPIPort(), core); err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	for email, want := range map[string]bool{"keep@test": true, "gone@test": false} {
		got, err := api.HasInboundUser(t.Context(), email)
		if err != nil || got != want {
			t.Fatalf("core holds %s = %t, %v; want %t", email, got, err, want)
		}
	}
	if got := servedEmails(core); !slices.Equal(got, []string{"keep@test"}) {
		t.Fatalf("published core is recorded as serving %v, want only keep@test", got)
	}
}
