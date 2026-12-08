package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func TestMigrateNodeClientTrafficDippedWhileFrozenColumn(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("node_frozen_dip_migration")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	initMigrateDB(t)
	tx := GetDB().Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	t.Cleanup(func() { tx.Rollback() })

	// Recreate the previous schema in this transaction on SQLite or PostgreSQL.
	if err := tx.Exec("ALTER TABLE node_client_traffics DROP COLUMN dipped_while_frozen").Error; err != nil {
		t.Fatal(err)
	}
	const email = "legacy-baseline@x"
	if err := tx.Exec("INSERT INTO node_client_traffics (node_id, email, up, down) VALUES (7, ?, 30, 50)", email).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateNodeClientTrafficDippedWhileFrozenColumn(tx); err != nil {
		t.Fatal(err)
	}
	var stored model.NodeClientTraffic
	if err := tx.Where("email = ?", email).First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.NodeId != 7 || stored.Up != 30 || stored.Down != 50 || stored.DippedWhileFrozen {
		t.Fatalf("legacy baseline after migration: node=%d up=%d down=%d dipped=%t, want 7/30/50/false",
			stored.NodeId, stored.Up, stored.Down, stored.DippedWhileFrozen)
	}
	var nulls int64
	if err := tx.Raw("SELECT COUNT(*) FROM node_client_traffics WHERE dipped_while_frozen IS NULL").Scan(&nulls).Error; err != nil {
		t.Fatal(err)
	}
	if nulls != 0 {
		t.Fatalf("migration left %d NULL dipped_while_frozen cell(s), want 0", nulls)
	}
	if err := tx.Model(&stored).Update("dipped_while_frozen", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateNodeClientTrafficDippedWhileFrozenColumn(tx); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	if err := tx.First(&stored, stored.Id).Error; err != nil || !stored.DippedWhileFrozen {
		t.Fatalf("repeat migration lost the pending dip: dipped=%t, err=%v", stored.DippedWhileFrozen, err)
	}
}
