package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestReconcileNodeKeepsStagedMoveDestination(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-reconcile.db")
	ts, deleted := fakeNodePanel(t, map[string]int{"move-target": 101, "orphan": 102})
	node := reconcileTestNode(t, ts, "destination", "all", nil)
	seedInboundConflictNode(t, "move-target", "", 4443, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`, nil)
	var inbound model.Inbound
	if err := db.Where("tag = ?", "move-target").First(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	plan := inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, DestinationNodeID: node.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	svc := &InboundService{}
	turn := reserveNodeConfigTurn(node.Id, 0, nodeFullReconcile)
	t.Cleanup(turn.release)
	wait, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, err := svc.ReserveInboundMove(wait, plan); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reservation overtook admitted reconciliation: %v", err)
	}
	if err := inboundmove.CheckInboundFence(t.Context(), db, inbound.Id); err != nil {
		t.Fatalf("cancelled waiter left a reservation: %v", err)
	}
	turn.release()
	job, err := svc.ReserveInboundMove(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileNode(t.Context(), runtime.NewRemote(node, nil), node); !errors.Is(err, inboundmove.ErrReserved) {
		t.Errorf("active move should keep reconciliation pending: %v", err)
	}
	if got := deleted(); !slices.Equal(got, []int{102}) {
		t.Fatalf("reconcile deleted %v, want only the unrelated orphan deleted", got)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileNode(t.Context(), runtime.NewRemote(node, nil), node); err != nil {
		t.Fatalf("reconcile after releasing the fence: %v", err)
	}
	if got := deleted(); !slices.Contains(got, 101) {
		t.Fatalf("released tag did not return to ordinary reconciliation: %v", got)
	}
}

func TestNodeSnapshotPreservesReservedSourceAndSkipsStagedCopy(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-snapshot.db")
	source := &model.Node{Name: "source", Address: "192.0.2.1", Port: 2053, Enable: true}
	destination := &model.Node{Name: "destination", Address: "192.0.2.2", Port: 2053, Enable: true}
	seedNodeRow(t, db, source)
	seedNodeRow(t, db, destination)
	const tag, port = "moving-inbound", 4443
	inbound := model.Inbound{Tag: tag, Port: port, NodeID: &source.Id, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[]}`}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	if _, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, SourceNodeID: source.Id, DestinationNodeID: destination.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}); err != nil {
		t.Fatal(err)
	}
	ordinary := func(tag string, port int) *model.Inbound {
		return &model.Inbound{Tag: tag, Port: port, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[]}`}
	}
	if _, err := svc.SetRemoteTraffic(source.Id, &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{ordinary("source-sibling", 4444)},
	}, false, false); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&inbound, inbound.Id).Error; err != nil {
		t.Fatalf("snapshot swept the reserved source: %v", err)
	}
	if _, err := svc.SetRemoteTraffic(destination.Id, &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{ordinary(tag, port), ordinary("destination-sibling", 4445)},
	}, false, false); err != nil {
		t.Fatal(err)
	}
	var tags []string
	if err := db.Model(&model.Inbound{}).Where("node_id = ?", destination.Id).Order("tag").Pluck("tag", &tags).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tags, []string{"destination-sibling"}) {
		t.Fatalf("destination adopted %v, want only the unrelated inbound", tags)
	}
}

func TestInboundMoveSnapshotVersionRejectsPollSpanningCancellation(t *testing.T) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-snapshot-stale.db")
	node := &model.Node{Name: "destination", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online"}
	seedNodeRow(t, db, node)
	inbound := model.Inbound{Tag: "copy-awaiting-cleanup", Port: 4443, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	job, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, DestinationNodeID: node.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := ReadNodeMovePollStamp(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MergeOnlineNodeTraffic(t.Context(), node, &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{&inbound},
	}, false, false, svc.BeginNodeOnlinePoll(node.Id), time.Now(), stamp); !errors.Is(err, ErrStaleInboundMovePoll) {
		t.Fatalf("a snapshot fetched before the fence changed was accepted: %v", err)
	}
	var count int64
	if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("rejected snapshot changed the destination catalog: count=%d, err=%v", count, err)
	}
}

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

func TestInboundMoveFencesPendingDeletesAndScopedRemarks(t *testing.T) {
	t.Run("legacy", func(t *testing.T) { testInboundMoveFencesPendingDeletesAndScopedRemarks(t, false) })
	t.Run("protobuf", func(t *testing.T) { testInboundMoveFencesPendingDeletesAndScopedRemarks(t, true) })
}

func testInboundMoveFencesPendingDeletesAndScopedRemarks(t *testing.T, typed bool) {
	db := initNodeSnapshotDB(t, t.TempDir()+"/move-delete-reconcile.db")
	const movingTag, siblingTag, email = "moving", "sibling", "moving@example.test"
	remarks := make(chan string, 4)
	caps := wirecodec.CapScopedInboundRemark + "," + wirecodec.CapBoundClientDelete
	if typed {
		caps += "," + wirecodec.CapProtobuf
	}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, caps)
		wantProto := wirecodec.AcceptsProtobuf(r.Header.Get("Accept"))
		reply := &nodepb.Envelope{Success: true}
		var obj any
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			options := []runtime.RemoteInboundOption{
				{Id: 101, Tag: movingTag, Remark: "old", Port: 4443, Protocol: model.VLESS},
				{Id: 102, Tag: siblingTag, Remark: "old", Port: 4444, Protocol: model.VLESS},
			}
			obj = options
			if wantProto {
				reply.Obj = &nodepb.Envelope_InboundCatalog{InboundCatalog: runtime.RemoteInboundOptionsToProto(options)}
			}
		case "/panel/api/inbounds/101/guardedRemark", "/panel/api/inbounds/102/guardedRemark":
			var tag string
			var fenceEmails []string
			if typed {
				if !wantProto || !wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type")) {
					t.Error("guarded remark did not negotiate Protobuf")
				}
				raw, err := io.ReadAll(r.Body)
				var request nodepb.GuardedRemarkRequest
				if err != nil || proto.Unmarshal(raw, &request) != nil {
					t.Error("invalid typed guarded remark request")
				}
				tag, fenceEmails = request.Tag, request.DeleteFenceEmails
				reply.Obj = &nodepb.Envelope_GuardedRemark{GuardedRemark: &nodepb.GuardedRemarkResult{}}
			} else {
				if err := r.ParseForm(); err != nil || wantProto {
					t.Error("invalid legacy guarded remark request")
				}
				tag, fenceEmails = r.PostFormValue("tag"), r.PostForm["deleteFenceEmail"]
			}
			if !slices.Contains(fenceEmails, email) {
				t.Error("guarded remark lost the pending delete identity")
			}
			remarks <- tag
		default:
			t.Errorf("reconcile sent an unsafe request while the queue was pending: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected route", http.StatusBadRequest)
			return
		}
		if wantProto {
			raw, err := proto.Marshal(reply)
			if err != nil {
				t.Error(err)
				return
			}
			w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
			_, _ = w.Write(raw)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj})
	}))
	t.Cleanup(peer.Close)
	node := reconcileTestNode(t, peer, "destination", "all", nil)
	moving := model.Inbound{Tag: movingTag, Port: 4443, Protocol: model.VLESS, NodeID: &node.Id, Remark: "moving desired"}
	sibling := model.Inbound{Tag: siblingTag, Port: 4444, Protocol: model.VLESS, NodeID: &node.Id, Remark: "sibling desired"}
	client := model.ClientRecord{Email: email, UUID: uuid.NewString()}
	destination := model.Node{Name: "other-node", Address: "192.0.2.2", Port: 2053, Enable: true}
	receiver := model.Inbound{UserId: 42, Tag: "receiver-participant", Port: 4445, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	for _, row := range []any{&moving, &sibling, &client, &destination, &receiver} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.ClientInbound{InboundId: moving.Id, ClientId: client.Id}).Error; err != nil {
		t.Fatal(err)
	}
	queued := []model.NodePendingClientDelete{
		{NodeId: node.Id, Email: email, Generation: uuid.NewString()},
		{NodeId: node.Id, Email: "backoff@example.test", Generation: uuid.NewString(), LastAttemptAt: time.Now().UnixNano(), RecoveryState: "bound_peer_required"},
	}
	if err := db.Create(&queued).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	_, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: moving.Id, SourceNodeID: node.Id, DestinationNodeID: destination.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileNode(t.Context(), runtime.NewRemote(node, nil), node); !errors.Is(err, inboundmove.ErrReserved) ||
		!errors.Is(err, ErrNodeClientDeleteCoolingDown) {
		t.Fatalf("reconcile lost the reservation or queue retry: %v", err)
	}
	if len(remarks) != 1 || <-remarks != siblingTag {
		t.Fatal("only the unrelated inbound should receive guarded remark repair")
	}
	var untouched []model.NodePendingClientDelete
	if err := db.Order("email").Find(&untouched).Error; err != nil || !slices.Equal(untouched, []model.NodePendingClientDelete{queued[1], queued[0]}) {
		t.Fatalf("skip changed queued generations or retry times: %+v, %v", untouched, err)
	}
	receiverJob, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: receiver.Id, DestinationNodeID: destination.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileInboundRemark(receiver.UserId, receiver.Id, receiver.Tag, "blocked", []string{"unrelated@example.test"}); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("guarded remark bypassed the receiving panel's move fence: %v", err)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, receiverJob.OperationID, receiverJob.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileInboundRemark(receiver.UserId, receiver.Id, receiver.Tag, "allowed", []string{"unrelated@example.test"}); err != nil {
		t.Fatalf("remark stayed fenced after cancellation: %v", err)
	}
}
