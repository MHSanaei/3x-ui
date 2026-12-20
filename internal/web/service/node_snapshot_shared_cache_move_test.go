package service

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// An admitted shared cache must not survive a move fence or bypass its stale
// poll and pending-delete checks. Use a real remote sibling accumulator.
func TestNodeSnapshotSharedCacheMoveAbortAndDeleteFence(t *testing.T) {
	db, svc, snap, home := sharedHomedSnapshotFixture(t, true)
	var source model.Inbound
	if err := db.Where("node_id = ?", 1).First(&source).Error; err != nil {
		t.Fatal(err)
	}
	var node model.Node
	if err := db.Model(&model.Node{}).Where("id = ?", 1).Update("status", "online").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&node, 1).Error; err != nil {
		t.Fatal(err)
	}
	cs := &snap.Inbounds[0].ClientStats[0]
	cs.Up = 100
	convergeSharedSnapshot(t, svc, snap)
	before, err := ReadNodeMovePollStamp(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	job, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: source.Id, SourceNodeID: 1, DestinationNodeID: 2,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatal(err)
	}
	merge := func(stamp NodeMovePollStamp) error {
		_, err := svc.MergeOnlineNodeTraffic(t.Context(), &node, snap, false, false, svc.BeginNodeOnlinePoll(1), time.Now(), stamp)
		return err
	}
	cs.Up, cs.Enable, cs.Total = 150, false, 10
	if err := merge(before); !errors.Is(err, ErrStaleInboundMovePoll) {
		t.Fatalf("pre-reservation poll = %v, want stale", err)
	}
	assertUpDown(t, readTraffic(t, db, cs.Email), 100, 0, "stale poll must not account")
	during, err := ReadNodeMovePollStamp(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := merge(during); err != nil {
		t.Fatal(err)
	}
	if svc.snapshotMerges[1] != nil {
		t.Fatal("active move admitted a shared cache")
	}
	if got := readTraffic(t, db, cs.Email); got.Up != 150 || !got.Enable || got.Total != 1000 || got.InboundId != home {
		t.Fatalf("fenced poll changed lifecycle or lost usage: %+v", got)
	}
	assertSharedSnapshotIdentity(t, db)

	// A queued deletion for a moving client must not reach the peer or advance
	// its retry metadata while the shared cache is invalidated by the fence.
	queued := model.NodePendingClientDelete{NodeId: 1, Email: cs.Email, Generation: uuid.NewString()}
	if err := db.Create(&queued).Error; err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	t.Cleanup(peer.Close)
	host, port, err := net.SplitHostPort(peer.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	peerNode := node
	peerNode.Address, peerNode.Port, peerNode.Scheme, peerNode.AllowPrivateAddress = host, portNumber, "http", true
	// The fence filters the row before the runtime is consulted.
	fences, err := readNodeMoveFences(db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := deliverNodeClientDeletes(t.Context(), 1, runtime.NewRemote(&peerNode, nil), fences); !errors.Is(err, ErrNodeClientDeleteCoolingDown) {
		t.Fatalf("fenced pending delete = %v", err)
	}
	var saved model.NodePendingClientDelete
	if err := db.Where("node_id = ? AND email = ?", 1, cs.Email).First(&saved).Error; err != nil || saved.Generation != queued.Generation || saved.LastAttemptAt != queued.LastAttemptAt || requests.Load() != 0 {
		t.Fatalf("fenced delete modified evidence: %+v, %v", saved, err)
	}

	if err := inboundmove.CancelBeforeExecution(t.Context(), db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	cs.Up, cs.Enable, cs.Total = 175, true, 1000
	if err := merge(during); !errors.Is(err, ErrStaleInboundMovePoll) {
		t.Fatalf("delayed poll spanning abort = %v, want stale", err)
	}
	assertUpDown(t, readTraffic(t, db, cs.Email), 150, 0, "delayed poll after abort")
	// The queue fixture was deliberately never delivered. Remove only the test
	// evidence before checking the ordinary post-abort merge/cache path.
	if err := db.Where("node_id = ? AND email = ?", 1, cs.Email).Delete(&model.NodePendingClientDelete{}).Error; err != nil {
		t.Fatal(err)
	}
	after, err := ReadNodeMovePollStamp(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := merge(after); err != nil {
			t.Fatal(err)
		}
	}
	if svc.snapshotMerges[1] == nil {
		t.Fatal("shared cache did not recover after abort")
	}
	if got := readTraffic(t, db, cs.Email); got.Up != 175 || !got.Enable || got.Total != 1000 || got.InboundId != home {
		t.Fatalf("post-abort merge lost or duplicated accounting: %+v", got)
	}
	assertSharedSnapshotIdentity(t, db)
	var retained model.Inbound
	if err := db.First(&retained, source.Id).Error; err != nil || retained.NodeID == nil || *retained.NodeID != 1 {
		t.Fatalf("abort changed source ownership: %+v, %v", retained, err)
	}
}
