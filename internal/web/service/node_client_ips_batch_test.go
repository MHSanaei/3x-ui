package service

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestNodeClientIpRefreshBatchesWrites(t *testing.T) {
	setupClientIpTestDB(t)
	const clients = 552
	const guid = "edge"
	now := time.Now().Unix()
	report := make(map[string][]model.ClientIpEntry, clients)
	for i := range clients {
		report[fmt.Sprintf("client-%04d", i)] = []model.ClientIpEntry{
			{IP: "192.0.2.1", Timestamp: now - 10},
			{IP: "2001:db8::1", Timestamp: now - 20},
		}
	}
	svc := &InboundService{}
	if err := svc.RecordLocalClientIps(guid, report); err != nil {
		t.Fatal(err)
	}

	counts := countClientIpSQL(t, "node_client_ips")
	for _, entries := range report {
		entries[0], entries[1] = entries[1], entries[0]
	}
	if err := svc.MergeClientIpsByGuid(nil, map[string]map[string][]model.ClientIpEntry{guid: report}); err != nil {
		t.Fatal(err)
	}
	if got := counts.creates.Load(); got != 0 {
		t.Fatalf("unchanged report executed %d upserts, want none", got)
	}

	for email, entries := range report {
		if email != "client-0000" {
			entries[1].Timestamp = now
		}
	}
	report["new@x"] = slices.Clone(report["client-0001"])
	if err := svc.MergeClientIpsByGuid(nil, map[string]map[string][]model.ClientIpEntry{guid: report}); err != nil {
		t.Fatal(err)
	}
	if got := counts.creates.Load(); got != 3 || counts.affected.Load() != clients {
		t.Fatalf("refreshed report executed %d upserts for %d rows, want 3 upserts for %d", got, counts.affected.Load(), clients)
	}

	trees, err := svc.GetClientIpsByGuid()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(trees[guid]); got != len(report) {
		t.Fatalf("saved clients = %d, want %d", got, len(report))
	}
	for email, want := range report {
		got := trees[guid][email]
		if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("saved IPs for %q = %v, want %v", email, got, want)
		}
	}
}

func TestNodeClientIpBatchRetriesConcurrentChange(t *testing.T) {
	for _, change := range []string{"insert", "insert in batch", "update", "refresh before delete", "delete before refresh"} {
		t.Run(change, func(t *testing.T) {
			setupClientIpTestDB(t)
			db := database.GetDB()
			svc := &InboundService{}
			now := time.Now().Unix()
			first := model.ClientIpEntry{IP: "192.0.2.1", Timestamp: now - 10}
			winner := model.ClientIpEntry{IP: "198.51.100.1", Timestamp: now - 5}
			incoming := model.ClientIpEntry{IP: "203.0.113.1", Timestamp: now}
			if change == "refresh before delete" {
				first.Timestamp = now - clientIpStaleAfterSeconds - 20
				incoming.Timestamp = first.Timestamp
			}

			inserting := change == "insert" || change == "insert in batch"
			if !inserting {
				row := model.NodeClientIp{NodeGuid: "edge", Email: "a@x", Ips: rawClientIpBlob(t, first)}
				if err := db.Create(&row).Error; err != nil {
					t.Fatal(err)
				}
			}
			replacement := []model.ClientIpEntry{winner}
			if change == "delete before refresh" {
				replacement = nil
			}
			if change == "update" {
				replacement = []model.ClientIpEntry{first, winner}
			}
			blob := rawClientIpBlob(t, replacement...)
			const callback = "test:node_ip_competing_writer"
			wrote := false
			if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
				if wrote || tx.Statement.Table != "node_client_ips" {
					return
				}
				wrote = true
				if change == "delete before refresh" {
					tx.AddError(db.Exec("DELETE FROM node_client_ips WHERE node_guid = ? AND email = ?", "edge", "a@x").Error)
					return
				}
				if inserting {
					tx.AddError(db.Exec("INSERT INTO node_client_ips (node_guid, email, ips) VALUES (?, ?, ?)", "edge", "a@x", blob).Error)
					return
				}
				tx.AddError(db.Exec("UPDATE node_client_ips SET ips = ? WHERE node_guid = ? AND email = ?", blob, "edge", "a@x").Error)
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })

			report := map[string][]model.ClientIpEntry{"a@x": {incoming}}
			if change == "insert in batch" {
				report["z@x"] = []model.ClientIpEntry{incoming}
			}
			if err := svc.RecordLocalClientIps("edge", report); err != nil {
				t.Fatal(err)
			}
			tree, err := svc.GetClientIpsByGuid()
			if err != nil {
				t.Fatal(err)
			}
			want := replacement
			if change != "refresh before delete" {
				want = append(want, incoming)
			}
			if got := tree["edge"]["a@x"]; !wrote || !slices.Equal(got, want) {
				t.Fatalf("saved after concurrent %s = %v, want %v (writer ran: %t)", change, got, want, wrote)
			}
			if change == "insert in batch" && !slices.Equal(tree["edge"]["z@x"], report["z@x"]) {
				t.Fatalf("uncontested row = %v, want %v", tree["edge"]["z@x"], report["z@x"])
			}
		})
	}
}

