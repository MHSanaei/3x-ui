package service

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func prepareXrayMoveE2E(t *testing.T) *gorm.DB {
	t.Helper()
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
	return db
}

func TestXrayE2ERestartAfterCompletedInboundMove(t *testing.T) {
	db := prepareXrayMoveE2E(t)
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

func TestXrayE2EDisabledMoveStopsNewSourceConnectionsWithoutRestart(t *testing.T) {
	db := prepareXrayMoveE2E(t)
	inbound := model.Inbound{
		Tag: "disabled-move-source", Listen: "127.0.0.1", Port: freeLoopbackPort(t), Enable: true,
		Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`, StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	dest := model.Node{Name: "destination", Address: "192.0.2.1", Port: 2053, Enable: true, Guid: uuid.NewString()}
	for _, row := range []any{&inbound, &dest} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatal(err)
	}
	first := currentXrayProcess()
	ctx := t.Context()
	if err := verifyPostMoveCore(ctx, first); err != nil {
		t.Fatal(err)
	}
	address := fmt.Sprintf("127.0.0.1:%d", inbound.Port)
	connection, err := net.DialTimeout("tcp4", address, time.Second)
	if err != nil {
		t.Fatalf("source was not listening before the move: %v", err)
	}
	_ = connection.Close()
	job, err := inboundmove.Reserve(ctx, db, inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, DestinationNodeID: dest.Id,
		SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	for _, step := range []inboundmove.Step{
		inboundmove.ReserveSource, inboundmove.ReserveDestination, inboundmove.CaptureSource,
		inboundmove.StageDestination, inboundmove.ValidateDestination,
	} {
		if _, err := inboundmove.AcceptCheckpoint(ctx, db, inboundmove.CheckpointAck{
			OperationID: job.OperationID, Epoch: job.Epoch, Step: step, EvidenceDigest: strings.Repeat("b", 64),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := inboundmove.ClaimPendingStep(ctx, db, job.OperationID, job.Epoch, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := svc.QuiesceLocalInboundMoveSource(ctx, job.OperationID, job.Epoch); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("runtime quiesce accepted enabled source: %v", err)
	}
	if err := inboundmove.DisableSourceForMove(ctx, db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := svc.verifyLocalInboundMoveSourceDisabled(ctx, job.OperationID, job.Epoch); !errors.Is(err, xray.ErrInboundStillListening) {
		t.Fatalf("read-only verification accepted a registered listener: %v", err)
	}
	connection, err = net.DialTimeout("tcp4", address, time.Second)
	if err != nil {
		t.Fatalf("verification detached the listener: %v", err)
	}
	_ = connection.Close()
	for range 2 {
		if err := svc.QuiesceLocalInboundMoveSource(ctx, job.OperationID, job.Epoch); err != nil {
			t.Fatal(err)
		}
	}
	if connection, err := net.DialTimeout("tcp4", address, time.Second); err == nil {
		_ = connection.Close()
		t.Fatal("disabled source still accepted new connections")
	}
	if currentXrayProcess() != first || !first.IsRunning() {
		t.Fatal("quiescing the source replaced the core")
	}
	if err := inboundmove.RequireRecovery(ctx, db, job.OperationID, job.Epoch, inboundmove.QuiesceSource); err != nil {
		t.Fatal(err)
	}
	if err := svc.QuiesceLocalInboundMoveSource(ctx, job.OperationID, job.Epoch); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("uncertain phase allowed another dispatch: %v", err)
	}
	driver := &inboundMoveDriverProbe{}
	got, err := advanceInboundMove(ctx, db, driver, job.OperationID, job.Epoch)
	if err != nil || got.PendingStep != string(inboundmove.VerifyDestination) || len(driver.queried) != 0 {
		t.Fatalf("lost acknowledgement could not be reconciled locally: %+v, %v", got, err)
	}
}

func TestXrayE2ERecoverPendingRemoteMoveRuntimeIntent(t *testing.T) {
	for _, alreadyDetached := range []bool{false, true} {
		t.Run(fmt.Sprintf("already_detached_%t", alreadyDetached), func(t *testing.T) {
			db := prepareXrayMoveE2E(t)
			row := model.Inbound{
				Tag: "pending-source", Listen: "127.0.0.1", Port: freeLoopbackPort(t), Enable: true,
				Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`, StreamSettings: `{"network":"tcp","security":"none"}`,
			}
			if err := db.Create(&row).Error; err != nil {
				t.Fatal(err)
			}
			if err := (&XrayService{}).RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
				t.Fatal(err)
			}
			process, ctx := currentXrayProcess(), t.Context()
			if err := verifyPostMoveCore(ctx, process); err != nil {
				t.Fatal(err)
			}
			p := inboundmove.ParticipantRequest{
				OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), InboundID: 18, Epoch: 3,
				Role: inboundmove.Source, Resource: "tag:" + row.Tag, KeepDisabled: true,
				SnapshotDigest: strings.Repeat("a", 64), ExpectedLocalID: row.Id,
				Authority: model.InboundMoveAuthority{
					CoordinatorIncarnation: strings.Repeat("b", 64), ParticipantIncarnation: inboundmove.CurrentIncarnation(),
					CredentialDigest: strings.Repeat("c", 64),
				},
			}
			if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
				t.Fatal(err)
			}
			if _, err := ReserveInboundMoveParticipant(ctx, p); err != nil {
				t.Fatal(err)
			}
			digest, err := moveSourceConfigDigest(row, nil)
			if err != nil {
				t.Fatal(err)
			}
			capture := inboundmove.ParticipantIntent{Participant: p, Step: inboundmove.CaptureSource, RequestDigest: digest}
			if _, _, err := ApplyInboundMoveParticipant(ctx, capture, nil, false); err != nil {
				t.Fatal(err)
			}
			pending := inboundmove.ParticipantIntent{Participant: p, Step: inboundmove.QuiesceSource, RequestDigest: p.SnapshotDigest}
			if _, _, _, err := inboundmove.ApplyParticipantStep(ctx, db, pending, "", func(tx *gorm.DB, receipt *model.InboundMoveParticipant) error {
				return moveParticipantDatabaseStep(tx, receipt, pending, nil)
			}); err != nil {
				t.Fatal(err)
			}
			if alreadyDetached {
				if err := checkMoveSourceListener(ctx, row.Tag, true); err != nil {
					t.Fatal(err)
				}
			}
			_, evidence, err := ApplyInboundMoveParticipant(ctx, pending, nil, true)
			if err != nil || evidence.ResultDigest != pending.RequestDigest {
				t.Fatalf("runtime intent was not reconciled: %v", err)
			}
			if err := checkMoveSourceListener(ctx, row.Tag, false); err != nil || currentXrayProcess() != process {
				t.Fatalf("recovery did not leave one running core with the listener removed: %v", err)
			}
		})
	}
}
