package service

import (
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestInboundMoveFenceProtectsOrdinaryEditsAndBulkDelete(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-fence.db")
	source := model.Inbound{
		Tag: "reserved-inbound", Remark: "original", Protocol: model.VLESS, Port: 4443,
		Settings: `{"clients":[]}`, StreamSettings: "{}", Sniffing: "{}",
	}
	unrelated := model.Inbound{Tag: "unrelated-inbound", Port: 4444}
	node := model.Node{Name: "destination", Address: "192.0.2.1", Port: 2053, Enable: true}
	for _, row := range []any{&source, &unrelated, &node} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	plan := inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: source.Id, DestinationNodeID: node.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	job, err := inboundmove.Reserve(t.Context(), db, plan)
	if err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	edit := source
	edit.Remark = "changed while reserved"
	if _, _, err := svc.UpdateInbound(&edit); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("update while reserved = %v, want a move fence", err)
	}
	if _, err := svc.DelInbound(source.Id); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("delete while reserved = %v, want a move fence", err)
	}
	attach := &model.Inbound{
		Id:       source.Id,
		Settings: fmt.Sprintf(`{"clients":[{"email":"new-client","id":%q,"enable":true}]}`, uuid.NewString()),
	}
	if _, err := (&ClientService{}).AddInboundClient(svc, attach); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("attach while reserved = %v, want a move fence", err)
	}
	result, _, err := svc.DelInbounds([]int{source.Id, unrelated.Id})
	if err != nil || result.Deleted != 1 || len(result.Skipped) != 1 ||
		result.Skipped[0].Id != source.Id || result.Skipped[0].Reason != inboundmove.ErrReserved.Error() {
		t.Fatalf("bulk delete = %+v, %v, want only the unrelated inbound deleted", result, err)
	}
	var saved model.Inbound
	if err := db.First(&saved, source.Id).Error; err != nil || saved.Remark != source.Remark {
		t.Fatalf("reserved inbound = %+v, %v, want its original config", saved, err)
	}
	if err := db.First(new(model.Inbound), unrelated.Id).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("unrelated inbound survived bulk delete: %v", err)
	}
	if err := db.Where("email = ?", "new-client").First(new(model.ClientRecord)).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("reservation allowed a client record to be created: %v", err)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, plan.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DelInbound(source.Id); err != nil {
		t.Fatalf("delete after releasing the reservation: %v", err)
	}
}

func TestInboundMoveFenceProtectsNodeAdministration(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-node-fence.db")
	source := model.Node{Name: "source", Scheme: "https", Address: "192.0.2.1", Port: 2053, Enable: true}
	destination := model.Node{Name: "destination", Scheme: "https", Address: "192.0.2.2", Port: 2053, Enable: true}
	unrelated := model.Node{Name: "unrelated", Address: "192.0.2.3", Port: 2053, Enable: true}
	for _, node := range []*model.Node{&source, &destination, &unrelated} {
		if err := db.Create(node).Error; err != nil {
			t.Fatal(err)
		}
	}
	inbound := model.Inbound{Tag: "reserved-remote", Port: 4443, NodeID: &source.Id}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	job, err := inboundmove.Reserve(t.Context(), db, inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, SourceNodeID: source.Id, DestinationNodeID: destination.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &NodeService{}
	if err := svc.Delete(destination.Id); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("delete unpopulated destination while reserved = %v", err)
	}
	if err := svc.SetEnable(source.Id, false); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("disable source while reserved = %v", err)
	}
	edit := destination
	edit.Address = "192.0.2.4"
	if err := svc.Update(destination.Id, &edit); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("edit destination transport while reserved = %v", err)
	}
	if err := svc.Delete(unrelated.Id); err != nil {
		t.Fatalf("delete unrelated node: %v", err)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(destination.Id); err != nil {
		t.Fatalf("delete destination after release: %v", err)
	}
}
