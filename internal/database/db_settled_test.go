package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Locks the #5665 guard: models without an auto-increment id sequence (composite,
// text, or fixed primary keys) must never receive sequence-resync SQL.
func TestTableWithIdColumn_SkipsCompositeKeyModels(t *testing.T) {
	if err := InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })

	for _, mdl := range []any{
		&model.ClientInbound{},
		&model.HostGroupClientGroup{},
		&model.HostTombstone{},
		&model.NodePendingClientDelete{},
		&model.NodeClientReplica{},
		&model.NodePendingReplicaRetirement{},
		&model.NodePendingDepletion{},
		&model.TuicTrafficReceipt{},
		&model.XrayTrafficReceipt{},
	} {
		if table, ok := tableWithIdColumn(db, mdl); ok {
			t.Errorf("%T (table %q) has no serial id column but was not skipped", mdl, table)
		}
	}
	for _, tc := range []struct {
		mdl  any
		want string
	}{
		{&model.Inbound{}, "inbounds"},
		{&model.ClientRecord{}, "clients"},
		{&model.ClientTrafficWindow{}, "client_traffic_windows"},
	} {
		table, ok := tableWithIdColumn(db, tc.mdl)
		if !ok {
			t.Fatalf("%T has a serial id column but was reported as skippable", tc.mdl)
		}
		if table != tc.want {
			t.Errorf("%T table = %q, want %q", tc.mdl, table, tc.want)
		}
	}
}

// Exercises the #5665 AutoMigrate skip on SQLite (the check is dialect-agnostic):
// settled after InitDB, not settled with a missing column or table.
func TestPostgresModelSettled_TracksSchemaPresence(t *testing.T) {
	if err := InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })

	for _, mdl := range []any{&model.ClientRecord{}, &model.ClientGroup{}, &model.ClientInbound{}} {
		if !postgresModelSettled(mdl) {
			t.Errorf("%T not settled right after InitDB", mdl)
		}
	}

	if err := db.Migrator().DropColumn(&model.ClientGroup{}, "reset_up"); err != nil {
		t.Fatalf("drop column: %v", err)
	}
	if postgresModelSettled(&model.ClientGroup{}) {
		t.Error("ClientGroup settled despite missing reset_up column")
	}

	if err := db.Migrator().DropTable(&model.ClientGroup{}); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if postgresModelSettled(&model.ClientGroup{}) {
		t.Error("ClientGroup settled despite missing table")
	}
}
