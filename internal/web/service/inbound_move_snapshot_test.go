package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestInboundMoveSnapshotPreservesSharedClientIdentityAndAccounting(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-snapshot-state.db")
	source := model.Node{Name: "source", Address: "192.0.2.1", Port: 2053, Enable: true, Guid: uuid.NewString()}
	dest := model.Node{Name: "dest", Address: "192.0.2.2", Port: 2053, Enable: true, Guid: uuid.NewString()}
	client := model.ClientRecord{Email: "shared@example.test", SubID: "stable-subscription", UUID: uuid.NewString(), Reset: 3, ResetWeekday: 4}
	create := func(row any) {
		t.Helper()
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	create(&source)
	create(&dest)
	create(&client)
	inbound := model.Inbound{
		Tag: "moving", Port: 443, NodeID: &source.Id, OriginNodeGuid: source.Guid, Protocol: model.VLESS,
		Settings: `{"clients":[]}`, StreamSettings: `{"network":"tcp","security":"reality"}`, Up: 200,
	}
	other := model.Inbound{Tag: "sibling", Port: 4443, NodeID: &source.Id, Protocol: model.VLESS}
	create(&inbound)
	create(&other)
	create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, FlowOverride: "xtls-rprx-vision"})
	create(&model.ClientInbound{ClientId: client.Id, InboundId: other.Id})
	create(&xray.ClientTraffic{InboundId: other.Id, Email: client.Email, Up: 1234, Total: 9000, Reset: 3})
	create(&model.NodeClientTraffic{NodeId: source.Id, Email: client.Email, Up: 123})
	create(&model.NodeClientTraffic{NodeId: dest.Id, Email: client.Email, Up: 50})
	create(&model.Host{InboundId: inbound.Id, GroupId: "stable-host-group", Remark: "cdn"})
	create(&model.InboundFallback{MasterId: inbound.Id, ChildId: other.Id, Dest: "4443"})
	ctx := t.Context()
	job, err := (&InboundService{}).ReserveInboundMove(ctx, inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, SourceNodeID: source.Id, DestinationNodeID: dest.Id,
		SnapshotDigest: strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readInboundMoveSnapshot(ctx, db, job.OperationID, job.Epoch, inboundmove.CaptureSource); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("capture before starting was allowed: %v", err)
	}
	if err := inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	for _, step := range []inboundmove.Step{inboundmove.ReserveSource, inboundmove.ReserveDestination} {
		if _, err := inboundmove.AcceptCheckpoint(ctx, db, inboundmove.CheckpointAck{
			OperationID: job.OperationID, Epoch: job.Epoch, Step: step, EvidenceDigest: strings.Repeat("b", 64),
		}); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := readInboundMoveSnapshot(ctx, db, job.OperationID, job.Epoch, inboundmove.CaptureSource)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Inbound.Id != inbound.Id || snap.Inbound.Enable || snap.Inbound.StreamSettings != inbound.StreamSettings {
		t.Fatal("capture changed inbound identity or configuration")
	}
	if len(snap.Clients) != 1 || snap.Clients[0].SubID != client.SubID || snap.Clients[0].UUID != client.UUID ||
		len(snap.Memberships) != 1 || snap.Memberships[0].FlowOverride != "xtls-rprx-vision" || !snap.SharedOnSource[client.Id] {
		t.Fatal("capture lost credentials, subscription identity, overrides or shared membership")
	}
	if len(snap.Traffic) != 1 || snap.Traffic[0].Up != 1234 || snap.Traffic[0].InboundId != other.Id ||
		len(snap.NodeBaselines) != 2 || snap.NodeBaselines[0].Up != 123 || snap.NodeBaselines[1].Up != 50 {
		t.Fatal("capture lost central usage or existing source/destination baselines")
	}
	if len(snap.Hosts) != 1 || snap.Hosts[0].GroupId != "stable-host-group" ||
		len(snap.Fallbacks) != 1 || snap.Fallbacks[0].ChildId != other.Id {
		t.Fatal("capture lost dependent references")
	}
	if _, err := readInboundMoveSnapshot(ctx, db, job.OperationID, job.Epoch+1, inboundmove.CaptureSource); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("capture accepted a stale authority epoch: %v", err)
	}
	if err := db.Model(&source).Update("guid", uuid.NewString()).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := readInboundMoveSnapshot(ctx, db, job.OperationID, job.Epoch, inboundmove.CaptureSource); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("capture accepted a replacement source node: %v", err)
	}
}
