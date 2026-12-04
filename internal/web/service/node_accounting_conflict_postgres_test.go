package service

import (
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Force a real PostgreSQL row-version conflict after the repeatable-read
// snapshot, using the exact normal/frozen accounting UPDATE and the independent
// subscription timestamp UPDATE. No sleeps or probabilistic overlap required.
// This documents the current failure and recovery, not an automatic retry fix.
func TestNodeAccountingSubscriptionConflictRecovery(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != "postgres" || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	for _, frozen := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "frozen"}[frozen], func(t *testing.T) {
			db, _, snap, home := sharedHomedSnapshotFixture(t, true)
			if db.Name() != database.DialectPostgres {
				t.Fatal("expected PostgreSQL")
			}
			email := snap.Inbounds[0].ClientStats[0].Email
			before := readTraffic(t, db, email)
			var baseline model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", 1, email).First(&baseline).Error; err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().UnixMilli() + 1000
			tx := db.WithContext(t.Context()).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead})
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			defer tx.Rollback()
			var read xray.ClientTraffic
			if err := tx.Where("email = ?", email).First(&read).Error; err != nil {
				t.Fatal(err)
			}
			// The baseline update belongs to the same victim transaction.
			next := baseline
			next.Up += 100
			next.Down += 200
			if err := upsertNodeBaselines(tx, map[string]model.NodeClientTraffic{email: next}); err != nil {
				t.Fatal(err)
			}
			// db is the pool, not tx: this autocommits on another connection.
			if err := db.WithContext(t.Context()).Exec("UPDATE client_traffics SET last_sub_fetch = ? WHERE email IN (SELECT email FROM clients WHERE sub_id = ?)", stamp, "master-sub").Error; err != nil {
				t.Fatal(err)
			}
			stats := read
			stats.Up += 100
			stats.Down += 200
			write := nodeClientTrafficWrite{stats: stats, canon: nodeTrafficCounter{Up: stats.Up, Down: stats.Down}, deltaUp: 100, deltaDown: 200, frozen: frozen}
			err := write.apply(tx, time.Now().UnixMilli())
			var state interface{ SQLState() string }
			if !errors.As(err, &state) || state.SQLState() != "40001" {
				t.Fatalf("expected actual 40001, got %v", err)
			}
			if err := tx.Rollback().Error; err != nil {
				t.Fatal(err)
			}
			got := readTraffic(t, db, email)
			if got.Up != before.Up || got.Down != before.Down || got.LastSubFetch != stamp {
				t.Fatalf("rollback lost committed timestamp or changed usage: %+v", got)
			}
			var saved model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", 1, email).First(&saved).Error; err != nil || saved.Up != baseline.Up || saved.Down != baseline.Down {
				t.Fatalf("baseline rollback: %+v %v", saved, err)
			}
			// Simulate a fresh complete poll after contention ends, through the real merge.
			snap.Inbounds[0].ClientStats[0].Up = next.Up
			snap.Inbounds[0].ClientStats[0].Down = next.Down
			svc := &InboundService{}
			for range 2 {
				if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
					t.Fatal(err)
				}
			}
			got = readTraffic(t, db, email)
			if got.Up != before.Up+100 || got.Down != before.Down+200 || got.LastSubFetch != stamp || got.InboundId != home {
				t.Fatalf("recovery duplicated or lost state: %+v", got)
			}
			assertSharedSnapshotIdentity(t, db)
		})
	}
}
