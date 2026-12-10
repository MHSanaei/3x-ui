package service

import (
	"fmt"
	"os"
	"testing"
	"time"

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
		"inbounds":[{"tag":"api","listen":"127.0.0.1","port":%d,"protocol":"tunnel","settings":{"rewriteAddress":"127.0.0.1"}}],
		"outbounds":[{"tag":"direct","protocol":"freedom"}],
		"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]}
	}`, apiPort)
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
	deps := svc.LocalRuntimeDeps()
	var wakeups int
	deps.CredentialMutated = func() { wakeups++ }
	manager := noderuntime.NewManager(deps)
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
	if wakeups != 4 {
		t.Fatalf("credential operations notified checkpoint refresh %d times, want 4", wakeups)
	}
	addUnbuildableCheckpointInbound(t)
	svc.refreshVerifiedCheckpoint()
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
