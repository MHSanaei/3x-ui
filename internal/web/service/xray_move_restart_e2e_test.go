package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestXrayE2ERestartAfterCompletedInboundMove(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run the post-move restart against a real core")
	}
	db := initTrafficTestDB(t)
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(bin, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	before, beforeResult := xrayState.snapshot()
	isStopped := isManuallyStopped.Load()
	t.Cleanup(func() {
		if core := currentXrayProcess(); core != nil && core != before {
			_ = core.Stop()
		}
		xrayState.mu.Lock()
		xrayState.process, xrayState.result = before, beforeResult
		xrayState.mu.Unlock()
		isManuallyStopped.Store(isStopped)
	})
	config := fmt.Sprintf(`{
		"log":{"loglevel":"warning"},
		"api":{"tag":"api","services":["HandlerService","StatsService"]},
		"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"tunnel","tag":"api","settings":{"rewriteAddress":"127.0.0.1"}}],
		"outbounds":[{"protocol":"freedom","tag":"direct","settings":{}}],
		"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},
		"stats":{}
	}`, freeLoopbackPort(t))
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", config); err != nil {
		t.Fatal(err)
	}

	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatal(err)
	}
	first := currentXrayProcess()
	if err := verifyPostMoveCore(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	node := model.Node{Name: "destination", Address: "192.0.2.1", Port: 2053, Enable: true}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{Tag: "move-restart", Port: 4443, Enable: false}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	plan := inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, DestinationNodeID: node.Id,
		SnapshotDigest: strings.Repeat("a", 64),
	}
	job, err := inboundmove.Reserve(t.Context(), db, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXrayAfterInboundMove(t.Context(), job.OperationID, job.Epoch); !errors.Is(err, inboundmove.ErrInvalidPhase) ||
		currentXrayProcess() != first {
		t.Fatalf("restart before completion = %v", err)
	}

	if err := db.Model(&inbound).Update("node_id", node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&job).Updates(map[string]any{"phase": inboundmove.Completed, "active_inbound_id": nil}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXrayAfterInboundMove(t.Context(), job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	replacement := currentXrayProcess()
	if replacement == first || first.IsRunning() {
		t.Fatal("post-move restart did not replace the core")
	}
	if err := db.First(&job, job.Epoch).Error; err != nil || job.PostRestartState != inboundmove.RestartSucceeded {
		t.Fatalf("restart outcome = %q, %v", job.PostRestartState, err)
	}
	if err := svc.RestartXrayAfterInboundMove(t.Context(), job.OperationID, job.Epoch); !errors.Is(err, inboundmove.ErrRestartRecorded) ||
		currentXrayProcess() != replacement {
		t.Fatalf("replaying completed restart = %v", err)
	}
	var lifecycle, completed bool
	for _, line := range logger.GetLogs(10240, "INFO") {
		lifecycle = lifecycle || strings.Contains(line, "origin=inbound_move_completed") && strings.Contains(line, "event=restarted")
		completed = completed || strings.Contains(line, "operation_id="+job.OperationID) && strings.Contains(line, "result=succeeded")
	}
	if !lifecycle || !completed {
		t.Fatalf("restart logs missing: lifecycle=%t completed=%t", lifecycle, completed)
	}
}
