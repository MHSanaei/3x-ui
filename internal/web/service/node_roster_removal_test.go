package service

import (
	"context"
	"net/url"
	"reflect"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func recordedRemovals(t *testing.T, inboundID int) []string {
	t.Helper()
	emails := []string{}
	if err := database.GetDB().Model(&model.NodeRosterRemoval{}).Where("inbound_id = ? AND settled_at = 0", inboundID).
		Order("email").Pluck("email", &emails).Error; err != nil {
		t.Fatalf("recorded removals: %v", err)
	}
	return emails
}

func wantRemovals(t *testing.T, inboundID int, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := recordedRemovals(t, inboundID); !reflect.DeepEqual(got, want) {
		t.Fatalf("recorded removals = %q, want %q", got, want)
	}
}

// setupRosterMaster is a master with one node inbound holding keep@x and gone@x.
func setupRosterMaster(t *testing.T) (*fakeNodeHTTP, *model.Inbound) {
	t.Helper()
	setupConflictDB(t)
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }})
	mgr.SetLocalRuntimeOverride(&fakeNodeRuntime{})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })
	f := newFakeNodeHTTP(t)
	ib := realNodeInbound(t, f, 42101, []model.Client{
		{ID: "11111111-1111-4111-8111-111111111111", Email: "keep@x", SubID: "keep", Enable: true},
		{ID: "22222222-2222-4222-8222-222222222222", Email: "gone@x", SubID: "gone", Enable: true},
	})
	return f, ib
}

func rosterRecord(t *testing.T, email string) model.ClientRecord {
	t.Helper()
	var rec model.ClientRecord
	if err := database.GetDB().Where("email = ?", email).Take(&rec).Error; err != nil {
		t.Fatalf("record %s: %v", email, err)
	}
	return rec
}

func TestRemovingANodeClientRecordsIt(t *testing.T) {
	cases := map[string]func(*testing.T, *ClientService, *InboundService, *model.Inbound) error{
		"detach": func(t *testing.T, c *ClientService, i *InboundService, ib *model.Inbound) error {
			_, err := c.Detach(i, rosterRecord(t, "gone@x").Id, []int{ib.Id})
			return err
		},
		"bulk detach": func(t *testing.T, c *ClientService, i *InboundService, ib *model.Inbound) error {
			_, _, err := c.BulkDetach(i, []string{"gone@x"}, []int{ib.Id})
			return err
		},
		"delete": func(t *testing.T, c *ClientService, i *InboundService, ib *model.Inbound) error {
			_, err := c.DeleteByEmail(i, "gone@x", false)
			return err
		},
		"rename": func(t *testing.T, c *ClientService, i *InboundService, ib *model.Inbound) error {
			rec := rosterRecord(t, "gone@x")
			updated := rec.ToClient()
			updated.Email = "renamed@x"
			_, err := c.Update(i, rec.Id, *updated, rec.LimitHwid)
			return err
		},
		"rename by an edit of another inbound": func(t *testing.T, c *ClientService, i *InboundService, _ *model.Inbound) error {
			other := mkInbound(t, 42103, model.VLESS, `{"decryption":"none","clients":[]}`)
			if _, err := c.AttachByEmail(i, "gone@x", []int{other.Id}); err != nil {
				return err
			}
			_, err := c.UpdateByEmailJSON(i, "gone@x", []byte(`{"email":"renamed@x"}`), other.Id)
			return err
		},
	}
	for name, remove := range cases {
		t.Run(name, func(t *testing.T) {
			_, ib := setupRosterMaster(t)
			t.Cleanup(func() { withdrawClientTombstones("gone@x") })
			if err := remove(t, &ClientService{}, &InboundService{}, ib); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			wantRemovals(t, ib.Id, "gone@x")
		})
	}
}

