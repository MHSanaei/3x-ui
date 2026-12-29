package service

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const ownTargetStream = `{"network":"tcp","security":"reality","realitySettings":{"target":"127.0.0.1:2053"}}`

func moveDraft(change func(*model.Inbound)) *MoveStagePayload {
	ib := model.Inbound{
		Tag: "moving", Port: 24443, Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`,
		StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{}`,
	}
	if change != nil {
		change(&ib)
	}
	return &MoveStagePayload{Inbound: ib}
}

func TestMoveBringsANodeNoSettingOfAnotherServer(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "move-host-bound.db"))
	ctx := t.Context()
	p := inboundmove.ParticipantRequest{
		OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), InboundID: 22, Epoch: 4,
		Role: inboundmove.Destination, Resource: "tag:moving", SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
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
	stage := inboundmove.ParticipantIntent{Participant: p, Step: inboundmove.StageDestination, RequestDigest: strings.Repeat("d", 64)}
	for _, tc := range []struct {
		name   string
		change func(*model.Inbound)
		want   error
	}{
		{"own REALITY target", func(ib *model.Inbound) { ib.StreamSettings = ownTargetStream }, inboundmove.ErrHostBoundSetting},
		{"environment", func(ib *model.Inbound) { ib.Listen = "env:XUI_DB_DSN" }, inboundmove.ErrHostBoundSetting},
		{"protocol no node takes", func(ib *model.Inbound) { ib.Protocol, ib.Settings = model.HTTP, `{"accounts":[]}` }, inboundmove.ErrInvalidPlan},
	} {
		if err := CheckInboundMoveParticipant(ctx, p, moveDraft(tc.change), ""); !errors.Is(err, tc.want) {
			t.Errorf("%s: preview says %v, want %v", tc.name, err, tc.want)
		}
		if receipt, _, err := ApplyInboundMoveParticipant(ctx, stage, moveDraft(tc.change), false); !errors.Is(err, tc.want) {
			t.Fatalf("%s: staged as inbound %d (%v), want %v", tc.name, receipt.LocalInboundID, err, tc.want)
		}
	}

	receipt, _, err := ApplyInboundMoveParticipant(ctx, stage, moveDraft(nil), false)
	if err != nil {
		t.Fatal(err)
	}
	// A copy that an older build staged is judged before the source is switched off. Taken up again after that, the
	// move can no longer be cancelled or the inbound edited, so it goes on.
	row := model.Inbound{Id: receipt.LocalInboundID}
	if err := db.Model(&row).Update("stream_settings", ownTargetStream).Error; err != nil {
		t.Fatal(err)
	}
	validate := inboundmove.ParticipantIntent{Participant: p, Step: inboundmove.ValidateDestination, RequestDigest: strings.Repeat("e", 64)}
	if _, _, err := ApplyInboundMoveParticipant(ctx, validate, nil, false); !errors.Is(err, inboundmove.ErrHostBoundSetting) {
		t.Errorf("the staged copy: %v, want %v", err, inboundmove.ErrHostBoundSetting)
	}
	if err := db.Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	digests, err := moveSourceConfigDigests(row, nil)
	if err != nil {
		t.Fatal(err)
	}
	staged := []model.InboundMoveParticipantAction{{Step: string(inboundmove.StageDestination)}}
	for _, aborting := range []bool{false, true} {
		proof := inboundmove.RebindProof{DestinationDigest: digests[0], Aborting: aborting}
		if err := checkMoveRebindState(db, p, proof, receipt, staged); err != nil {
			t.Errorf("taking the move up again, to cancel it: %t: %v", aborting, err)
		}
	}
}

// The setting is named only when it is the reason.
func TestAMoveThatCannotBeCheckedNamesNoSetting(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "move-unchecked.db"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	draft := moveDraft(func(ib *model.Inbound) {
		ib.Settings = `{"decryption":"none","clients":[],"fallbacks":[{"dest":"127.0.0.1:8443"}]}`
	})
	if err := checkMovedToNode(db.WithContext(ctx), &draft.Inbound); !errors.Is(err, context.Canceled) || errors.Is(err, inboundmove.ErrHostBoundSetting) {
		t.Errorf("%v, want only that the check was cancelled", err)
	}
}

func TestMoveBringsThePanelNoSettingOfAnotherServer(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "move-host-bound-local.db"))
	node := model.Node{Name: "source-node", Guid: uuid.NewString()}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	row := moveDraft(func(ib *model.Inbound) { ib.UserId, ib.NodeID, ib.StreamSettings = 1, &node.Id, ownTargetStream }).Inbound
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := (&InboundService{}).PreviewDisabledInboundMove(t.Context(), 1, row.Id, 0); !errors.Is(err, inboundmove.ErrHostBoundSetting) {
		t.Errorf("preview: %v, want %v", err, inboundmove.ErrHostBoundSetting)
	}
	job := model.InboundMoveJob{InboundID: row.Id, InboundTag: row.Tag, SourceNodeID: node.Id, KeepDisabled: true}
	if err := (disabledInboundMoveDriver{db: db}).checkLocal(t.Context(), job, inboundmove.ValidateDestination, nil, false); !errors.Is(err, inboundmove.ErrHostBoundSetting) {
		t.Errorf("before the ownership changes: %v, want %v", err, inboundmove.ErrHostBoundSetting)
	}
}
