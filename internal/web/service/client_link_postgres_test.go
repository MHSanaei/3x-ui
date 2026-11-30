package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// PostgreSQL before 16 rejects a FROM subquery without an alias, so the TUIC
// duplicate-UUID guard must not break client sync for every protocol there.
func TestSyncInboundClientsOnPostgres(t *testing.T) {
	db := durablePostgresDB(t)
	suffix := time.Now().UnixNano()
	inbound := durableTestInbound(nil, fmt.Sprintf("pg-sync-%d", suffix), 20000+int(suffix%20000))
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	email := fmt.Sprintf("pg-sync-%d@x", suffix)
	t.Cleanup(func() {
		_ = db.Where("email = ?", email).Delete(&xray.ClientTraffic{}).Error
		_ = db.Where("email = ?", email).Delete(&model.ClientRecord{}).Error
		_ = db.Delete(&model.Inbound{}, inbound.Id).Error
	})

	clients := []model.Client{{ID: "8a9c1b2e-1111-4c3d-9e8f-000000000001", Email: email, Enable: true, Comment: "before", LimitIP: 3}}
	svc := ClientService{}
	if err := svc.SyncInbound(nil, inbound.Id, clients); err != nil {
		t.Fatalf("SyncInbound on PostgreSQL: %v", err)
	}

	t.Run("node preserves concurrent panel comment", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		const callback = "test:concurrent_node_comment_edit"
		const latest = "saved by panel after client lookup"
		edited := false
		if err := db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Table != "clients" || edited {
				return
			}
			edited = true
			// Use a separate connection to commit the panel edit after the node loaded the row.
			result := db.WithContext(ctx).Exec("UPDATE clients SET comment = ? WHERE email = ?", latest, email)
			if result.Error != nil {
				_ = tx.AddError(result.Error)
			} else if result.RowsAffected != 1 {
				_ = tx.AddError(fmt.Errorf("panel edit touched %d client rows, want 1", result.RowsAffected))
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Callback().Update().Remove(callback); err != nil {
				t.Error(err)
			}
		})

		clients[0].Comment, clients[0].LimitIP = "stale node note", 0
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return svc.syncNodeInbound(tx, inbound.Id, clients)
		}); err != nil {
			t.Fatalf("node sync: %v", err)
		}
		var row model.ClientRecord
		if err := db.Where("email = ?", email).First(&row).Error; err != nil {
			t.Fatalf("read client after node sync: %v", err)
		}
		if row.Comment != latest || row.LimitIP != 0 {
			t.Errorf("got comment %q and limit IP %d, want concurrent panel comment %q and node limit IP 0", row.Comment, row.LimitIP, latest)
		}
	})
}

func TestSyncInboundClientWritesTimestampOncePostgres(t *testing.T) {
	testSyncInboundClientWritesTimestampOnce(t, durablePostgresDB(t))
}