func TestReattachingAClientForgetsItsRemoval(t *testing.T) {
	_, ib := setupRosterMaster(t)
	clients, inbounds := &ClientService{}, &InboundService{}
	rec := rosterRecord(t, "gone@x")
	other := nodeInbound(t, *ib.NodeID, 42102, []model.Client{*rec.ToClient()})

	if _, err := clients.Detach(inbounds, rec.Id, []int{ib.Id}); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	wantRemovals(t, ib.Id, "gone@x")
	if _, err := clients.Attach(inbounds, rec.Id, []int{ib.Id}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	wantRemovals(t, ib.Id)
	wantRemovals(t, other.Id)
}

func TestRenamingAClientBackForgetsItsRemoval(t *testing.T) {
	_, ib := setupRosterMaster(t)
	clients, inbounds := &ClientService{}, &InboundService{}
	rename := func(from, to string) {
		t.Helper()
		rec := rosterRecord(t, from)
		updated := rec.ToClient()
		updated.Email = to
		if _, err := clients.Update(inbounds, rec.Id, *updated, rec.LimitHwid); err != nil {
			t.Fatalf("rename %s to %s: %v", from, to, err)
		}
	}
	rename("gone@x", "renamed@x")
	rename("renamed@x", "gone@x")
	wantRemovals(t, ib.Id, "renamed@x")
}

func reconcileRosterNode(t *testing.T, ib *model.Inbound) {
	t.Helper()
	node := &model.Node{}
	if err := database.GetDB().First(node, *ib.NodeID).Error; err != nil {
		t.Fatalf("load node: %v", err)
	}
	if err := (&InboundService{}).ReconcileNode(context.Background(), runtime.NewRemote(node, nil), node); err != nil {
		t.Fatalf("ReconcileNode: %v", err)
	}
}

func lastUpdate(t *testing.T, f *fakeNodeHTTP) url.Values {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.updates) == 0 {
		t.Fatal("no inbound update reached the node")
	}
	return f.updates[len(f.updates)-1]
}

func wantScope(t *testing.T, form url.Values, removed ...string) {
	t.Helper()
	got := slices.Clone(form["removedClients"])
	slices.Sort(got)
	if form.Get("rosterScoped") != "true" || !reflect.DeepEqual(got, removed) {
		t.Fatalf("pushed scope = %q removed %q, want scoped removal of %q", form.Get("rosterScoped"), got, removed)
	}
}

func detachGone(t *testing.T, ib *model.Inbound) {
	t.Helper()
	if _, err := (&ClientService{}).Detach(&InboundService{}, rosterRecord(t, "gone@x").Id, []int{ib.Id}); err != nil {
		t.Fatalf("Detach: %v", err)
	}
}

func TestReconcilePushSendsRemovalsAndAcknowledgesThem(t *testing.T) {
	f, ib := setupRosterMaster(t)
	detachGone(t, ib)

	reconcileRosterNode(t, ib)

	wantScope(t, lastUpdate(t, f), "gone@x")
	wantRemovals(t, ib.Id)
}

// The node of the backup serves the client again, and keeps one it made itself unless the push names it.
func TestRestoredNodeIsToldOfTheRemovalsItHadTaken(t *testing.T) {
	f, ib := setupRosterMaster(t)
	detachGone(t, ib)
	reconcileRosterNode(t, ib)
	wantRemovals(t, ib.Id)
	if err := database.GetDB().Model(&model.Node{}).Where("id = ?", *ib.NodeID).Update("config_sequence", 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&NodeService{}).NoteConfigMark(t.Context(), reloadNode(t, *ib.NodeID), model.ConfigMark{Sequence: 50}); err != nil {
		t.Fatal(err)
	}
	wantRemovals(t, ib.Id, "gone@x")

	reconcileRosterNode(t, ib)

	wantScope(t, lastUpdate(t, f), "gone@x")
	wantRemovals(t, ib.Id)
}

func TestRemovalRecordedDuringAPushSurvivesItsAcknowledgement(t *testing.T) {
	f, ib := setupRosterMaster(t)
	detachGone(t, ib)
	f.onUpdate = func() {
		if err := database.RecordRosterRemovalsTx(database.GetDB(), ib.Id, []database.RemovedClient{{Email: "gone@x"}, {Email: "late@x"}}); err != nil {
			t.Errorf("record during push: %v", err)
		}
	}

	reconcileRosterNode(t, ib)

	wantRemovals(t, ib.Id, "gone@x", "late@x")
}

func TestUnrecordedOlderRemovalsForceOneUnscopedPush(t *testing.T) {
	f, ib := setupRosterMaster(t)
	detachGone(t, ib)
	if err := database.GetDB().Create(&model.NodeRosterRemoval{InboundId: ib.Id}).Error; err != nil {
		t.Fatalf("seed sentinel: %v", err)
	}

	reconcileRosterNode(t, ib)

	form := lastUpdate(t, f)
	if form.Has("rosterScoped") || form.Has("removedClients") {
		t.Fatalf("push carries a scope despite unrecorded removals: %v", form)
	}
	wantRemovals(t, ib.Id)
}

