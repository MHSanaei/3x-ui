package service

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// An additive recovery child whose stop failed must stay tracked, so no later
// restart can launch a second process beside it.
func TestRecoveryKeepsAnUnreapedChildTracked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := setupDepletionCoreFixture(t, "unreaped-additive@fixture")
	seedInboundConflict(t, "unreaped-added", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
	previousReadiness := xrayReadiness
	xrayReadiness = func(context.Context, *xray.Process) error { return errors.New("not ready") }
	t.Cleanup(func() { xrayReadiness = previousReadiness })
	stopErr := errors.New("injected stop failure")
	svc := &XrayService{stopCore: func(*xray.Process) error { return stopErr }}
	t.Cleanup(func() {
		if process := xrayState.unreapedLaunch(); process != nil {
			_ = process.Stop()
			xrayState.clearLaunching(process)
		}
	})
	candidate := &xrayRecoveryCandidate{config: first.GetConfig(), generation: database.ConnectionGeneration()}
	recovered, err := svc.attemptXrayRecovery(candidate, &xray.LifecycleEvent{})
	if recovered != nil || !errors.Is(err, errXrayCandidateNotReaped) || !errors.Is(err, stopErr) {
		t.Fatalf("unreaped recovery = %v, %v", recovered, err)
	}
	launching := xrayState.unreapedLaunch()
	if launching == nil || !launching.IsRunning() {
		t.Fatal("an unreaped recovery child was not tracked")
	}
	if xrayState.pendingRecovery() == nil {
		t.Fatal("an unreaped recovery lost its pending candidate")
	}
	pid, _ := launching.LifecycleState()
	if err := (&XrayService{}).RestartXrayFrom(true, XrayOriginManual); !errors.Is(err, errXrayCandidateNotReaped) {
		t.Fatalf("a second restart was not blocked: %v", err)
	}
	if after := xrayState.unreapedLaunch(); after != launching {
		t.Fatalf("a second restart replaced the unreaped child %d", pid)
	}
}

// The checkpoint path has the same obligation: a child that would not stop
// must be tracked instead of disappearing before publication.
func TestCheckpointKeepsAnUnreapedChildTracked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := setupDepletionCoreFixture(t, "unreaped-checkpoint@fixture")
	svc := &XrayService{}
	svc.saveXrayCheckpoint(first.GetConfig())
	addUnbuildableCheckpointInbound(t)
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}
	previousReadiness := xrayReadiness
	xrayReadiness = func(context.Context, *xray.Process) error { return errors.New("not ready") }
	t.Cleanup(func() { xrayReadiness = previousReadiness })
	stopErr := errors.New("injected stop failure")
	svc.stopCore = func(*xray.Process) error { return stopErr }
	t.Cleanup(func() {
		if process := xrayState.unreapedLaunch(); process != nil {
			_ = process.Stop()
			xrayState.clearLaunching(process)
		}
	})
	restored, err := svc.restoreXrayCheckpoint(&xray.LifecycleEvent{})
	if restored != nil || !errors.Is(err, errXrayCandidateNotReaped) || !errors.Is(err, stopErr) {
		t.Fatalf("unreaped checkpoint = %v, %v", restored, err)
	}
	launching := xrayState.unreapedLaunch()
	if launching == nil || !launching.IsRunning() {
		t.Fatal("an unreaped checkpoint child was not tracked")
	}
	if svc.IsXrayRunning() {
		t.Fatal("an unreaped checkpoint child was published as the running core")
	}
	if err := (&XrayService{}).RestartXrayFrom(true, XrayOriginManual); !errors.Is(err, errXrayCandidateNotReaped) {
		t.Fatalf("a second restart was not blocked: %v", err)
	}
}

// A restored database rolls back the durable epoch while the local epoch file
// keeps the newer value, so a same-GUID checkpoint cannot be reused.
func TestCheckpointInvalidatesAfterADatabaseRollback(t *testing.T) {
	setupConflictDB(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{{
		Tag: "epoch", Port: 12345, Protocol: "vless", Settings: []byte(`{"clients":[]}`),
	}}}
	svc.saveXrayCheckpoint(cfg)
	epoch, err := svc.checkpointEpoch(false)
	if err != nil || epoch != 1 {
		t.Fatalf("first checkpoint epoch = %d, %v; want 1", epoch, err)
	}
	svc.saveXrayCheckpoint(cfg)
	epoch, err = readCheckpointEpoch()
	if err != nil || epoch != 2 {
		t.Fatalf("second durable epoch = %d, %v; want 2", epoch, err)
	}
	// Restore an older setting from the same panel while the local witness
	// remains on disk. The fresh service must not accept the checkpoint.
	if err := (&SettingService{}).saveSetting(xrayCheckpointEpochKey, "1"); err != nil {
		t.Fatal(err)
	}
	reopened := &XrayService{}
	if _, err := reopened.loadXrayCheckpoint(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback load error = %v, want the checkpoint invalidated", err)
	}
	stored, err := checkpointDatabaseEpoch(database.GetDB())
	if err != nil || stored != 3 {
		t.Fatalf("database epoch after rollback = %d, %v; want 3", stored, err)
	}
}

// A node egress bridge is synthesized from current node authority; disabling
// or removing the node must reject the stored checkpoint.
func TestCheckpointRejectsChangedNodeEgressAuthority(t *testing.T) {
	client := model.Client{Email: "node-egress@fixture", Enable: true, ID: "11111111-1111-4111-8111-111111111111"}
	svc, _, _ := newCheckpointAuthorizationFixture(t, client)
	node := &model.Node{Name: "egress", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, OutboundTag: "direct"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	cfg, err := svc.GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.checkpointAuthorized(database.GetDB(), cfg); err != nil {
		t.Fatalf("baseline node egress authorization: %v", err)
	}
	if err := database.GetDB().Model(node).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.checkpointAuthorized(database.GetDB(), cfg); !errors.Is(err, errXrayRecoveryStale) {
		t.Fatalf("disabled node egress error = %v", err)
	}
	if err := database.GetDB().Model(node).Update("enable", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(node).Update("outbound_tag", "removed-target").Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.checkpointAuthorized(database.GetDB(), cfg); !errors.Is(err, errXrayRecoveryStale) {
		t.Fatalf("changed node egress target error = %v", err)
	}
}
