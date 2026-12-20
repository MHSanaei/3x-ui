package service

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestDepletionSettingsAreIndependentAndSurviveLegacySaves(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	setRestartOnClientDisable(t, false)
	settings := new(SettingService)
	all, err := settings.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if all.RestartOnClientDepleted == nil || *all.RestartOnClientDepleted {
		t.Fatal("an unset depletion switch did not inherit the legacy value")
	}
	all.RestartOnClientDepleted = new(true)
	all.NodeTrafficFetchTimeout = 15
	if err := settings.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	all.RestartOnClientDepleted, all.NodeTrafficFetchTimeout = nil, 0
	if err := settings.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	depletion, err := settings.GetRestartXrayOnClientDepleted()
	if err != nil || !depletion {
		t.Fatalf("depletion = %t, error %v", depletion, err)
	}
	if ordinary, err := settings.GetRestartXrayOnClientDisable(); err != nil || ordinary {
		t.Fatalf("enabling depletion restarts also enabled ordinary disable restarts: %t, error %v", ordinary, err)
	}
	timeout, err := settings.GetNodeTrafficFetchTimeout()
	if err != nil || timeout != 15*time.Second {
		t.Fatalf("fetch timeout = %v, error %v", timeout, err)
	}
}

func TestCommittedLocalDepletionReplacesOnlyTheRunningCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	t.Run("restart enabled", func(t *testing.T) { checkCommittedLocalDepletion(t, true) })
	t.Run("restart disabled and ordinary restarts enabled", func(t *testing.T) { checkCommittedLocalDepletion(t, false) })
}

func checkCommittedLocalDepletion(t *testing.T, restart bool) {
	t.Helper()
	setupConflictDB(t)
	setRestartOnClientDisable(t, !restart)
	if err := (&SettingService{}).saveSetting(restartOnDepletedKey, fmt.Sprint(restart)); err != nil {
		t.Fatal(err)
	}

	wasStopped := isManuallyStopped.Swap(false)
	wasPending := pendingXraySessionDrop.Swap(false)
	ordinaryPending := pendingXrayRestart.Swap(nil)
	t.Cleanup(func() {
		isManuallyStopped.Store(wasStopped)
		pendingXraySessionDrop.Store(wasPending)
		pendingXrayRestart.Store(ordinaryPending)
	})
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}

	client := model.Client{Email: "local-depletion@test", Enable: true, ID: "00000000-0000-4000-8000-000000000001"}
	inbound := &model.Inbound{
		UserId: 1, Tag: "local-depletion", Port: freeLoopbackPort(t), Enable: true, Protocol: model.VLESS,
		Settings: clientsSettings(t, []model.Client{client}), StreamSettings: `{"network":"tcp"}`,
	}
	db := database.GetDB()
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	if err := db.Where("email = ?", client.Email).FirstOrCreate(&xray.ClientTraffic{
		Email: client.Email, InboundId: inbound.Id, Total: 10, Enable: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	applied := make(chan bool, 4)
	core := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		if _, ok := req.(*statsService.SysStatsRequest); ok {
			return &statsService.SysStatsResponse{}, nil
		}
		op, ok := req.(*command.AlterInboundRequest)
		if !ok || op.Tag != inbound.Tag {
			return nil, fmt.Errorf("unexpected gRPC request %T", req)
		}
		applied <- true
		return &command.AlterInboundResponse{}, nil
	}))
	command.RegisterHandlerServiceServer(core, command.UnimplementedHandlerServiceServer{})
	statsService.RegisterStatsServiceServer(core, statsService.UnimplementedStatsServiceServer{})
	go func() { _ = core.Serve(listener) }()
	t.Cleanup(core.Stop)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
	useFreeXrayAPIPort(t)
	before := startFakeCore(t)
	oldManager := panelruntime.GetManager()
	panelruntime.SetManager(panelruntime.NewManager(panelruntime.LocalDeps{APIPort: before.GetAPIPort}))
	t.Cleanup(func() { panelruntime.SetManager(oldManager) })
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", client.Email).
		Updates(map[string]any{"enable": true, "total": 10, "up": 10}).Error; err != nil {
		t.Fatal(err)
	}
	if _, disabled, err := (&InboundService{}).AddTraffic(nil, nil); err != nil || !disabled {
		t.Fatalf("depletion disabled = %t, error %v", disabled, err)
	}

	xraySvc := new(XrayService)
	xraySvc.ApplyPendingDepletionRestart()
	if len(applied) != 1 {
		t.Fatal("depletion did not remove the client through the running core API")
	}
	after := XrayProcess()
	if restart {
		if after == before || after == nil || !after.IsRunning() || before.IsRunning() {
			t.Fatal("depletion did not replace the affected running core")
		}
	} else {
		if err := xraySvc.RestartXray(false); err != nil {
			t.Fatal(err)
		}
		if after != before || XrayProcess() != before || !before.IsRunning() {
			t.Fatal("ordinary reconciliation restarted the core after a depletion-only removal")
		}
	}
	xraySvc.ApplyPendingDepletionRestart()
	if XrayProcess() != after {
		t.Fatal("the same depletion batch caused multiple restarts")
	}
	var traffic xray.ClientTraffic
	if err := db.Where("email = ?", client.Email).First(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	if traffic.Enable || traffic.Up != 10 || traffic.Total != 10 {
		t.Fatalf("depletion changed quota or usage, got enabled=%t up=%d total=%d", traffic.Enable, traffic.Up, traffic.Total)
	}
}
