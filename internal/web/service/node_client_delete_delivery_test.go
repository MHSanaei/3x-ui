package service

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// One deletion the node refused used to end the reconcile before any inbound was
// pushed: the node stayed pending for good and the deleted client stayed connected.
func TestReconcileOutlivesAClientDeletionTheNodeCannotSettle(t *testing.T) {
	for _, tc := range []struct {
		name        string
		refuse      func(http.ResponseWriter) map[string]any
		wantCleared bool
		wantState   string
		wantFailure string
	}{
		{
			name: "the node holds another client under the email",
			refuse: func(http.ResponseWriter) map[string]any {
				return map[string]any{"success": false, "obj": map[string]string{"deleteBindingState": "receiver_identity_mismatch"}}
			},
			wantCleared: true,
			wantState:   "receiver_identity_mismatch",
		},
		{
			name: "the node answers with a server error",
			refuse: func(w http.ResponseWriter) map[string]any {
				w.WriteHeader(http.StatusInternalServerError)
				return nil
			},
			wantFailure: "deliver node client deletes: client delete request received HTTP 500",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "delete.db"))
			StartTrafficWriter()
			t.Cleanup(StopTrafficWriter)
			var pushes, binds atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, wirecodec.CapBoundClientDelete)
				reply := map[string]any{"success": true}
				switch {
				case r.URL.Path == "/panel/api/inbounds/catalog" || r.URL.Path == "/panel/api/inbounds/list":
					reply["obj"] = []runtime.RemoteInboundOption{
						{Id: 41, Tag: inbounds[0].Tag, Port: inbounds[0].Port, Protocol: model.VLESS},
						{Id: 42, Tag: inbounds[1].Tag, Port: inbounds[1].Port, Protocol: model.VLESS},
					}
				case strings.HasPrefix(r.URL.Path, "/panel/api/inbounds/update/"):
					pushes.Add(1)
				case r.URL.Path == "/panel/api/clients/get":
					binds.Add(1)
					if reply = tc.refuse(w); reply == nil {
						return
					}
				default:
					t.Errorf("unexpected node request %s %s", r.Method, r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			t.Cleanup(peer.Close)
			addr := peer.Listener.Addr().(*net.TCPAddr)
			if err := db.Model(node).Updates(map[string]any{
				"scheme": "http", "address": addr.IP.String(), "port": addr.Port, "base_path": "/", "api_token": "fixture",
				"allow_private_address": true, "config_dirty": true, "config_dirty_at": 1,
			}).Error; err != nil {
				t.Fatal(err)
			}
			ticket := model.NodePendingClientDelete{
				NodeId: node.Id, Email: "gone@fixture", Generation: "queued", QueuedAt: time.Now().UnixMilli(), Identity: strings.Repeat("a", 64),
			}
			if err := db.Create(&ticket).Error; err != nil {
				t.Fatal(err)
			}
			mgr := runtime.NewManager(runtime.LocalDeps{})
			reconcile := func() (bool, error) {
				t.Helper()
				var sampled model.Node
				if err := db.Take(&sampled, node.Id).Error; err != nil {
					t.Fatal(err)
				}
				cleared, _, err := (&InboundService{}).ReconcileScheduledNode(t.Context(), mgr, &sampled, &NodeConfigFence{})
				return cleared, err
			}

			cleared, err := reconcile()
			if pushes.Load() != 2 {
				t.Fatalf("inbounds pushed = %d, want 2: the refused deletion stopped the sync (%v)", pushes.Load(), err)
			}
			if cleared != tc.wantCleared {
				t.Fatalf("node cleared = %t, want %t (%v)", cleared, tc.wantCleared, err)
			}
			if tc.wantFailure == "" && err != nil || tc.wantFailure != "" && (err == nil || !strings.Contains(err.Error(), tc.wantFailure)) {
				t.Fatalf("reconcile error = %v, want %q", err, tc.wantFailure)
			}
			var kept model.NodePendingClientDelete
			if err := sameNodeClientDelete(db, ticket).Take(&kept).Error; err != nil || kept.RecoveryState != tc.wantState {
				t.Fatalf("queued deletion = %+v (%v), want state %q", kept, err, tc.wantState)
			}
			var current model.Node
			if err := db.Take(&current, node.Id).Error; err != nil || current.ConfigDirty == tc.wantCleared {
				t.Fatalf("node pending = %t (%v), want %t", current.ConfigDirty, err, !tc.wantCleared)
			}
			if !tc.wantCleared {
				return
			}

			// The next sync comes before the set-aside deletion's probe is due.
			if err := db.Model(&model.Node{}).Where("id = ?", node.Id).
				Updates(map[string]any{"config_dirty": true, "config_dirty_at": 2}).Error; err != nil {
				t.Fatal(err)
			}
			if cleared, err := reconcile(); !cleared || err != nil || binds.Load() != 1 {
				t.Fatalf("second sync: cleared=%t err=%v node asked %d times, want cleared after 1", cleared, err, binds.Load())
			}
		})
	}
}