func TestNodeClientIpBatchRollsBackOnLaterFailure(t *testing.T) {
	setupClientIpTestDB(t)
	db := database.GetDB()
	svc := &InboundService{}
	now := time.Now().Unix()
	report := make(map[string][]model.ClientIpEntry, 201)
	for i := range 201 {
		report[fmt.Sprintf("client-%03d", i)] = []model.ClientIpEntry{{IP: "192.0.2.1", Timestamp: now - 10}}
	}
	if err := svc.RecordLocalClientIps("edge", report); err != nil {
		t.Fatal(err)
	}

	const callback = "test:node_ip_second_batch_failure"
	failure := errors.New("second attribution batch failed")
	attempts := 0
	if err := db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "node_client_ips" {
			attempts++
			if attempts == 2 {
				tx.AddError(failure)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Create().Remove(callback) })

	for _, entries := range report {
		entries[0].Timestamp = now
	}
	if err := svc.RecordLocalClientIps("edge", report); !errors.Is(err, failure) {
		t.Fatalf("write error = %v, want %v", err, failure)
	}
	tree, err := svc.GetClientIpsByGuid()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(tree["edge"]); got != len(report) {
		t.Fatalf("saved clients = %d, want %d", got, len(report))
	}
	for email, entries := range tree["edge"] {
		if len(entries) != 1 || entries[0].Timestamp != now-10 {
			t.Fatalf("failed merge changed %q to %v", email, entries)
		}
	}
}

func TestPruneNodeClientIpsPreservesConcurrentRefresh(t *testing.T) {
	for _, withFreshEntry := range []bool{false, true} {
		t.Run(fmt.Sprintf("partially-fresh=%t", withFreshEntry), func(t *testing.T) {
			setupClientIpTestDB(t)
			db := database.GetDB()
			now := time.Now().Unix()
			cutoff := now - clientIpStaleAfterSeconds
			fresh := model.ClientIpEntry{IP: "192.0.2.1", Timestamp: now}
			stale := model.ClientIpEntry{IP: fresh.IP, Timestamp: cutoff - 1}
			entries := []model.ClientIpEntry{stale}
			if withFreshEntry {
				entries = append(entries, model.ClientIpEntry{IP: "203.0.113.1", Timestamp: now - 5})
			}
			if err := db.Create(&model.NodeClientIp{NodeGuid: "edge", Email: "a@x", Ips: rawClientIpBlob(t, entries...)}).Error; err != nil {
				t.Fatal(err)
			}

			const callback = "test:refresh_during_prune"
			refresh := append(slices.Clone(entries[1:]), fresh)
			blob := rawClientIpBlob(t, refresh...)
			wrote := false
			if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
				if !wrote && tx.Statement.Table == "node_client_ips" {
					wrote = true
					tx.AddError(db.Exec("UPDATE node_client_ips SET ips = ? WHERE node_guid = ? AND email = ?", blob, "edge", "a@x").Error)
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })
			if err := pruneStaleNodeClientIps(cutoff); err != nil {
				t.Fatal(err)
			}
			tree, err := (&InboundService{}).GetClientIpsByGuid()
			if err != nil {
				t.Fatal(err)
			}
			if got := tree["edge"]["a@x"]; !wrote || !slices.Equal(got, refresh) {
				t.Fatalf("saved IPs after prune = %v, want %v (refresh ran: %t)", got, refresh, wrote)
			}
		})
	}
}
