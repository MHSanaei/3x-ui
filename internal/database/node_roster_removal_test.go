package database

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func rosterRemovals(t *testing.T) []model.NodeRosterRemoval {
	t.Helper()
	var rows []model.NodeRosterRemoval
	if err := db.Order("inbound_id, email").Find(&rows).Error; err != nil {
		t.Fatalf("load removals: %v", err)
	}
	return rows
}

// A push acknowledges every row up to its mark, so a later removal must never reuse an id.
func TestRecordRosterRemovalsAlwaysNumbersAboveEarlierRows(t *testing.T) {
	if err := InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })

	if err := RecordRosterRemovalsTx(db, 7, []RemovedClient{{Email: " a "}, {}, {Email: "a"}}); err != nil {
		t.Fatalf("record: %v", err)
	}
	first := rosterRemovals(t)
	if len(first) != 1 || first[0].Email != "a" {
		t.Fatalf("rows = %+v, want one for a", first)
	}
	if err := RecordRosterRemovalsTx(db, 7, []RemovedClient{{Email: "a"}}); err != nil {
		t.Fatalf("record again: %v", err)
	}
	second := rosterRemovals(t)
	if len(second) != 1 || second[0].Id <= first[0].Id {
		t.Fatalf("rows = %+v, want one numbered above %d", second, first[0].Id)
	}
}

func TestInboundMoveForgetsRosterRemovals(t *testing.T) {
	if err := InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	for _, id := range []int{7, 8} {
		if err := RecordRosterRemovalsTx(db, id, []RemovedClient{{Email: "a"}}); err != nil {
			t.Fatalf("record: %v", err)
		}
	}

	if err := RecordInboundMoveReplicaChangeTx(db, 7, 1, 2); err != nil {
		t.Fatalf("move: %v", err)
	}

	if rows := rosterRemovals(t); len(rows) != 1 || rows[0].InboundId != 8 {
		t.Fatalf("rows = %+v, want only inbound 8's", rows)
	}
}

func TestRosterRemovalsMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x-ui.db")
	if err := InitDB(path); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })

	dirty := &model.Node{Name: "dirty", Address: "a", Port: 1, ApiToken: "t", ConfigDirty: true}
	clean := &model.Node{Name: "clean", Address: "b", Port: 1, ApiToken: "t"}
	for _, n := range []*model.Node{dirty, clean} {
		if err := db.Create(n).Error; err != nil {
			t.Fatalf("create node: %v", err)
		}
	}
	onDirty := &model.Inbound{Tag: "d", Port: 1, NodeID: &dirty.Id}
	onClean := &model.Inbound{Tag: "c", Port: 2, NodeID: &clean.Id}
	local := &model.Inbound{Tag: "l", Port: 3}
	for _, ib := range []*model.Inbound{onDirty, onClean, local} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatalf("create inbound: %v", err)
		}
	}
	if err := db.Migrator().DropTable(&model.NodeRosterRemoval{}); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	reopen := func() {
		t.Helper()
		if err := CloseDB(); err != nil {
			t.Fatalf("CloseDB: %v", err)
		}
		if err := InitDB(path); err != nil {
			t.Fatalf("reopen: %v", err)
		}
	}
	sentinelInbounds := func() []int {
		t.Helper()
		ids := []int{}
		for _, row := range rosterRemovals(t) {
			if row.Email != "" {
				t.Fatalf("unexpected row %+v", row)
			}
			ids = append(ids, row.InboundId)
		}
		return ids
	}

	reopen()
	if got := sentinelInbounds(); !reflect.DeepEqual(got, []int{onDirty.Id}) {
		t.Fatalf("sentinels = %v, want only the dirty node's inbound %d", got, onDirty.Id)
	}

	if err := db.Where("1 = 1").Delete(&model.NodeRosterRemoval{}).Error; err != nil {
		t.Fatalf("clear: %v", err)
	}
	longAgo := time.Now().AddDate(-1, 0, 0).UnixMilli()
	if err := db.Create([]model.NodeRosterRemoval{
		{InboundId: 999, Email: "orphan"},
		{InboundId: onClean.Id, Email: "outdated", SettledAt: longAgo},
		{InboundId: onClean.Id, Email: "taken", SettledAt: time.Now().UnixMilli()},
		{InboundId: onClean.Id, Email: "waiting"},
	}).Error; err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	if err := db.Create([]model.NodePendingInboundDelete{
		{NodeId: 1, RemoteId: 4, Tag: "outdated", SettledAt: longAgo},
		{NodeId: 1, RemoteId: 5, Tag: "taken", SettledAt: time.Now().UnixMilli()},
		{NodeId: 1, RemoteId: 6, Tag: "waiting"},
	}).Error; err != nil {
		t.Fatalf("seed deleted inbounds: %v", err)
	}
	reopen()
	var deleted []string
	if err := db.Model(&model.NodePendingInboundDelete{}).Where("tag <> ''").Order("remote_id").Pluck("tag", &deleted).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deleted, []string{"taken", "waiting"}) {
		t.Errorf("deleted inbounds after a second start = %q, want what is waiting and what a restored node may need", deleted)
	}
	var kept []string
	for _, row := range rosterRemovals(t) {
		kept = append(kept, row.Email)
	}
	if !reflect.DeepEqual(kept, []string{"taken", "waiting"}) {
		t.Fatalf("rows after a second start = %q, want what is waiting and what a restored node may need", kept)
	}
}
