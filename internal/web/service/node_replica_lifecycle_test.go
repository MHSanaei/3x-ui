package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func seedTestNodeAndInbound(t *testing.T, name, tag string, port int) (*model.Node, *model.Inbound) {
	t.Helper()
	db := database.GetDB()
	node := &model.Node{
		Name:      name,
		Scheme:    "http",
		Address:   "127.0.0.1",
		Port:      port + 1000,
		BasePath:  "/",
		Enable:    true,
		Status:    "offline",
		Guid:      "guid-" + name,
		CreatedAt: time.Now().UnixMilli(),
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node %s: %v", name, err)
	}
	ib := &model.Inbound{
		UserId:   1,
		Remark:   tag,
		Enable:   true,
		Listen:   "127.0.0.1",
		Port:     port,
		Protocol: model.VLESS,
		Settings: `{"clients":[]}`,
		Tag:      tag,
		NodeID:   &node.Id,
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("create inbound %s: %v", tag, err)
	}
	return node, ib
}

func TestReplicaLifecycle_LastDetachCapturesAndFinalDeletePromotes(t *testing.T) {
	db := setupDeleteOrphans(t)
	useTestRuntimeManager(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	node1, ib1a := seedTestNodeAndInbound(t, "replica-n1", "ib-n1-a", 14101)
	ib1b := &model.Inbound{
		UserId: 1, Remark: "ib-n1-b", Enable: true, Listen: "127.0.0.1",
		Port: 14102, Protocol: model.VLESS, Settings: `{"clients":[]}`, Tag: "ib-n1-b", NodeID: &node1.Id,
	}
	if err := db.Create(ib1b).Error; err != nil {
		t.Fatalf("create sibling inbound: %v", err)
	}
	_, ib2 := seedTestNodeAndInbound(t, "replica-n2", "ib-n2", 14103)

	now := time.Now().UnixMilli()
	c1 := model.Client{Email: "c1@example.test", ID: "11111111-1111-1111-1111-111111111111", SubID: "sub-c1", Enable: true, CreatedAt: now - 5000}
	c2 := model.Client{Email: "c2@example.test", ID: "22222222-2222-2222-2222-222222222222", SubID: "sub-c2", Enable: true, CreatedAt: now - 4000}
	c3 := model.Client{Email: "c3@example.test", ID: "33333333-3333-3333-3333-333333333333", SubID: "sub-c3", Enable: true, CreatedAt: now - 3000}
	cNeverPushed := model.Client{Email: "never@example.test", ID: "44444444-4444-4444-4444-444444444444", SubID: "sub-never", Enable: true, CreatedAt: now - 2000}

	// Attach c1 to two sibling inbounds on node1, c2 and c3 to ib1a, and cNeverPushed to ib1a.
	if err := svc.ApplyInboundClientDelta(nil, ib1a.Id, []model.Client{c1, c2, c3, cNeverPushed}, nil); err != nil {
		t.Fatalf("attach ib1a: %v", err)
	}
	if err := svc.ApplyInboundClientDelta(nil, ib1b.Id, []model.Client{c1}, nil); err != nil {
		t.Fatalf("attach ib1b: %v", err)
	}

	// Simulate confirmed pushes for c1, c2, c3; leave cNeverPushed un-dispatched/unconfirmed.
	markNodeReplicasConfirmed(node1.Id, []string{c1.Email, c2.Email, c3.Email})

	// Detach c1 from ib1a only: still linked on ib1b (same peer), so replica must remain active.
	if err := svc.ApplyInboundClientDelta(nil, ib1a.Id, nil, []string{c1.Email}); err != nil {
		t.Fatalf("detach c1 from ib1a: %v", err)
	}
	var rep1 model.NodeClientReplica
	if err := db.Where("node_id = ? AND email = ?", node1.Id, c1.Email).Take(&rep1).Error; err != nil {
		t.Fatalf("load rep1: %v", err)
	}
	if rep1.State != model.NodeClientReplicaStateActive {
		t.Fatalf("rep1 state = %q after sibling detach, want active", rep1.State)
	}

	// Detach c1 from ib1b (last link on node1): transitions to detached with frozen original identity.
	origC1Rec, err := svc.GetRecordByEmail(db, c1.Email)
	if err != nil {
		t.Fatalf("load c1: %v", err)
	}
	origC1Identity := origC1Rec.ClientDeleteIdentity()
	if err := svc.ApplyInboundClientDelta(nil, ib1b.Id, nil, []string{c1.Email}); err != nil {
		t.Fatalf("detach c1 from ib1b: %v", err)
	}
	if err := db.Where("node_id = ? AND client_id = ?", node1.Id, origC1Rec.Id).Take(&rep1).Error; err != nil {
		t.Fatalf("load detached rep1: %v", err)
	}
	if rep1.State != model.NodeClientReplicaStateDetached || rep1.Identity != origC1Identity {
		t.Fatalf("rep1 = %+v, want detached with identity %s", rep1, origC1Identity)
	}
	// Ordinary detach must NOT queue retirement yet and must preserve master record.
	var pendingCount int64
	if err := db.Model(&model.NodePendingReplicaRetirement{}).Count(&pendingCount).Error; err != nil || pendingCount != 0 {
		t.Fatalf("pending retirements after ordinary detach = %d (err=%v), want 0", pendingCount, err)
	}

	// Attaching c1 to node2 (different peer) must NOT cancel node1's former-peer association.
	if err := svc.ApplyInboundClientDelta(nil, ib2.Id, []model.Client{c1}, nil); err != nil {
		t.Fatalf("attach c1 to node2: %v", err)
	}
	if err := db.Where("node_id = ? AND client_id = ?", node1.Id, origC1Rec.Id).Take(&rep1).Error; err != nil || rep1.State != model.NodeClientReplicaStateDetached {
		t.Fatalf("different-peer attach altered node1 former-peer row: %+v err=%v", rep1, err)
	}

	// Changing c1's SubID while detached from node1 must NOT overwrite node1's frozen detached identity.
	if err := db.Model(&model.ClientRecord{}).Where("id = ?", origC1Rec.Id).Update("sub_id", "sub-c1-changed").Error; err != nil {
		t.Fatalf("update c1 sub_id: %v", err)
	}
	if err := svc.ApplyInboundClientDelta(nil, ib2.Id, nil, []string{c1.Email}); err != nil {
		t.Fatalf("detach c1 from ib2: %v", err)
	}

	// Explicit single Delete on unattached c1 promotes frozen node1 former-peer identity.
	if _, err := svc.Delete(inboundSvc, origC1Rec.Id, false); err != nil {
		t.Fatalf("Delete c1: %v", err)
	}
	var ret1 model.NodePendingReplicaRetirement
	if err := db.Where("node_id = ? AND email = ?", node1.Id, c1.Email).Take(&ret1).Error; err != nil {
		t.Fatalf("expected retirement for c1 on node1: %v", err)
	}
	if ret1.Identity != origC1Identity || ret1.MasterGuid == "" || ret1.NodeGuid != node1.Guid || ret1.Generation == "" {
		t.Fatalf("unexpected retirement row: %+v", ret1)
	}

	// Detach cNeverPushed: never dispatched/confirmed, so row is dropped and DeleteOrphans queues nothing for it.
	if err := svc.ApplyInboundClientDelta(nil, ib1a.Id, nil, []string{cNeverPushed.Email}); err != nil {
		t.Fatalf("detach cNeverPushed: %v", err)
	}
	var neverReplicaCount int64
	if err := db.Model(&model.NodeClientReplica{}).Where("node_id = ? AND email = ?", node1.Id, cNeverPushed.Email).Count(&neverReplicaCount).Error; err != nil || neverReplicaCount != 0 {
		t.Fatalf("un-dispatched replica survived detach: count=%d err=%v", neverReplicaCount, err)
	}

	// Delete ib1a via DetachInbound (simulating inbound delete): c2 and c3 lose their last link on node1.
	if err := svc.DetachInbound(nil, ib1a.Id); err != nil {
		t.Fatalf("DetachInbound ib1a: %v", err)
	}
	// Delete c2 via BulkDelete (unattached) and c3 via DeleteOrphansContext.
	bulkRes, _, err := svc.BulkDelete(inboundSvc, []string{c2.Email}, false)
	if err != nil || bulkRes.Deleted != 1 {
		t.Fatalf("BulkDelete c2: res=%+v err=%v", bulkRes, err)
	}
	if _, err := svc.DeleteOrphansContext(t.Context()); err != nil {
		t.Fatalf("DeleteOrphansContext: %v", err)
	}
	for _, wantEmail := range []string{c2.Email, c3.Email} {
		var count int64
		if err := db.Model(&model.NodePendingReplicaRetirement{}).Where("node_id = ? AND email = ?", node1.Id, wantEmail).Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("retirement for %s count=%d err=%v, want 1", wantEmail, count, err)
		}
	}
	var neverRetireCount int64
	if err := db.Model(&model.NodePendingReplicaRetirement{}).Where("email = ?", cNeverPushed.Email).Count(&neverRetireCount).Error; err != nil || neverRetireCount != 0 {
		t.Fatalf("never-pushed client queued retirement: count=%d err=%v", neverRetireCount, err)
	}

	// Same-peer reattachment of c2 cancels its stale retirement intent.
	c2New := model.Client{Email: c2.Email, ID: "55555555-5555-5555-5555-555555555555", SubID: "sub-c2-new", Enable: true, CreatedAt: now + 1000}
	if err := svc.ApplyInboundClientDelta(nil, ib1b.Id, []model.Client{c2New}, nil); err != nil {
		t.Fatalf("reattach c2New on node1: %v", err)
	}
	var c2RetireCount int64
	if err := db.Model(&model.NodePendingReplicaRetirement{}).Where("node_id = ? AND email = ?", node1.Id, c2.Email).Count(&c2RetireCount).Error; err != nil || c2RetireCount != 0 {
		t.Fatalf("same-peer reattach did not cancel stale retirement: count=%d err=%v", c2RetireCount, err)
	}

	// Full permanent delete via queueNodeClientDeletes removes NodeClientReplica so no duplicate retirement is queued.
	markNodeReplicasConfirmed(node1.Id, []string{c2.Email})
	if err := runSerializedTx(func(tx *gorm.DB) error {
		_, err := queueNodeClientDeletes(tx, &node1.Id, []string{c2.Email})
		return err
	}); err != nil {
		t.Fatalf("queueNodeClientDeletes: %v", err)
	}
	var c2RepAfterFull int64
	if err := db.Model(&model.NodeClientReplica{}).Where("node_id = ? AND email = ?", node1.Id, c2.Email).Count(&c2RepAfterFull).Error; err != nil || c2RepAfterFull != 0 {
		t.Fatalf("queueNodeClientDeletes left NodeClientReplica behind: count=%d err=%v", c2RepAfterFull, err)
	}

	// Node deletion cleans up NodeClientReplica and NodePendingReplicaRetirement.
	if err := db.Where("node_id = ?", node1.Id).Delete(&model.Inbound{}).Error; err != nil {
		t.Fatalf("remove node1 inbounds: %v", err)
	}
	if err := (&NodeService{}).Delete(node1.Id); err != nil {
		t.Fatalf("NodeService.Delete: %v", err)
	}
	var leftoverReplicas, leftoverRetirements int64
	_ = db.Model(&model.NodeClientReplica{}).Where("node_id = ?", node1.Id).Count(&leftoverReplicas).Error
	_ = db.Model(&model.NodePendingReplicaRetirement{}).Where("node_id = ?", node1.Id).Count(&leftoverRetirements).Error
	if leftoverReplicas != 0 || leftoverRetirements != 0 {
		t.Fatalf("NodeService.Delete left replicas=%d retirements=%d", leftoverReplicas, leftoverRetirements)
	}
}

