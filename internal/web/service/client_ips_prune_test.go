package service

import (
	"encoding/json"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Rows for clients absent from the online scan are never rewritten, so the
// sweep is the only thing standing between them and indefinite retention.
func TestPruneStaleClientIpsExpiresUnobservedRows(t *testing.T) {
	setupClientIpTestDB(t)
	db := database.GetDB()

	now := time.Now().Unix()
	stale := now - clientIpStaleAfterSeconds - 300
	fresh := now - 60

	mkNode := func(entries ...model.ClientIpEntry) string {
		t.Helper()
		b, err := json.Marshal(entries)
		if err != nil {
			t.Fatalf("marshal node ips: %v", err)
		}
		return string(b)
	}

	seed := []any{
		&model.InboundClientIps{ClientEmail: "offline", Ips: marshalIps(t, model.ClientIpEntry{IP: "198.51.100.7", Timestamp: stale})},
		&model.InboundClientIps{ClientEmail: "mixed", Ips: marshalIps(t,
			model.ClientIpEntry{IP: "198.51.100.8", Timestamp: stale},
			model.ClientIpEntry{IP: "203.0.113.9", Timestamp: fresh})},
		&model.NodeClientIp{NodeGuid: "g1", Email: "node-offline", Ips: mkNode(model.ClientIpEntry{IP: "198.51.100.9", Timestamp: stale})},
		&model.NodeClientIp{NodeGuid: "g1", Email: "node-fresh", Ips: mkNode(model.ClientIpEntry{IP: "203.0.113.10", Timestamp: fresh})},
	}
	for _, row := range seed {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	if err := (&InboundService{}).PruneStaleClientIps(); err != nil {
		t.Fatalf("PruneStaleClientIps: %v", err)
	}

	if _, exists := readClientIps(t, "offline"); exists {
		t.Fatal("fully stale inbound_client_ips row must be deleted")
	}
	got, exists := readClientIps(t, "mixed")
	if !exists {
		t.Fatal("row with a fresh entry must survive")
	}
	if len(got) != 1 || got["203.0.113.9"] != fresh {
		t.Fatalf("mixed row = %v, want only 203.0.113.9@%d", got, fresh)
	}

	var nodeRows []model.NodeClientIp
	if err := db.Where("node_guid = ?", "g1").Find(&nodeRows).Error; err != nil {
		t.Fatalf("read node rows: %v", err)
	}
	if len(nodeRows) != 1 || nodeRows[0].Email != "node-fresh" {
		t.Fatalf("node rows after prune = %+v, want only node-fresh", nodeRows)
	}
	var kept []model.ClientIpEntry
	if err := json.Unmarshal([]byte(nodeRows[0].Ips), &kept); err != nil || len(kept) != 1 || kept[0].IP != "203.0.113.10" {
		t.Fatalf("node-fresh ips = %q (err %v), want 203.0.113.10 kept", nodeRows[0].Ips, err)
	}
}

// Flat IP retention must use CAS on (id, original ips) so a refresh committed between
// the snapshot read and the prune write is never erased or overwritten (#7660).
func TestPruneStaleClientIpsPreservesConcurrentRefresh(t *testing.T) {
	now := time.Now().Unix()
	cutoff := now - clientIpStaleAfterSeconds
	freshEntry := model.ClientIpEntry{IP: "192.0.2.1", Timestamp: now}
	keptEntry := model.ClientIpEntry{IP: "203.0.113.1", Timestamp: now - 5}
	staleEntry := model.ClientIpEntry{IP: "198.51.100.1", Timestamp: cutoff - 1}

	cases := []struct {
		name    string
		initial string
		setNull bool
		refresh []model.ClientIpEntry
	}{
		{
			name:    "all-expired",
			initial: marshalIps(t, staleEntry),
			refresh: []model.ClientIpEntry{freshEntry},
		},
		{
			name:    "partially-expired",
			initial: marshalIps(t, staleEntry, keptEntry),
			refresh: []model.ClientIpEntry{keptEntry, freshEntry},
		},
		{
			name:    "empty-string-legacy",
			initial: "",
			refresh: []model.ClientIpEntry{freshEntry},
		},
		{
			name:    "null-legacy",
			initial: "",
			setNull: true,
			refresh: []model.ClientIpEntry{freshEntry},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupClientIpTestDB(t)
			db := database.GetDB()

			if err := db.Create(&model.InboundClientIps{ClientEmail: "raced@x", Ips: tc.initial}).Error; err != nil {
				t.Fatal(err)
			}
			if tc.setNull {
				if err := db.Exec("UPDATE inbound_client_ips SET ips = NULL WHERE client_email = ?", "raced@x").Error; err != nil {
					t.Fatal(err)
				}
			}
			// Seed an un-raced empty/NULL row and a legacy unparseable row to verify normal sweep behavior alongside CAS.
			if err := db.Create(&model.InboundClientIps{ClientEmail: "empty-stale@x", Ips: ""}).Error; err != nil {
				t.Fatal(err)
			}
			if tc.setNull {
				if err := db.Exec("UPDATE inbound_client_ips SET ips = NULL WHERE client_email = ?", "empty-stale@x").Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Create(&model.InboundClientIps{ClientEmail: "legacy-raw@x", Ips: "198.51.100.99"}).Error; err != nil {
				t.Fatal(err)
			}

			const callback = "test:refresh_flat_during_prune"
			refreshedBlob := marshalIps(t, tc.refresh...)
			wrote := false
			if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
				if !wrote && tx.Statement != nil && tx.Statement.Table == "inbound_client_ips" {
					wrote = true
					_ = tx.AddError(db.Exec("UPDATE inbound_client_ips SET ips = ? WHERE client_email = ?", refreshedBlob, "raced@x").Error)
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })

			if err := (&InboundService{}).PruneStaleClientIps(); err != nil {
				t.Fatalf("PruneStaleClientIps: %v", err)
			}
			if !wrote {
				t.Fatal("concurrent refresh callback did not fire")
			}

			got, exists := readClientIps(t, "raced@x")
			if !exists {
				t.Fatal("concurrently refreshed flat IP row was deleted")
			}
			if len(got) != len(tc.refresh) {
				t.Fatalf("raced@x IPs = %v, want %v", got, tc.refresh)
			}
			for _, want := range tc.refresh {
				if got[want.IP] != want.Timestamp {
					t.Fatalf("raced@x[%s] = %d, want %d", want.IP, got[want.IP], want.Timestamp)
				}
			}
			if _, exists := readClientIps(t, "empty-stale@x"); exists {
				t.Fatal("un-raced empty/NULL flat IP row must be deleted")
			}
			var legacyRow model.InboundClientIps
			if err := db.Where("client_email = ?", "legacy-raw@x").First(&legacyRow).Error; err != nil || legacyRow.Ips != "198.51.100.99" {
				t.Fatalf("legacy unparseable row = %q (%v), want preserved", legacyRow.Ips, err)
			}
		})
	}
}
