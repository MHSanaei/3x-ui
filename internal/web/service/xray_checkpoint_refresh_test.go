package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	noderuntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestXrayCheckpointE2EDirectUserMutationsSurviveChildExit(t *testing.T) {
	binary := os.Getenv("XRAY_E2E_BINARY")
	if binary == "" {
		t.Skip("set XRAY_E2E_BINARY to the pinned core")
	}
	setupConflictDB(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.Link(binary, xray.GetBinaryPath()); err != nil {
		t.Fatalf("link pinned Xray: %v", err)
	}
	apiPort := freeLoopbackPort(t)
	template := fmt.Sprintf(`{
		"api":{"tag":"api","services":["HandlerService","StatsService"]},
		"inbounds":[
			{"tag":"api","listen":"127.0.0.1","port":%d,"protocol":"tunnel","settings":{"rewriteAddress":"127.0.0.1"}},
			{"tag":"udp-array","listen":"127.0.0.1","port":%d,"protocol":"tunnel","settings":{"allowedNetwork":["udp"],"rewriteAddress":"127.0.0.1"}},
			{"tag":"udp-string","listen":"127.0.0.1","port":%d,"protocol":"dokodemo-door","settings":{"network":"UDP","rewriteAddress":"127.0.0.1"}},
			{"tag":"ss-udp-array","listen":"127.0.0.1","port":%d,"protocol":"shadowsocks","settings":{"network":["udp"],"method":"aes-128-gcm","password":"fixture-only","email":"udp@test"}},
			{"tag":"tcp-and-udp","listen":"127.0.0.1","port":%d,"protocol":"tunnel","settings":{"network":["udp","tcp"],"rewriteAddress":"127.0.0.1"}}
		],
		"outbounds":[{"tag":"direct","protocol":"freedom"}],
		"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]}
	}`, apiPort, freeLoopbackPort(t), freeLoopbackPort(t), freeLoopbackPort(t), freeLoopbackPort(t))
	svc := &XrayService{}
	if err := svc.settingService.saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}

	const stableEmail, removedEmail, addedEmail = "rotate@test", "remove@test", "add@test"
	stable := model.Client{Email: stableEmail, ID: "11111111-1111-4111-8111-111111111111", Enable: true}
	removed := model.Client{Email: removedEmail, ID: "22222222-2222-4222-8222-222222222222", Enable: true}
	added := model.Client{Email: addedEmail, ID: "33333333-3333-4333-8333-333333333333", Enable: true}
	settings := mustJSON(t, map[string]any{"clients": []model.Client{stable, removed}, "decryption": "none"})
	inbound := &model.Inbound{
		UserId: 1, Tag: "checkpoint-refresh", Listen: "127.0.0.1", Port: freeLoopbackPort(t), Enable: true,
		Protocol: model.VLESS, Settings: string(settings), StreamSettings: `{"network":"tcp"}`,
	}
	db := database.GetDB()
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.inboundService.clientService.SyncInbound(nil, inbound.Id, []model.Client{stable, removed}); err != nil {
		t.Fatal(err)
	}
	manager := noderuntime.NewManager(svc.LocalRuntimeDeps())
	oldManager := noderuntime.GetManager()
	noderuntime.SetManager(manager)
	t.Cleanup(func() { noderuntime.SetManager(oldManager) })
	restoreProcess := SetXrayProcessForTest(nil)
	wasStopped := isManuallyStopped.Swap(false)
	t.Cleanup(func() {
		if process := currentXrayProcess(); process != nil && process.IsRunning() {
			_ = process.Stop()
		}
		savedCheckpoint.Store(nil)
		checkpointReadyCore.Store(nil)
		restoreProcess()
		isManuallyStopped.Store(wasStopped)
	})

	if err := svc.RestartXray(true); err != nil {
		t.Fatal(err)
	}
	first := currentXrayProcess()
	local := manager.Local()
	oldID := stable.ID
	stable.ID = "99999999-9999-4999-8999-999999999999"
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", stableEmail).Update("uuid", stable.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.inboundService.clientService.SyncInbound(nil, inbound.Id, []model.Client{stable, added}); err != nil {
		t.Fatal(err)
	}
	if _, err := local.UpdateUser(t.Context(), inbound, stableEmail, stable); err != nil {
		t.Fatal(err)
	}
	if err := local.RemoveUser(t.Context(), inbound, removedEmail); err != nil {
		t.Fatal(err)
	}
	if err := local.AddUser(t.Context(), inbound, map[string]any{"email": addedEmail, "id": added.ID}); err != nil {
		t.Fatal(err)
	}
	addUnbuildableCheckpointInbound(t)
	wait, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for saved := savedCheckpoint.Load(); saved == nil || *saved != sampleCheckpointStamp(first) || checkpointRefreshing.Load(); saved = savedCheckpoint.Load() {
		select {
		case <-wait.Done():
			t.Fatal("scheduled refresh did not save the coalesced user mutations")
		case <-tick.C:
		}
	}
	checkpoint, err := svc.loadXrayCheckpoint()
	if err != nil {
		t.Fatalf("load refreshed checkpoint: %v", err)
	}
	if err := svc.checkpointAuthorized(db, checkpoint); err != nil {
		t.Fatalf("refreshed checkpoint lacks current authority: %v", err)
	}
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("unrelated desired config error should still be returned")
	}
	recovered := currentXrayProcess()
	if recovered == first || recovered == nil || !recovered.IsRunning() {
		t.Fatal("updated checkpoint failed to launch a replacement after child exit")
	}
	if err := recovered.CheckEffectiveReady(t.Context(), time.Second, checkpoint); err != nil {
		t.Fatalf("recovered child does not match the confirmed active roster: %v", err)
	}
	// A recovered child already has verified evidence. Even a forced retry
	// with a transient database error must leave that evidence on disk.
	if saved := savedCheckpoint.Load(); saved == nil || saved.process != recovered {
		t.Fatal("checkpoint recovery did not initialize its verified stamp")
	}
	savedCheckpoint.Store(nil)
	const faultName = "fixture:transient-checkpoint-read"
	injected := false
	if err := db.Callback().Query().Before("gorm:query").Register(faultName, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" {
			injected = true
			tx.AddError(context.DeadlineExceeded)
		}
	}); err != nil {
		t.Fatal(err)
	}
	svc.refreshVerifiedCheckpoint()
	if err := db.Callback().Query().Remove(faultName); err != nil {
		t.Fatal(err)
	}
	if !injected || savedCheckpoint.Load() != nil {
		t.Fatal("transient refresh did not leave the checkpoint dirty")
	}
	if _, err := svc.loadXrayCheckpoint(); err != nil {
		t.Fatalf("transient read discarded the verified checkpoint: %v", err)
	}
	if err := recovered.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected second recovery result: %v", err)
	}
	second := currentXrayProcess()
	if second == nil || second == recovered || !second.IsRunning() {
		t.Fatal("transient refresh failure prevented a subsequent recovery")
	}
	recovered = second

	for _, entry := range recovered.GetConfig().InboundConfigs {
		if entry.Tag != inbound.Tag {
			continue
		}
		clients, err := ParseInboundSettingsClients(string(entry.Settings))
		if err != nil || len(clients) != 2 {
			t.Fatalf("recovered wrong client count: %d, %v", len(clients), err)
		}
		for _, client := range clients {
			if client.Email == removedEmail || client.ID == oldID {
				t.Fatal("recovered a revoked credential")
			}
		}
		return
	}
	t.Fatal("recovery omitted the live handler")
}

func TestColdLaunchKeepsRuntimeAPIGatedUntilReady(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, old := setupDepletionCoreFixture(t, "cold-ready@test")
	entered := make(chan *xray.Process, 1)
	resume := make(chan struct{})
	t.Cleanup(SetXrayReadinessForTest(func(_ context.Context, process *xray.Process) error {
		entered <- process
		<-resume
		return nil
	}))
	service := &XrayService{}
	done := make(chan error, 1)
	go func() { done <- service.RestartXray(true) }()
	defer func() {
		close(resume)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case candidate := <-entered:
		port := candidate.GetAPIPort()
		if candidate == old || port == 0 || XrayCredentialEndpoint(port) != candidate {
			t.Error("launching child lost attribution")
		}
		if service.GetXrayAPIPort() != 0 || service.IsXrayRunning() {
			t.Error("runtime clients could mutate the candidate during readiness")
		}
	case <-time.After(5 * time.Second):
		t.Error("Xray did not enter readiness")
	}
}