func TestRetireManagedReplica_GuardsAndPolicies(t *testing.T) {
	db := setupDeleteOrphans(t)
	useTestRuntimeManager(t)
	localInbound := &model.Inbound{
		UserId: 1, Remark: "local-vless", Enable: true, Listen: "127.0.0.1",
		Port: 14201, Protocol: model.VLESS, Settings: `{"clients":[]}`, Tag: "local-vless",
	}
	if err := db.Create(localInbound).Error; err != nil {
		t.Fatalf("create local inbound: %v", err)
	}
	const masterA = "master-guid-aaa"
	const masterB = "master-guid-bbb"

	masterSvcA := &ClientService{FromNodeSync: true, MasterGuid: masterA}
	masterSvcB := &ClientService{FromNodeSync: true, MasterGuid: masterB}
	localSvc := &ClientService{}
	now := time.Now().UnixMilli()

	// 1. Master-pushed replica (with no UUID so VLESS runtime check is skipped in DB-only unit test).
	managed := model.Client{Email: "managed@example.test", Password: "pw1", SubID: "sub-shared", Group: "grp-a", Enable: true, CreatedAt: now - 9000}
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{managed}, nil); err != nil {
		t.Fatalf("master push managed: %v", err)
	}
	// Shared SubID survivor to ensure shared HWIDs are preserved.
	survivor := model.Client{Email: "survivor@example.test", Password: "pw2", SubID: "sub-shared", Enable: true, CreatedAt: now - 8000}
	if err := localSvc.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{survivor}, nil); err != nil {
		t.Fatalf("create survivor: %v", err)
	}
	// Detach managed from localInbound -> now unattached master-owned replica.
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, nil, []string{managed.Email}); err != nil {
		t.Fatalf("detach managed: %v", err)
	}
	managedRec, err := localSvc.GetRecordByEmail(db, managed.Email)
	if err != nil {
		t.Fatalf("load managed: %v", err)
	}
	if managedRec.ReplicaOwnerGuid != masterA || managedRec.ReplicaProvenance != model.ClientReplicaProvenanceMaster {
		t.Fatalf("unexpected managed provenance: owner=%q prov=%q", managedRec.ReplicaOwnerGuid, managedRec.ReplicaProvenance)
	}

	// Seed traffic, global traffic, node baseline, IP, external link, shared HWID, and pending reset.
	if err := db.Create(&xray.ClientTraffic{InboundId: localInbound.Id, Email: managed.Email, Up: 120, Down: 340, Enable: true}).Error; err != nil {
		t.Fatalf("seed traffic: %v", err)
	}
	if err := db.Create(&model.ClientGlobalTraffic{Email: managed.Email, Up: 120, Down: 340}).Error; err != nil {
		t.Fatalf("seed global traffic: %v", err)
	}
	if err := db.Create(&model.ClientExternalLink{ClientId: managedRec.Id, Kind: "link", Value: "vless://ext", Remark: "ext"}).Error; err != nil {
		t.Fatalf("seed external link: %v", err)
	}
	if err := db.Create(&model.ClientHwid{SubID: "sub-shared", HwidHash: strings.Repeat("a", 64), FirstSeen: now, LastSeen: now}).Error; err != nil {
		t.Fatalf("seed shared hwid: %v", err)
	}
	if err := db.Create(&model.NodePendingReset{NodeId: 9, Email: managed.Email, QueuedAt: now}).Error; err != nil {
		t.Fatalf("seed pending reset: %v", err)
	}
	if err := db.Model(&model.ClientGroup{}).Where("name = ?", "grp-a").
		Updates(map[string]any{"reset_up": 500, "reset_down": 700}).Error; err != nil {
		t.Fatalf("seed client group: %v", err)
	}

	// Wrong master GUID must be rejected and retain the row.
	if _, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: managed.Email, Identity: managedRec.ClientDeleteIdentity(), MasterGuid: masterB,
	}); !errors.Is(err, runtime.ReplicaConflictOwnerMismatch) {
		t.Fatalf("wrong master err = %v, want ReplicaConflictOwnerMismatch", err)
	}
	// Wrong identity must be rejected and retain the row.
	if _, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: managed.Email, Identity: "wrong-identity", MasterGuid: masterA,
	}); !errors.Is(err, runtime.ReplicaConflictIdentityMismatch) {
		t.Fatalf("wrong identity err = %v, want ReplicaConflictIdentityMismatch", err)
	}

	// Valid conditional retirement removes the replica atomically and preserves shared HWID + pending reset + group baseline.
	downstreamPending, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: managed.Email, Identity: managedRec.ClientDeleteIdentity(), MasterGuid: masterA,
	})
	if err != nil || downstreamPending {
		t.Fatalf("RetireManagedReplica = (%v, %v), want (false, nil)", downstreamPending, err)
	}
	if _, err := localSvc.GetRecordByEmail(db, managed.Email); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("managed replica still exists after retirement: err=%v", err)
	}
	var trafficCount, globalCount, extCount, hwidCount, resetCount int64
	_ = db.Model(&xray.ClientTraffic{}).Where("email = ?", managed.Email).Count(&trafficCount).Error
	_ = db.Model(&model.ClientGlobalTraffic{}).Where("email = ?", managed.Email).Count(&globalCount).Error
	_ = db.Model(&model.ClientExternalLink{}).Where("client_id = ?", managedRec.Id).Count(&extCount).Error
	_ = db.Model(&model.ClientHwid{}).Where("sub_id = ?", "sub-shared").Count(&hwidCount).Error
	_ = db.Model(&model.NodePendingReset{}).Where("email = ?", managed.Email).Count(&resetCount).Error
	if trafficCount != 0 || globalCount != 0 || extCount != 0 {
		t.Fatalf("leftover replica rows: traffic=%d global=%d ext=%d", trafficCount, globalCount, extCount)
	}
	if hwidCount != 1 || resetCount != 1 {
		t.Fatalf("shared HWID (%d) or pending reset (%d) was unexpectedly dropped", hwidCount, resetCount)
	}
	var grp model.ClientGroup
	if err := db.Where("name = ?", "grp-a").Take(&grp).Error; err != nil {
		t.Fatalf("load group: %v", err)
	}
	if grp.ResetUp != 380 || grp.ResetDown != 360 {
		t.Fatalf("group baseline = (%d, %d), want (380, 360)", grp.ResetUp, grp.ResetDown)
	}

	// Replay after retirement reports already absent (idempotent for lost replies).
	if _, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: managed.Email, Identity: managedRec.ClientDeleteIdentity(), MasterGuid: masterA,
	}); !IsClientAlreadyAbsent(err) {
		t.Fatalf("replay err = %v, want IsClientAlreadyAbsent", err)
	}
	// Legitimate recreate with same email is NOT blocked by any tombstone.
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{managed}, nil); err != nil {
		t.Fatalf("recreate after retirement failed: %v", err)
	}

	// 2. Historical unknown unmarked row (ReplicaOwnerGuid == "") MUST be retained.
	historical := &model.ClientRecord{Email: "historical@example.test", SubID: "sub-hist", CreatedAt: now - 86400_000}
	if err := db.Create(historical).Error; err != nil {
		t.Fatalf("create historical: %v", err)
	}
	if _, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: historical.Email, Identity: historical.ClientDeleteIdentity(), MasterGuid: masterA,
	}); !errors.Is(err, runtime.ReplicaConflictNotOwned) {
		t.Fatalf("historical row err = %v, want ReplicaConflictNotOwned", err)
	}

	// 3. Standalone local client and imported client MUST be retained.
	localOnly := model.Client{Email: "local@example.test", Password: "pw", SubID: "sub-local", Enable: true, CreatedAt: now - 7000}
	if err := localSvc.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{localOnly}, nil); err != nil {
		t.Fatalf("create localOnly: %v", err)
	}
	if err := localSvc.ApplyInboundClientDelta(nil, localInbound.Id, nil, []string{localOnly.Email}); err != nil {
		t.Fatalf("detach localOnly: %v", err)
	}
	localOnlyRec, _ := localSvc.GetRecordByEmail(db, localOnly.Email)
	// Even if a master later touches the pre-existing local client, it MUST NOT claim ownership.
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{localOnly}, nil); err != nil {
		t.Fatalf("master touch localOnly: %v", err)
	}
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, nil, []string{localOnly.Email}); err != nil {
		t.Fatalf("master detach localOnly: %v", err)
	}
	if _, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: localOnly.Email, Identity: localOnlyRec.ClientDeleteIdentity(), MasterGuid: masterA,
	}); !errors.Is(err, runtime.ReplicaConflictNotOwned) {
		t.Fatalf("pre-existing local row err = %v, want ReplicaConflictNotOwned", err)
	}

	// 4. Internal maintenance SyncInbound (LocalOperator=false, e.g. delayed-start
	// activation or auto-renew) MUST preserve master replica ownership.
	claimed := model.Client{Email: "claimed@example.test", Password: "pw", SubID: "sub-claimed", Enable: true, CreatedAt: now - 6000}
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{claimed}, nil); err != nil {
		t.Fatalf("master create claimed: %v", err)
	}
	if err := localSvc.SyncInbound(nil, localInbound.Id, []model.Client{claimed}); err != nil {
		t.Fatalf("maintenance SyncInbound: %v", err)
	}
	maintRec, _ := localSvc.GetRecordByEmail(db, claimed.Email)
	if maintRec.ReplicaOwnerGuid != masterA || maintRec.ReplicaProvenance != model.ClientReplicaProvenanceMaster {
		t.Fatalf("maintenance SyncInbound stripped provenance = (%q, %q), want (%q, master_replica)", maintRec.ReplicaOwnerGuid, maintRec.ReplicaProvenance, masterA)
	}
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, nil, []string{claimed.Email}); err != nil {
		t.Fatalf("master detach claimed: %v", err)
	}
	// Explicit local operator attach/edit (LocalOperator=true) claims the replica.
	operatorSvc := &ClientService{LocalOperator: true}
	if err := operatorSvc.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{claimed}, nil); err != nil {
		t.Fatalf("local claim: %v", err)
	}
	if err := operatorSvc.ApplyInboundClientDelta(nil, localInbound.Id, nil, []string{claimed.Email}); err != nil {
		t.Fatalf("local detach claimed: %v", err)
	}
	claimedRec, _ := localSvc.GetRecordByEmail(db, claimed.Email)
	if claimedRec.ReplicaOwnerGuid != "" || claimedRec.ReplicaProvenance != model.ClientReplicaProvenanceLocalClaimed {
		t.Fatalf("claimed provenance = (%q, %q), want ('', local_claimed)", claimedRec.ReplicaOwnerGuid, claimedRec.ReplicaProvenance)
	}
	if _, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: claimed.Email, Identity: claimedRec.ClientDeleteIdentity(), MasterGuid: masterA,
	}); !errors.Is(err, runtime.ReplicaConflictNotOwned) {
		t.Fatalf("locally claimed row err = %v, want ReplicaConflictNotOwned", err)
	}

	// 5. Master replica touched by second master becomes shared -> retained.
	shared := model.Client{Email: "shared@example.test", Password: "pw", SubID: "sub-multi", Enable: true, CreatedAt: now - 5500}
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{shared}, nil); err != nil {
		t.Fatalf("masterA create shared: %v", err)
	}
	if err := masterSvcB.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{shared}, nil); err != nil {
		t.Fatalf("masterB touch shared: %v", err)
	}
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, nil, []string{shared.Email}); err != nil {
		t.Fatalf("detach shared: %v", err)
	}
	sharedRec, _ := localSvc.GetRecordByEmail(db, shared.Email)
	if sharedRec.ReplicaOwnerGuid != "" || sharedRec.ReplicaProvenance != model.ClientReplicaProvenanceShared {
		t.Fatalf("multi-master provenance = (%q, %q), want ('', shared)", sharedRec.ReplicaOwnerGuid, sharedRec.ReplicaProvenance)
	}
	if _, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: shared.Email, Identity: sharedRec.ClientDeleteIdentity(), MasterGuid: masterA,
	}); !errors.Is(err, runtime.ReplicaConflictNotOwned) {
		t.Fatalf("shared multi-master row err = %v, want ReplicaConflictNotOwned", err)
	}

	// 6. Master replica with surviving membership (e.g. direct SQL insert) MUST be retained with ReplicaConflictHasMemberships.
	attached := model.Client{Email: "attached@example.test", Password: "pw", SubID: "sub-att", Enable: true, CreatedAt: now - 5000}
	if err := masterSvcA.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{attached}, nil); err != nil {
		t.Fatalf("master create attached: %v", err)
	}
	attachedRec, _ := localSvc.GetRecordByEmail(db, attached.Email)
	if _, err := localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: attached.Email, Identity: attachedRec.ClientDeleteIdentity(), MasterGuid: masterA,
	}); !errors.Is(err, runtime.ReplicaConflictHasMemberships) {
		t.Fatalf("attached replica err = %v, want ReplicaConflictHasMemberships", err)
	}

	// 7. Multi-hop middle node: retiring an unattached replica promotes its downstream leaf replica and reports downstreamPending.
	leafNode, leafIb := seedTestNodeAndInbound(t, "leaf-hop", "ib-leaf", 14209)
	hopClient := model.Client{Email: "hop@example.test", Password: "pw", SubID: "sub-hop", Enable: true, CreatedAt: now - 4500}
	if err := masterSvcA.ApplyInboundClientDelta(nil, leafIb.Id, []model.Client{hopClient}, nil); err != nil {
		t.Fatalf("attach hopClient to leafIb: %v", err)
	}
	markNodeReplicasConfirmed(leafNode.Id, []string{hopClient.Email})
	if err := masterSvcA.ApplyInboundClientDelta(nil, leafIb.Id, nil, []string{hopClient.Email}); err != nil {
		t.Fatalf("detach hopClient from leafIb: %v", err)
	}
	hopRec, _ := localSvc.GetRecordByEmail(db, hopClient.Email)
	downstreamPending, err = localSvc.RetireManagedReplica(t.Context(), runtime.RetireReplicaRequest{
		Email: hopClient.Email, Identity: hopRec.ClientDeleteIdentity(), MasterGuid: masterA,
	})
	if err != nil || !downstreamPending {
		t.Fatalf("multi-hop retire = (%v, %v), want (true, nil)", downstreamPending, err)
	}
	var leafRetireCount int64
	if err := db.Model(&model.NodePendingReplicaRetirement{}).Where("node_id = ? AND email = ?", leafNode.Id, hopClient.Email).Count(&leafRetireCount).Error; err != nil || leafRetireCount != 1 {
		t.Fatalf("multi-hop leaf retirement count = %d (err=%v), want 1", leafRetireCount, err)
	}
}