// boundDeletePeer is a node that holds one client under the identity it was given.
type boundDeletePeer struct {
	*httptest.Server
	mu      sync.Mutex
	asked   []string
	deletes int
}

func newBoundDeletePeer(t *testing.T, held string, tags ...string) *boundDeletePeer {
	t.Helper()
	peer := &boundDeletePeer{}
	peer.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapBoundClientDelete)
		reply := map[string]any{"success": true}
		peer.mu.Lock()
		defer peer.mu.Unlock()
		switch {
		case r.URL.Path == "/panel/api/inbounds/catalog" || r.URL.Path == "/panel/api/inbounds/list":
			rows := make([]map[string]any, 0, len(tags))
			for i, tag := range tags {
				rows = append(rows, map[string]any{"id": i + 1, "tag": tag})
			}
			reply["obj"] = rows
		case r.URL.Path == "/panel/api/clients/get":
			identity := r.URL.Query().Get("deleteBinding")
			peer.asked = append(peer.asked, identity)
			if identity == held {
				reply["obj"] = map[string]any{"deleteRecordId": 7, "deleteVersion": strings.Repeat("b", 64)}
			} else {
				reply["success"] = false
				reply["obj"] = map[string]string{"deleteBindingState": "receiver_identity_mismatch"}
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/panel/api/clients/del":
			peer.deletes++
			reply["obj"] = map[string]string{"deleteOutcome": "applied"}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(peer.Close)
	return peer
}

func (p *boundDeletePeer) seen() ([]string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked), p.deletes
}

// The record keeps the earliest created_at of every node, so a node that was given
// a later stamp refused the deletion: its own record did not match the record's identity.
func TestNodeDeleteBindsTheIdentityTheNodeInboundRowHolds(t *testing.T) {
	const (
		email       = "stamped-delete@example.test"
		subID       = "sub-stamped-delete"
		recordStamp = int64(1750000000000)
		firstStamp  = int64(1750000000031)
		secondStamp = int64(1750000000048)
	)
	identity := func(stamp int64) string {
		return (&model.ClientRecord{Email: email, SubID: subID, CreatedAt: stamp}).ClientDeleteIdentity()
	}
	for _, tc := range []struct {
		name      string
		stamps    []int64
		held      int64
		bulk      bool
		wantAsks  []string
		wantState string
	}{
		{
			name: "one inbound", stamps: []int64{secondStamp}, held: secondStamp,
			wantAsks: []string{identity(recordStamp), identity(secondStamp)},
		},
		{
			name: "the node holds a client the master never stamped", stamps: []int64{recordStamp, secondStamp}, held: firstStamp,
			wantAsks: []string{identity(recordStamp), identity(secondStamp)}, wantState: "receiver_identity_mismatch",
		},
		{
			name: "one inbound, deleted in bulk", stamps: []int64{secondStamp}, held: secondStamp, bulk: true,
			wantAsks: []string{identity(recordStamp), identity(secondStamp)},
		},
		{
			name: "the node keeps the stamp of the inbound detached first", stamps: []int64{firstStamp, secondStamp}, held: firstStamp,
			wantAsks: []string{identity(recordStamp), identity(firstStamp)},
		},
		{
			name: "the inbound detached last holds an entry without a stamp", stamps: []int64{firstStamp, 0}, held: firstStamp,
			wantAsks: []string{identity(recordStamp), identity(firstStamp)},
		},
		{
			name: "the node keeps the stamp of the inbound detached first, deleted in bulk", stamps: []int64{firstStamp, secondStamp}, held: firstStamp, bulk: true,
			wantAsks: []string{identity(recordStamp), identity(firstStamp)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			mgr := useTestRuntimeManager(t)
			db := database.GetDB()
			tags := []string{"in-46101", "in-46102"}[:len(tc.stamps)]
			peer := newBoundDeletePeer(t, identity(tc.held), tags...)
			node := reconcileTestNode(t, peer.Server, "stamped-delete", "all", nil)
			mgr.SetRuntimeOverride(node.Id, runtime.NewRemote(node, nil))
			inbounds := make([]*model.Inbound, len(tc.stamps))
			for i, stamp := range tc.stamps {
				inbounds[i] = nodeInbound(t, node.Id, 46101+i, []model.Client{{
					Email: email, ID: "11111111-1111-4111-8111-111111111111", SubID: subID, CreatedAt: stamp, Enable: true,
				}})
			}
			// Another node's inbound was stamped first; the record took that stamp.
			if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("created_at", recordStamp).Error; err != nil {
				t.Fatal(err)
			}
			record := lookupClientRecord(t, email)

			// Hold the last inbound back, so it is the one whose commit queues the binding deletion.
			last := lockInbound(inbounds[len(inbounds)-1].Id)
			done := make(chan error, 1)
			go func() {
				if tc.bulk {
					_, _, err := (&ClientService{}).BulkDelete(&InboundService{}, []string{email}, false)
					done <- err
					return
				}
				_, err := (&ClientService{}).Delete(&InboundService{}, record.Id, false)
				done <- err
			}()
			deadline := time.Now().Add(5 * time.Second)
			for len(inbounds) > 1 {
				var links int64
				if err := db.Model(&model.ClientInbound{}).Where("client_id = ?", record.Id).Count(&links).Error; err != nil {
					t.Fatal(err)
				}
				if links == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the first inbound was not detached while the last one was held")
				}
				time.Sleep(5 * time.Millisecond)
			}
			last.Unlock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}

			wantDeletes := 1
			if tc.wantState != "" {
				wantDeletes = 0
			}
			asked, deletes := peer.seen()
			if !slices.Equal(asked, tc.wantAsks) || deletes != wantDeletes {
				t.Fatalf("node was asked %d identities and deleted %d times, want %d and %d\nasked: %v\nwant:  %v",
					len(asked), deletes, len(tc.wantAsks), wantDeletes, asked, tc.wantAsks)
			}
			var queued model.NodePendingClientDelete
			err := db.Where("node_id = ? AND email = ?", node.Id, email).Take(&queued).Error
			if tc.wantState == "" && !errors.Is(err, gorm.ErrRecordNotFound) || tc.wantState != "" && queued.RecoveryState != tc.wantState {
				t.Fatalf("queued deletion = %+v (%v), want state %q", queued, err, tc.wantState)
			}
		})
	}
}

