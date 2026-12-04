package service

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestInboundMoveParticipantStagesOneInactiveCopyAndFencesManualEnable(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "move-participant.db"))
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
	payload := MoveStagePayload{
		Inbound: model.Inbound{
			Tag: "moving", Port: 24443, Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`,
			StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{}`,
		},
		Clients: []model.Client{{ID: uuid.NewString(), Email: "move@example.test", SubID: "stable", Enable: true, Flow: "xtls-rprx-vision"}},
	}
	intent := inboundmove.ParticipantIntent{Participant: p, Step: inboundmove.StageDestination, RequestDigest: strings.Repeat("d", 64)}
	payload.Inbound.Enable = true
	if _, _, err := ApplyInboundMoveParticipant(ctx, intent, &payload, false); !errors.Is(err, inboundmove.ErrInvalidPlan) {
		t.Fatalf("an enabled stage was accepted: %v", err)
	}
	payload.Inbound.Enable = false
	first, action, err := ApplyInboundMoveParticipant(ctx, intent, &payload, false)
	if err != nil || first.LocalInboundID <= 0 || action.ResultDigest == "" {
		t.Fatalf("stage failed: id=%d receipt=%q err=%v", first.LocalInboundID, action.ResultDigest, err)
	}
	replay, _, err := ApplyInboundMoveParticipant(ctx, intent, &payload, false)
	if err != nil || replay.LocalInboundID != first.LocalInboundID {
		t.Fatalf("stage replay differed: id=%d err=%v", replay.LocalInboundID, err)
	}
	var row model.Inbound
	if err := db.Take(&row, first.LocalInboundID).Error; err != nil || row.Enable || row.Tag != "moving" || row.NodeID != nil {
		t.Fatalf("bound stage did not create a disabled local inbound: enabled=%t err=%v", row.Enable, err)
	}
	svc := new(InboundService)
	clients, err := svc.ListClientsForInbound(row.Id)
	if err != nil || len(clients) != 1 || clients[0].SubID != "stable" || clients[0].ID != payload.Clients[0].ID || clients[0].Flow != payload.Clients[0].Flow {
		t.Fatalf("staging did not preserve membership, subscription and credentials: count=%d err=%v", len(clients), err)
	}
	if _, err := svc.SetInboundEnable(row.Id, true); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("staged copy could be started before release: %v", err)
	}
}