func TestDeliverNodeReplicaRetirements_UnsupportedConflictAndGenerationCAS(t *testing.T) {
	db := setupDeleteOrphans(t)
	useTestRuntimeManager(t)
	inboundSvc := &InboundService{}

	var supportsCap atomic.Bool
	var retireMode atomic.Int32 // 0=applied, 1=conflict, 2=pending
	var retireCalls atomic.Int32
	var legacyDelCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if supportsCap.Load() {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
		} else {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapBoundClientDelete+","+wirecodec.CapClientDeleteOutcome)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/panel/api/inbounds/catalog":
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
		case strings.HasPrefix(r.URL.Path, "/panel/api/clients/del"):
			legacyDelCalls.Add(1)
			http.Error(w, "legacy delete must not be called", http.StatusInternalServerError)
		case r.URL.Path == "/panel/api/clients/retireReplica":
			if !supportsCap.Load() {
				http.NotFound(w, r)
				return
			}
			retireCalls.Add(1)
			switch retireMode.Load() {
			case 0:
				_, _ = w.Write([]byte(`{"success":true,"obj":{"retireOutcome":"applied","nodePending":false}}`))
			case 1:
				_, _ = w.Write([]byte(`{"success":true,"obj":{"retireOutcome":"conflict","retireConflict":"replica_not_owned"}}`))
			case 2:
				_, _ = w.Write([]byte(`{"success":true,"obj":{"retireOutcome":"pending","nodePending":true,"retirePendingReason":"child_delete_pending"}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	node := &model.Node{
		Name:                "retire-peer",
		Scheme:              parsed.Scheme,
		Address:             parsed.Hostname(),
		Port:                port,
		BasePath:            "/",
		ApiToken:            "test-token",
		Enable:              true,
		AllowPrivateAddress: true,
		Status:              "online",
		Guid:                "peer-guid-1",
		ConfigDirty:         true,
		CreatedAt:           time.Now().UnixMilli(),
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	rt := runtime.NewRemote(node, nil)

	row := model.NodePendingReplicaRetirement{
		NodeId:        node.Id,
		Email:         "retire-me@example.test",
		ClientId:      10,
		Generation:    "gen-1",
		Identity:      strings.Repeat("b", 64),
		MasterGuid:    "master-guid-1",
		NodeGuid:      node.Guid,
		NodeCreatedAt: node.CreatedAt,
		QueuedAt:      time.Now().UnixMilli(),
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	NotifyReplicaRetirementsPending(node.Id)

	// 1. Dirty node must skip retirement until config_dirty clears (detach convergence first).
	if err := inboundSvc.DeliverNodeReplicaRetirements(t.Context(), rt, node); err != nil {
		t.Fatalf("dirty DeliverNodeReplicaRetirements: %v", err)
	}
	if retireCalls.Load() != 0 {
		t.Fatalf("retire called while config_dirty=true")
	}

	// Clear config_dirty.
	if err := db.Model(node).Update("config_dirty", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Take(node, node.Id).Error; err != nil {
		t.Fatal(err)
	}

	// 2. Unsupported peer quarantines as unsupported_peer without falling back to legacy delete or dirtying config.
	supportsCap.Store(false)
	if err := inboundSvc.DeliverNodeReplicaRetirements(t.Context(), rt, node); err != nil {
		t.Fatalf("unsupported DeliverNodeReplicaRetirements: %v", err)
	}
	if legacyDelCalls.Load() != 0 {
		t.Fatalf("fallback to legacy delete occurred on unsupported peer")
	}
	var stored model.NodePendingReplicaRetirement
	if err := db.Where("node_id = ? AND email = ?", node.Id, row.Email).Take(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RecoveryState != replicaRetireStateUnsupported {
		t.Fatalf("recovery_state = %q, want %q", stored.RecoveryState, replicaRetireStateUnsupported)
	}
	var refreshedNode model.Node
	_ = db.Take(&refreshedNode, node.Id).Error
	if refreshedNode.ConfigDirty {
		t.Fatalf("unsupported peer marked node config_dirty=true")
	}

	// 3. Peer upgrades -> re-probe succeeds and deletes the retirement row via generation CAS.
	supportsCap.Store(true)
	retireMode.Store(0)
	// Fast-forward last_attempt_at past probe delay.
	if err := db.Model(&model.NodePendingReplicaRetirement{}).Where("node_id = ? AND email = ?", node.Id, row.Email).
		Update("last_attempt_at", time.Now().Add(-10*time.Minute).UnixNano()).Error; err != nil {
		t.Fatal(err)
	}
	RearmNodeReplicaRetirements(node.Id)
	if err := inboundSvc.DeliverNodeReplicaRetirements(t.Context(), rt, node); err != nil {
		t.Fatalf("upgraded DeliverNodeReplicaRetirements: %v", err)
	}
	var remaining int64
	_ = db.Model(&model.NodePendingReplicaRetirement{}).Where("node_id = ?", node.Id).Count(&remaining).Error
	if remaining != 0 || retireCalls.Load() != 1 {
		t.Fatalf("after upgrade remaining=%d retireCalls=%d, want 0 and 1", remaining, retireCalls.Load())
	}
	if NodeHasDueReplicaRetirements(node.Id, time.Now()) {
		t.Fatalf("NodeHasDueReplicaRetirements remained true after queue drained")
	}

	// 4. Conflict outcome quarantines permanently without blocking future steady-state ticks.
	conflictRow := row
	conflictRow.Email = "conflict@example.test"
	conflictRow.Generation = "gen-conflict"
	if err := db.Create(&conflictRow).Error; err != nil {
		t.Fatal(err)
	}
	NotifyReplicaRetirementsPending(node.Id)
	retireMode.Store(1)
	if err := inboundSvc.DeliverNodeReplicaRetirements(t.Context(), rt, node); err != nil {
		t.Fatalf("conflict DeliverNodeReplicaRetirements: %v", err)
	}
	stored = model.NodePendingReplicaRetirement{}
	if err := db.Where("node_id = ? AND email = ?", node.Id, conflictRow.Email).Take(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RecoveryState != string(runtime.ReplicaConflictNotOwned) {
		t.Fatalf("conflict recovery_state = %q, want %q", stored.RecoveryState, runtime.ReplicaConflictNotOwned)
	}
	if NodeHasDueReplicaRetirements(node.Id, time.Now().Add(time.Hour)) {
		t.Fatalf("terminal conflict kept node scheduled for polling")
	}

	// 5. Enrollment mismatch quarantines without calling the remote peer.
	mismatchRow := row
	mismatchRow.Email = "rebound@example.test"
	mismatchRow.Generation = "gen-rebound"
	mismatchRow.NodeGuid = "other-peer-guid"
	if err := db.Create(&mismatchRow).Error; err != nil {
		t.Fatal(err)
	}
	beforeCalls := retireCalls.Load()
	NotifyReplicaRetirementsPending(node.Id)
	if err := inboundSvc.DeliverNodeReplicaRetirements(t.Context(), rt, node); err != nil {
		t.Fatalf("enrollment mismatch DeliverNodeReplicaRetirements: %v", err)
	}
	if retireCalls.Load() != beforeCalls {
		t.Fatalf("enrollment mismatch still called remote peer")
	}
	stored = model.NodePendingReplicaRetirement{}
	if err := db.Where("node_id = ? AND email = ?", node.Id, mismatchRow.Email).Take(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RecoveryState != replicaRetireStateEnrollment {
		t.Fatalf("enrollment mismatch state = %q, want %q", stored.RecoveryState, replicaRetireStateEnrollment)
	}

	// 6. Stale generation delete CAS does NOT consume a newer replacement generation.
	casRow := row
	casRow.Email = "cas@example.test"
	casRow.Generation = "gen-new"
	if err := db.Create(&casRow).Error; err != nil {
		t.Fatal(err)
	}
	stale := casRow
	stale.Generation = "gen-old"
	if err := deleteNodeReplicaRetirement(t.Context(), stale); err != nil {
		t.Fatalf("stale delete CAS: %v", err)
	}
	var casCount int64
	_ = db.Model(&model.NodePendingReplicaRetirement{}).Where("node_id = ? AND email = ? AND generation = ?", node.Id, casRow.Email, "gen-new").Count(&casCount).Error
	if casCount != 1 {
		t.Fatalf("stale generation deleted replacement intent")
	}
}

func TestAuditUnattachedClients_5031HistoricalCohort(t *testing.T) {
	db := setupDeleteOrphans(t)
	svc := &ClientService{}

	// Seed a disposable 5,031-row unattached cohort with mixed provenance classes
	// plus attached rows to verify keyset pagination and redacted summary counts.
	const (
		totalUnattached = 5031
		nManaged        = 20
		nSyncOrphan     = 11
		nLocal          = 50
		nImported       = 30
		nLocalClaimed   = 20
		nUnknown        = totalUnattached - nManaged - nSyncOrphan - nLocal - nImported - nLocalClaimed
		nWithTraffic    = 140
	)
	oldCreated := time.Now().Add(-45 * 24 * time.Hour).UnixMilli()
	ib := &model.Inbound{
		UserId: 1, Remark: "attached-ib", Enable: true, Listen: "127.0.0.1",
		Port: 14301, Protocol: model.VLESS, Settings: `{"clients":[]}`, Tag: "attached-ib",
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}

	records := make([]model.ClientRecord, 0, totalUnattached+10)
	for i := range totalUnattached {
		rec := model.ClientRecord{
			Email:     fmt.Sprintf("secret-user-%04d@private.example", i),
			SubID:     fmt.Sprintf("sub-secret-%04d", i),
			UUID:      fmt.Sprintf("uuid-secret-%04d", i),
			Enable:    i < 4887,
			CreatedAt: oldCreated,
		}
		switch {
		case i < nManaged:
			rec.ReplicaOwnerGuid = "master-guid-audit"
			rec.ReplicaProvenance = model.ClientReplicaProvenanceMaster
		case i < nManaged+nSyncOrphan:
			rec.SyncOrphanedAt = oldCreated
			rec.SyncOrphanedBy = 1
		case i < nManaged+nSyncOrphan+nLocal:
			rec.ReplicaProvenance = model.ClientReplicaProvenanceLocal
		case i < nManaged+nSyncOrphan+nLocal+nImported:
			rec.ReplicaProvenance = model.ClientReplicaProvenanceImport
		case i < nManaged+nSyncOrphan+nLocal+nImported+nLocalClaimed:
			rec.ReplicaProvenance = model.ClientReplicaProvenanceLocalClaimed
		default:
			// Historical unmarked row: empty owner + empty provenance + zero sync_orphaned_at.
		}
		records = append(records, rec)
	}
	for i := range 10 {
		records = append(records, model.ClientRecord{
			Email:     fmt.Sprintf("attached-%d@private.example", i),
			SubID:     fmt.Sprintf("sub-att-%d", i),
			Enable:    true,
			CreatedAt: oldCreated,
		})
	}
	if err := db.CreateInBatches(&records, 500).Error; err != nil {
		t.Fatalf("seed 5031 cohort: %v", err)
	}
	// GORM default:true overrides false on bulk insert; restore disabled count cleanly.
	var disableIDs []int
	for i := 4887; i < totalUnattached; i++ {
		disableIDs = append(disableIDs, records[i].Id)
	}
	if err := db.Model(&model.ClientRecord{}).Where("id IN ?", disableIDs).UpdateColumn("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	// Link the last 10 records to ib.
	links := make([]model.ClientInbound, 0, 10)
	for i := totalUnattached; i < len(records); i++ {
		links = append(links, model.ClientInbound{ClientId: records[i].Id, InboundId: ib.Id})
	}
	if err := db.Create(&links).Error; err != nil {
		t.Fatal(err)
	}
	// Seed 140 traffic rows on unattached clients.
	traffics := make([]xray.ClientTraffic, 0, nWithTraffic)
	for i := range nWithTraffic {
		traffics = append(traffics, xray.ClientTraffic{InboundId: ib.Id, Email: records[i].Email, Up: 10, Down: 20, Enable: true})
	}
	if err := db.CreateInBatches(&traffics, 200).Error; err != nil {
		t.Fatal(err)
	}

	// Walk the entire 5,031-row cohort via bounded keyset pagination (500/page) and verify read-only summary.
	started := time.Now()
	firstPage, err := svc.AuditUnattachedClients(t.Context(), UnattachedClientAuditParams{Limit: 500, IncludeSummary: true})
	if err != nil {
		t.Fatalf("AuditUnattachedClients first page: %v", err)
	}
	elapsed := time.Since(started)
	if firstPage.Summary == nil {
		t.Fatalf("expected audit summary")
	}
	if firstPage.Summary.TotalUnattached != totalUnattached {
		t.Fatalf("TotalUnattached = %d, want %d", firstPage.Summary.TotalUnattached, totalUnattached)
	}
	if firstPage.Summary.EnabledCount != 4887 || firstPage.Summary.WithTrafficCount != nWithTraffic {
		t.Fatalf("enabled=%d traffic=%d, want 4887 and %d", firstPage.Summary.EnabledCount, firstPage.Summary.WithTrafficCount, nWithTraffic)
	}
	if firstPage.Summary.CountsByClass[UnattachedClassUnknownHistorical] != nUnknown {
		t.Fatalf("unknown_historical = %d, want %d", firstPage.Summary.CountsByClass[UnattachedClassUnknownHistorical], nUnknown)
	}
	if firstPage.Summary.CountsByClass[UnattachedClassManagedReplica] != nManaged ||
		firstPage.Summary.CountsByClass[UnattachedClassSyncOrphanMarked] != nSyncOrphan ||
		firstPage.Summary.CountsByClass[UnattachedClassExplicitLocal] != nLocal+nImported+nLocalClaimed {
		t.Fatalf("unexpected CountsByClass: %+v", firstPage.Summary.CountsByClass)
	}

	// Verify no raw emails or credentials appear in the serialized report.
	encoded, err := json.Marshal(firstPage)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "secret-user-") || strings.Contains(string(encoded), "uuid-secret-") || strings.Contains(string(encoded), "sub-secret-") {
		t.Fatalf("audit response leaked raw email or credential")
	}

	// Walk remaining keyset pages without duplicates or gaps.
	seen := make(map[int]struct{}, totalUnattached)
	for _, item := range firstPage.Items {
		seen[item.ID] = struct{}{}
	}
	cursor := firstPage.NextCursor
	hasMore := firstPage.HasMore
	for hasMore {
		page, err := svc.AuditUnattachedClients(t.Context(), UnattachedClientAuditParams{AfterID: cursor, Limit: 500})
		if err != nil {
			t.Fatalf("AuditUnattachedClients cursor=%d: %v", cursor, err)
		}
		for _, item := range page.Items {
			if _, dup := seen[item.ID]; dup {
				t.Fatalf("duplicate client id %d in keyset pagination", item.ID)
			}
			seen[item.ID] = struct{}{}
		}
		cursor = page.NextCursor
		hasMore = page.HasMore
	}
	if len(seen) != totalUnattached {
		t.Fatalf("paginated count = %d, want %d", len(seen), totalUnattached)
	}

	// Verify strictly read-only: zero rows were deleted or marked sync_orphaned.
	var totalNow, syncMarkedNow int64
	_ = db.Model(&model.ClientRecord{}).Count(&totalNow).Error
	_ = db.Model(&model.ClientRecord{}).Where("sync_orphaned_at > 0").Count(&syncMarkedNow).Error
	if totalNow != totalUnattached+10 || syncMarkedNow != nSyncOrphan {
		t.Fatalf("audit mutated DB: total=%d marked=%d", totalNow, syncMarkedNow)
	}
	t.Logf("audited 5,031 historical unattached cohort (summary + first page) in %v", elapsed)
}

func TestRetireManagedReplica_DirectMembershipInsertPostgres(t *testing.T) {
	db := setupDeleteOrphans(t)
	if db.Name() != database.DialectPostgres {
		t.Skip("requires concurrent PostgreSQL key and row locking")
	}
	localInbound := &model.Inbound{
		UserId: 1, Remark: "pg-local", Enable: true, Listen: "127.0.0.1",
		Port: 14401, Protocol: model.VLESS, Settings: `{"clients":[]}`, Tag: "pg-local",
	}
	if err := db.Create(localInbound).Error; err != nil {
		t.Fatal(err)
	}
	const masterGuid = "pg-master-guid"
	masterSvc := &ClientService{FromNodeSync: true, MasterGuid: masterGuid}
	client := model.Client{Email: "pg-race@example.test", Password: "pw", SubID: "sub-pg-race", Enable: true, CreatedAt: time.Now().UnixMilli() - 1000}
	if err := masterSvc.ApplyInboundClientDelta(nil, localInbound.Id, []model.Client{client}, nil); err != nil {
		t.Fatal(err)
	}
	if err := masterSvc.ApplyInboundClientDelta(nil, localInbound.Id, nil, []string{client.Email}); err != nil {
		t.Fatal(err)
	}
	rec, err := masterSvc.GetRecordByEmail(db, client.Email)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	waitForLock := func(pattern string) {
		t.Helper()
		for {
			var blocked bool
			if err := db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE ?)`, pattern).Scan(&blocked).Error; err != nil {
				t.Fatal(err)
			}
			if blocked {
				return
			}
		}
	}

	// Hold a KEY SHARE lock via a concurrent direct membership insert transaction
	// so RetireManagedReplica's FOR UPDATE lock waits until the insert commits.
	tx := db.WithContext(ctx).Begin()
	defer tx.Rollback()
	if err := tx.Exec(`INSERT INTO client_inbounds (client_id, inbound_id) VALUES (?, ?)`, rec.Id, localInbound.Id).Error; err != nil {
		t.Fatalf("direct membership insert: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := (&ClientService{}).RetireManagedReplica(ctx, runtime.RetireReplicaRequest{
			Email: rec.Email, Identity: rec.ClientDeleteIdentity(), MasterGuid: masterGuid,
		})
		done <- err
	}()

	waitForLock("%clients%FOR UPDATE%")
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("commit direct membership insert: %v", err)
	}
	if err := <-done; !errors.Is(err, runtime.ReplicaConflictHasMemberships) {
		t.Fatalf("RetireManagedReplica after concurrent direct insert = %v, want ReplicaConflictHasMemberships", err)
	}
	var surviving int64
	if err := db.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Count(&surviving).Error; err != nil || surviving != 1 {
		t.Fatalf("concurrently attached client was deleted: surviving=%d err=%v", surviving, err)
	}
}