func TestEnableToggleAndDepletionPushesCarryTheScope(t *testing.T) {
	t.Run("enable toggle", func(t *testing.T) {
		f, ib := setupRosterMaster(t)
		detachGone(t, ib)
		if _, err := (&InboundService{}).SetInboundEnable(ib.Id, false); err != nil {
			t.Fatalf("SetInboundEnable: %v", err)
		}
		wantScope(t, lastUpdate(t, f), "gone@x")
		wantRemovals(t, ib.Id)
	})
	t.Run("depleted client", func(t *testing.T) {
		f, ib := setupRosterMaster(t)
		detachGone(t, ib)
		db := database.GetDB()
		if err := db.Where("email = ?", "keep@x").Delete(&xray.ClientTraffic{}).Error; err != nil {
			t.Fatalf("clear usage: %v", err)
		}
		if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: "keep@x", Enable: true, Total: 10, Up: 20}).Error; err != nil {
			t.Fatalf("seed depleted usage: %v", err)
		}
		if _, _, err := (&InboundService{}).AddTraffic(nil, nil); err != nil {
			t.Fatalf("AddTraffic: %v", err)
		}
		wantScope(t, lastUpdate(t, f), "gone@x")
		wantRemovals(t, ib.Id)
	})
}

func nodeSnapshotOf(t *testing.T, ib *model.Inbound, clients []model.Client) *runtime.TrafficSnapshot {
	t.Helper()
	snapIb := *ib
	snapIb.Settings = clientsSettings(t, clients)
	return &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&snapIb}}
}

func TestSnapshotAdoptionRecordsNoRemoval(t *testing.T) {
	_, ib := setupRosterMaster(t)
	keep := rosterRecord(t, "keep@x")

	if _, err := (&InboundService{}).SetRemoteTraffic(*ib.NodeID, nodeSnapshotOf(t, ib, []model.Client{*keep.ToClient()}), false, false); err != nil {
		t.Fatalf("SetRemoteTraffic: %v", err)
	}

	if links := linkedEmails(t, ib.Id); !reflect.DeepEqual(links, []string{"keep@x"}) {
		t.Fatalf("adopted links = %v", links)
	}
	wantRemovals(t, ib.Id)
}

// A tombstoned client the node still lists is not adopted back, so only the
// node's own roster says whether its removal arrived.
func TestCleanAdoptionConfirmsOnlyRemovalsTheNodeShows(t *testing.T) {
	cases := []struct {
		name              string
		dirty, justPushed bool
		want              []string
	}{
		{name: "clean", want: []string{"gone@x"}},
		{name: "dirty", dirty: true, want: []string{"delivered@x", "gone@x"}},
		{name: "just pushed", justPushed: true, want: []string{"delivered@x", "gone@x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ib := setupRosterMaster(t)
			keep, gone := rosterRecord(t, "keep@x"), rosterRecord(t, "gone@x")
			detachGone(t, ib)
			if err := database.RecordRosterRemovalsTx(database.GetDB(), ib.Id, []database.RemovedClient{{Email: "delivered@x"}}); err != nil {
				t.Fatalf("record: %v", err)
			}
			tombstoneClientEmail("gone@x")
			t.Cleanup(func() { withdrawClientTombstones("gone@x") })

			// The removal's own delta push reached the node, so it owes no full push.
			if err := database.GetDB().Model(&model.Node{}).Where("id = ?", *ib.NodeID).Update("config_dirty", false).Error; err != nil {
				t.Fatalf("clean node: %v", err)
			}
			snap := nodeSnapshotOf(t, ib, []model.Client{*keep.ToClient(), *gone.ToClient()})
			if _, err := (&InboundService{}).SetRemoteTraffic(*ib.NodeID, snap, tc.dirty, tc.justPushed); err != nil {
				t.Fatalf("SetRemoteTraffic: %v", err)
			}

			wantRemovals(t, ib.Id, tc.want...)
		})
	}
}

func TestDeletingAnInboundForgetsItsRemovals(t *testing.T) {
	_, ib := setupRosterMaster(t)
	detachGone(t, ib)

	if _, err := (&InboundService{}).DelInbound(ib.Id); err != nil {
		t.Fatalf("DelInbound: %v", err)
	}

	wantRemovals(t, ib.Id)
}
