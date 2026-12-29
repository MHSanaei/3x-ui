package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// A panel that was away from its node tells it later which clients it removed. A client made there under one of
// those emails in the meantime is another one, and lost its place on the inbound.
func TestLateRemovalSparesAClientMadeSince(t *testing.T) {
	const ago = int64(time.Hour / time.Millisecond)
	now := time.Now().UnixMilli()
	removedAt := now - ago
	for _, tc := range []struct {
		name          string
		made          int64
		stamps, agos  []int64
		wantStillHere bool
	}{
		{"made after the removal", removedAt + 60_000, []int64{removedAt - 9000}, []int64{ago}, true},
		{"the one that was removed", removedAt - 9000, []int64{removedAt - 9000}, []int64{ago}, false},
		{"the one that was removed, made by a panel whose clock is ahead", removedAt + 60_000, []int64{removedAt + 60_000}, []int64{ago}, false},
		{"the one that was removed, with a time an old build gave it here", removedAt - 7_200_000, []int64{removedAt - 9_000_000}, []int64{ago}, false},
		{"by a panel that does not know which one it was", removedAt + 60_000, []int64{0}, []int64{ago}, false},
		{"by a panel that does not say which one it was", removedAt + 60_000, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			kept := vlessEntry("kept@x", "11111111-1111-4111-8111-111111111111")
			held := vlessEntry("held@x", "22222222-2222-4222-8222-222222222222")
			held["created_at"] = tc.made
			ib := seedSharedNodeInbound(t, model.VLESS, []rosterEntry{kept, held}, map[string]string{"held@x": ""})

			push := *ib
			push.ClientStats = nil
			push.Settings = rosterSettings(t, model.VLESS, []rosterEntry{kept})
			push.RosterScoped, push.RemovedClients = true, []string{"held@x"}
			push.RemovedStamps, push.RemovedAgo = tc.stamps, tc.agos
			if _, _, err := (&InboundService{FromNodeSync: true, MasterGuid: rosterMasterA}).UpdateInbound(&push); err != nil {
				t.Fatal(err)
			}
			want := []string{"kept@x"}
			if tc.wantStillHere {
				want = []string{"held@x", "kept@x"}
			}
			if got := linkedEmails(t, ib.Id); !slices.Equal(got, want) {
				t.Fatalf("clients of the inbound = %q, want %q", got, want)
			}
			if _, listed := storedRoster(t, ib.Id)["held@x"]; listed != tc.wantStillHere {
				t.Fatalf("the settings list the client = %v, want %v", listed, tc.wantStillHere)
			}
		})
	}
}

func TestRemovalTellsTheNodeWhichClientItMeant(t *testing.T) {
	f, ib := setupRosterMaster(t)
	made := rosterRecord(t, "gone@x").CreatedAt
	detachGone(t, ib)
	if err := database.GetDB().Model(&model.NodeRosterRemoval{}).Where("email = ?", "gone@x").
		Update("removed_at", time.Now().Add(-time.Hour).UnixMilli()).Error; err != nil {
		t.Fatal(err)
	}

	reconcileRosterNode(t, ib)

	form := lastUpdate(t, f)
	wantScope(t, form, "gone@x")
	if got := form["removedStamps"]; made == 0 || !slices.Equal(got, []string{strconv.FormatInt(made, 10)}) {
		t.Fatalf("the removal names a client made at %q, want %d", got, made)
	}
	ago, err := strconv.ParseInt(form.Get("removedAgo"), 10, 64)
	if err != nil || ago < time.Hour.Milliseconds() || ago > (time.Hour+time.Minute).Milliseconds() {
		t.Fatalf("the removal is told as %d ms ago (%v), want an hour", ago, err)
	}
}

// reboundPeer is a node that refuses the binding it gave before, as the email has another holder now.
type reboundPeer struct {
	*httptest.Server
	deleted []string
}

func newReboundPeer(t *testing.T, held string, record int) *reboundPeer {
	t.Helper()
	version := strings.Repeat("c", 64)
	peer := &reboundPeer{}
	peer.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapBoundClientDelete)
		reply := map[string]any{"success": true}
		query := r.URL.Query()
		switch {
		case r.URL.Path == "/panel/api/clients/get" && query.Get("deleteBinding") == held:
			reply["obj"] = map[string]any{"deleteRecordId": record, "deleteVersion": version}
		case r.URL.Path == "/panel/api/clients/get":
			reply = map[string]any{"success": false, "obj": map[string]string{"deleteBindingState": "receiver_identity_mismatch"}}
		case r.Method == http.MethodDelete && query.Get("recordId") == strconv.Itoa(record) && query.Get("identity") == version:
			peer.deleted = append(peer.deleted, query.Get("email"))
			reply["obj"] = map[string]string{"deleteOutcome": "applied"}
		case r.Method == http.MethodDelete:
			reply = map[string]any{"success": false, "msg": "client changed while deletion was in progress"}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(peer.Close)
	return peer
}

// A deletion that was bound to one record of the node was sent again and again once another had the email, and
// the node stayed pending for good.
func TestDeletionWhoseClientWasMadeAnewIsSettled(t *testing.T) {
	const email = "anew@example.test"
	original := (&model.ClientRecord{Email: email, SubID: "sub", CreatedAt: 1000}).ClientDeleteIdentity()
	another := (&model.ClientRecord{Email: email, SubID: "sub", CreatedAt: 2000}).ClientDeleteIdentity()
	for _, tc := range []struct {
		name        string
		held        string
		bound       int
		wantDeleted []string
		wantLeft    bool
		wantState   string
		wantErr     error
	}{
		{name: "it was gone before the new one came", held: another},
		{name: "it was gone and a backup of the node brought it back", held: original, wantDeleted: []string{email}},
		{name: "it was still there, and has another number now", held: original, bound: 5, wantDeleted: []string{email}},
		{
			name: "it was still there, and is not known now", held: another, bound: 5,
			wantLeft: true, wantState: "receiver_identity_mismatch", wantErr: runtime.ErrNodeDeleteBindingMismatch,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			db := database.GetDB()
			peer := newReboundPeer(t, tc.held, 9)
			node := reconcileTestNode(t, peer.Server, "made-anew", "all", nil)
			ticket := model.NodePendingClientDelete{
				NodeId: node.Id, Email: email, Generation: "queued", QueuedAt: 1500, Identity: original, RemoteRecord: &tc.bound,
			}
			if tc.bound != 0 {
				ticket.RemoteVersion = strings.Repeat("a", 64)
			}
			if err := db.Create(&ticket).Error; err != nil {
				t.Fatal(err)
			}
			if _, _, err := applyNodeClientDelete(t.Context(), runtime.NewRemote(node, nil), ticket); !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if !slices.Equal(peer.deleted, tc.wantDeleted) {
				t.Fatalf("the node deleted %q, want %q", peer.deleted, tc.wantDeleted)
			}
			var left []model.NodePendingClientDelete
			if err := db.Find(&left).Error; err != nil {
				t.Fatal(err)
			}
			if len(left) != 0 != tc.wantLeft || tc.wantLeft && left[0].RecoveryState != tc.wantState {
				t.Fatalf("still queued: %+v, want queued = %v in state %q", left, tc.wantLeft, tc.wantState)
			}
		})
	}
}
