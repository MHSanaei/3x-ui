package database

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestMigrateInboundNodeDeliveredFpColumnAndReadOnly(t *testing.T) {
	for _, dialect := range []string{DialectSQLite, DialectPostgres} {
		t.Run(dialect, func(t *testing.T) {
			conn, reopen := snapshotRevisionDDLDB(t, dialect)

			// Drop the column from the migrated table to simulate upgrading from v3.13.0.
			if err := dropSnapshotRevisionTriggers(conn); err != nil {
				t.Fatal(err)
			}
			if conn.Migrator().HasColumn(&model.Inbound{}, "node_delivered_fp") {
				if err := conn.Migrator().DropColumn(&model.Inbound{}, "node_delivered_fp"); err != nil {
					t.Fatal(err)
				}
			}
			row := model.Inbound{UserId: 1, Tag: "upgrade-row", Protocol: model.VLESS, Port: 18443, Settings: `{"clients":[]}`}
			if err := conn.Omit("NodeDeliveredFp").Create(&row).Error; err != nil {
				t.Fatal(err)
			}

			if err := migrateInboundNodeDeliveredFpColumn(conn); err != nil {
				t.Fatalf("migrateInboundNodeDeliveredFpColumn: %v", err)
			}
			if err := migrateSnapshotRevisions(conn); err != nil {
				t.Fatalf("reinstall snapshot revisions: %v", err)
			}

			var nullCount int64
			if err := conn.Raw("SELECT count(*) FROM inbounds WHERE node_delivered_fp IS NULL").Scan(&nullCount).Error; err != nil {
				t.Fatal(err)
			}
			if nullCount != 0 {
				t.Fatalf("upgraded rows contain %d NULL node_delivered_fp values", nullCount)
			}
			var upgraded model.Inbound
			if err := conn.First(&upgraded, row.Id).Error; err != nil {
				t.Fatal(err)
			}
			if upgraded.NodeDeliveredFp != "" {
				t.Fatalf("upgraded row fabricated baseline %q, want empty", upgraded.NodeDeliveredFp)
			}

			// Explicit scoped SQL writes the baseline; normal Save must preserve it.
			wantFP := strings.Repeat("b", 64)
			if err := conn.Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE id = ?", wantFP, row.Id).Error; err != nil {
				t.Fatal(err)
			}
			stale := upgraded
			stale.NodeDeliveredFp = ""
			stale.Remark = "edited-via-save"
			if err := conn.Save(&stale).Error; err != nil {
				t.Fatalf("Save stale inbound: %v", err)
			}

			reopened := reopen()
			if err := migrateInboundNodeDeliveredFpColumn(reopened); err != nil {
				t.Fatalf("idempotent reopen migration: %v", err)
			}
			var after model.Inbound
			if err := reopened.First(&after, row.Id).Error; err != nil {
				t.Fatal(err)
			}
			if after.Remark != "edited-via-save" {
				t.Fatalf("remark = %q, want edited-via-save", after.Remark)
			}
			if after.NodeDeliveredFp != wantFP {
				t.Fatalf("normal Save overwrote node_delivered_fp: got %q want %q", after.NodeDeliveredFp, wantFP)
			}
		})
	}
}

func TestMigrateNodePendingClientDeleteFallbackIdentityColumn(t *testing.T) {
	for _, dialect := range []string{DialectSQLite, DialectPostgres} {
		t.Run(dialect, func(t *testing.T) {
			conn, reopen := snapshotRevisionDDLDB(t, dialect)
			if err := conn.AutoMigrate(&model.NodePendingClientDelete{}); err != nil {
				t.Fatal(err)
			}
			if conn.Migrator().HasColumn(&model.NodePendingClientDelete{}, "fallback_identity") {
				if err := conn.Migrator().DropColumn(&model.NodePendingClientDelete{}, "fallback_identity"); err != nil {
					t.Fatal(err)
				}
			}
			row := model.NodePendingClientDelete{
				NodeId: 1, Email: "upgrade-delete@x", ClientId: 7, Generation: "gen-1",
				Identity: strings.Repeat("a", 64), QueuedAt: 1750000000000,
			}
			if err := conn.Omit("FallbackIdentity").Create(&row).Error; err != nil {
				t.Fatal(err)
			}
			if err := migrateNodePendingClientDeleteFallbackIdentityColumn(conn); err != nil {
				t.Fatalf("migrateNodePendingClientDeleteFallbackIdentityColumn: %v", err)
			}
			var nullCount int64
			if err := conn.Raw("SELECT count(*) FROM node_pending_client_deletes WHERE fallback_identity IS NULL").Scan(&nullCount).Error; err != nil {
				t.Fatal(err)
			}
			if nullCount != 0 {
				t.Fatalf("upgraded rows contain %d NULL fallback_identity values", nullCount)
			}
			reopened := reopen()
			if err := migrateNodePendingClientDeleteFallbackIdentityColumn(reopened); err != nil {
				t.Fatalf("idempotent reopen migration: %v", err)
			}
			var got model.NodePendingClientDelete
			if err := reopened.Where("node_id = ? AND email = ?", 1, "upgrade-delete@x").Take(&got).Error; err != nil {
				t.Fatal(err)
			}
			if got.FallbackIdentity != "" || got.Identity != row.Identity {
				t.Fatalf("upgraded row = %+v, want empty fallback and preserved identity", got)
			}
		})
	}
}
