package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func nodeRequestFrom(n *model.Node) *NodeMutationRequest {
	return &NodeMutationRequest{
		Name: n.Name, Scheme: n.Scheme, Address: n.Address, Port: n.Port, BasePath: n.BasePath, Enable: new(n.Enable),
		AllowPrivateAddress: n.AllowPrivateAddress, TlsVerifyMode: n.TlsVerifyMode, InboundSyncMode: n.InboundSyncMode,
		InboundTags: n.InboundTags, OutboundTag: n.OutboundTag,
	}
}

// saveNode saves n over node id as the node form does; a blank token keeps the stored one.
func saveNode(id int, n *model.Node) error {
	return (&NodeService{}).UpdateFromRequest(id, &NodeMutationRequest{
		Name: n.Name, Remark: n.Remark, Scheme: n.Scheme, Address: n.Address, Port: n.Port, BasePath: n.BasePath,
		ApiToken: new(n.ApiToken), Enable: new(n.Enable), AllowPrivateAddress: n.AllowPrivateAddress,
		TlsVerifyMode: n.TlsVerifyMode, PinnedCertSha256: n.PinnedCertSha256,
		InboundSyncMode: n.InboundSyncMode, InboundTags: n.InboundTags, OutboundTag: n.OutboundTag,
	})
}

// beat stores a heartbeat of the enabled node id as the heartbeat job does.
func beat(id int, p HeartbeatPatch) error {
	sampled, err := (&NodeService{}).GetById(id)
	if err != nil {
		return err
	}
	stored, err := (&NodeService{}).UpdateHeartbeatForEnrollment(context.Background(), sampled, p)
	if err == nil && !stored {
		err = errors.New("the heartbeat was not stored")
	}
	return err
}

func reloadNode(t *testing.T, id int) *model.Node {
	t.Helper()
	n, err := (&NodeService{}).GetById(id)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A node entry pointed at another server must not treat what runs there as its own.
func TestRepointedNodeSparesTheNewServersInbounds(t *testing.T) {
	setupConflictDB(t)
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	db := database.GetDB()
	_, oldServer := startInboundNode(t, identityInbound("in-443-tcp", 443, "a", oursUUID, 700))
	other, newServer := startInboundNode(t, identityInbound("in-443-tcp", 443, "private", privateUUID, 5))

	node := reconcileTestNode(t, oldServer, "repoint", "all", nil)
	if err := db.Model(node).Updates(map[string]any{"guid": "old-guid", "status": "online", "inbounds_adopted_at": 1}).Error; err != nil {
		t.Fatal(err)
	}
	row := identityInbound(fmt.Sprintf("n%d-in-443-tcp", node.Id), 443, "a", oursUUID, 700)
	row.NodeID, row.UserId, row.OriginNodeGuid = &node.Id, 1, "old-guid"
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodeClientTraffic{NodeId: node.Id, Email: "a", Up: 700, Down: 700}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodePendingInboundDelete{NodeId: node.Id, RemoteId: 1, Tag: "in-443-tcp", Identity: inboundIdentity(&row)}).Error; err != nil {
		t.Fatal(err)
	}

	target := reconcileTestNode(t, newServer, "address-only", "all", nil)
	req := nodeRequestFrom(node)
	req.Address, req.Port, req.ApiToken = target.Address, target.Port, new(target.ApiToken)
	svc := &NodeService{}
	if err := svc.UpdateFromRequest(node.Id, req); err != nil {
		t.Fatal(err)
	}

	inbounds := &InboundService{}
	mgr := runtime.NewManager(runtime.LocalDeps{})
	if _, _, err := inbounds.ReconcileScheduledNode(t.Context(), mgr, reloadNode(t, node.Id), &NodeConfigFence{}); !errors.Is(err, ErrIneligibleNodeSnapshot) {
		t.Fatalf("reconcile before the new server was identified = %v, want %v", err, ErrIneligibleNodeSnapshot)
	}
	if _, push, _, err := inbounds.nodePushPlan(&row); err != nil || push {
		t.Fatalf("a live edit goes to a server nobody identified yet (push=%t, %v)", push, err)
	}

	online := HeartbeatPatch{Status: "online", ProbedAt: time.Now().Unix(), Guid: "new-guid"}
	if updated, err := svc.UpdateHeartbeatForEnrollment(t.Context(), reloadNode(t, node.Id), online); err != nil || !updated {
		t.Fatalf("heartbeat from the new server: updated=%t %v", updated, err)
	}
	now := reloadNode(t, node.Id)
	if now.Status != "online" || !now.ConfigDirty || now.InboundsAdoptedAt != 0 {
		t.Fatalf("after the new server answered: status=%s dirty=%t adopted=%d, want online, pending and not imported", now.Status, now.ConfigDirty, now.InboundsAdoptedAt)
	}
	var baselines int64
	if err := db.Model(&model.NodeClientTraffic{}).Where("node_id = ?", node.Id).Count(&baselines).Error; err != nil || baselines != 0 {
		t.Fatalf("%d counters of the old server still judge the new one (%v)", baselines, err)
	}
	if err := inbounds.ReconcileNode(context.Background(), runtime.NewRemote(now, nil), now); !NodeConfigHeld(err) {
		t.Fatalf("reconcile on the new server = %v, want the taken port refused", err)
	}
	if got := other.state(); got != "1:in-443-tcp:443:private:5" {
		t.Fatalf("the new server holds %q, want its own inbound untouched", got)
	}
}

// The same server under another address keeps what the panel knows about it.
func TestReaddressedNodeKeepsItsIdentity(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	_, server := startInboundNode(t)
	node := reconcileTestNode(t, server, "readdress", "all", nil)
	if err := db.Model(node).Updates(map[string]any{"guid": "same-guid", "status": "online", "inbounds_adopted_at": 1}).Error; err != nil {
		t.Fatal(err)
	}
	row := identityInbound(fmt.Sprintf("n%d-in-443-tcp", node.Id), 443, "a", oursUUID, 700)
	row.NodeID, row.UserId, row.OriginNodeGuid = &node.Id, 1, "same-guid"
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	req := nodeRequestFrom(node)
	req.Address, req.ApiToken = "localhost", new(node.ApiToken)
	svc := &NodeService{}
	if err := svc.UpdateFromRequest(node.Id, req); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateHeartbeatForEnrollment(t.Context(), reloadNode(t, node.Id), HeartbeatPatch{Status: "online", ProbedAt: time.Now().Unix(), Guid: "same-guid"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Take(&row, row.Id).Error; err != nil || row.OriginNodeGuid != "same-guid" {
		t.Fatalf("origin = %q (%v), want the server recognised", row.OriginNodeGuid, err)
	}
	if got := reloadNode(t, node.Id); got.InboundsAdoptedAt != 1 {
		t.Fatalf("adopted at %d, want the import kept", got.InboundsAdoptedAt)
	}
}
