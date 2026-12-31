package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func TestMigrateNodeRenewalColumns(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("node_renewal_columns_migration")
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
	const email = "legacy-renewal@x"
	for _, stmt := range []string{
		"ALTER TABLE node_client_traffics DROP COLUMN reset_count",
		"ALTER TABLE node_pending_resets DROP COLUMN after_renewal",
		"ALTER TABLE node_pending_resets DROP COLUMN on_schedule",
		"ALTER TABLE node_pending_resets DROP COLUMN missed",
		"ALTER TABLE node_pending_inbound_resets DROP COLUMN missed",
		"ALTER TABLE node_pending_resets DROP COLUMN node_seen",
		"ALTER TABLE node_pending_resets DROP COLUMN node_up",
		"ALTER TABLE node_pending_resets DROP COLUMN node_down",
		"ALTER TABLE node_pending_resets DROP COLUMN node_reset_count",
		"ALTER TABLE node_client_traffics DROP COLUMN counter_epoch",
		"ALTER TABLE node_pending_resets DROP COLUMN node_counter_epoch",
		"ALTER TABLE client_traffics DROP COLUMN counter_epoch",
		"INSERT INTO client_traffics (inbound_id, email, enable, up) VALUES (1, '" + email + "', true, 30)",
		"INSERT INTO inbounds (user_id, tag, port, protocol, counter_epoch) VALUES (1, 'copied-from-an-old-file', 45001, 'vless', 0)",
		"INSERT INTO node_client_traffics (node_id, email, up, down) VALUES (7, '" + email + "', 30, 50)",
		"INSERT INTO node_pending_resets (node_id, email, queued_at) VALUES (7, '" + email + "', 90)",
		"INSERT INTO node_pending_inbound_resets (inbound_id, node_id, queued_at) VALUES (7, 7, 90)",
	} {
		if err := tx.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := migrateNodeCounterColumns(tx); err != nil {
		t.Fatal(err)
	}
	// A reset that was owed before the upgrade is owed whatever the node does.
	var owed int64
	if err := tx.Model(&model.NodePendingReset{}).Where("email = ? AND queued_at = 90 AND after_renewal = ? AND on_schedule = ? AND missed = ? AND node_seen = ?", email, false, false, false, false).Count(&owed).Error; err != nil || owed != 1 {
		t.Fatalf("legacy resets that are still owed = %d, err %v; want 1", owed, err)
	}
	if err := tx.Model(&model.NodePendingInboundReset{}).Where("inbound_id = 7 AND queued_at = 90 AND missed = ?", false).Count(&owed).Error; err != nil || owed != 1 {
		t.Fatalf("legacy inbound resets that are still owed = %d, err %v; want 1", owed, err)
	}
	var baselines int64
	if err := tx.Model(&model.NodeClientTraffic{}).Where("email = ? AND up = 30 AND down = 50 AND reset_count = 0", email).Count(&baselines).Error; err != nil || baselines != 1 {
		t.Fatalf("legacy baselines without a renewal = %d, err %v; want 1", baselines, err)
	}

	// A 0 would tell the managing panel that this one is too old to say when its counters begin again.
	for table, where := range map[string]string{"client_traffics": "email = '" + email + "'", "inbounds": "tag = 'copied-from-an-old-file'"} {
		var epoch int64
		if err := tx.Table(table).Where(where).Select("counter_epoch").Scan(&epoch).Error; err != nil || epoch != 1 {
			t.Fatalf("%s: counter epoch after the upgrade = %d (%v), want 1", table, epoch, err)
		}
	}

	if err := tx.Model(&model.NodePendingReset{}).Where("email = ?", email).Update("after_renewal", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateNodeCounterColumns(tx); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	if err := tx.Model(&model.NodePendingReset{}).Where("email = ? AND after_renewal = ?", email, true).Count(&owed).Error; err != nil || owed != 1 {
		t.Fatalf("repeat migration kept %d resets owed after a renewal, err %v; want 1", owed, err)
	}
}