// The probe waits for the node's turn; the node can be pointed at another server meanwhile.
func TestScheduledClientDeleteDeliveryRefusesAPeerEnrolledSince(t *testing.T) {
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	peer := newBoundDeletePeer(t, "")
	node := reconcileTestNode(t, peer.Server, "re-enrolled", "all", nil)
	previous := *node
	previous.ApiToken = "token-before-the-edit"
	ticket := model.NodePendingClientDelete{
		NodeId: node.Id, Email: "re-enrolled@example.test", Generation: "queued", QueuedAt: time.Now().UnixMilli(), Identity: strings.Repeat("a", 64),
	}
	if err := database.GetDB().Create(&ticket).Error; err != nil {
		t.Fatal(err)
	}
	err := (&InboundService{}).DeliverScheduledNodeClientDeletes(t.Context(), runtime.NewRemote(&previous, nil), node.Id)
	if asked, _ := peer.seen(); !errors.Is(err, errDeliveredFingerprintStale) || len(asked) != 0 {
		t.Fatalf("delivery through a stale enrollment: err=%v, node asked %d times", err, len(asked))
	}
}

// The job asks on every tick for every node: the table is read once per database, and
// a restore swaps the database, where the node ids of the old one mean nothing.
func TestClientDeleteProbeTimesAreReadOncePerDatabase(t *testing.T) {
	setupClientNodeOrderDB(t)
	const nodeID = 7
	nodeClientDeleteProbes.publish(database.ConnectionGeneration(), nodeID, 1, time.Now().Add(-time.Minute))
	if !NodeHasDueClientDeletes(nodeID, time.Now()) {
		t.Fatal("a published queue was not reported due")
	}
	if queries := countTableQueries(t, "node_pending_client_deletes", func() { NodeHasDueClientDeletes(nodeID, time.Now()) }); queries != 0 {
		t.Fatalf("a tick on an already read table cost %d queries, want 0", queries)
	}
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "restored.db"))
	if NodeHasDueClientDeletes(nodeID, time.Now()) {
		t.Fatal("a probe time survived the database it was read from")
	}
}
