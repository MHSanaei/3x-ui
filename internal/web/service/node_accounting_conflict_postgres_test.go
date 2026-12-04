package service

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
	"gorm.io/gorm"
)

// Force a real PostgreSQL row-version conflict after the repeatable-read
// snapshot, using the exact normal/frozen accounting UPDATE and the independent
// subscription timestamp UPDATE. No sleeps or probabilistic overlap required.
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

func TestNodeAccountingMergeRetryPostgres(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != "postgres" || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	for _, name := range []string{"normal", "frozen", "exhaustion"} {
		t.Run(name, func(t *testing.T) {
			db, _, snap, home := sharedHomedSnapshotFixture(t, true)
			report := &snap.Inbounds[0].ClientStats[0]
			email := report.Email
			before := readTraffic(t, db, email)
			var baseline model.NodeClientTraffic
			key := db.Where("node_id = ? AND email = ?", 1, email)
			if err := key.First(&baseline).Error; err != nil {
				t.Fatal(err)
			}
			report.Up, report.Down = baseline.Up+100, baseline.Down+200
			stamp := time.Now().UnixMilli()
			attempts := 0
			const hook = "test:subscription_conflict_at_merge_boundary"
			if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
				if tx.Statement.Table != "node_client_traffics" {
					return
				}
				attempts++
				if attempts > 1 {
					var saved model.NodeClientTraffic
					if err := key.First(&saved).Error; err != nil || saved.Up != baseline.Up || saved.Down != baseline.Down {
						t.Errorf("baseline advanced before commit: %+v, %v", saved, err)
					}
				}
				if attempts == 1 || name == "exhaustion" {
					if err := db.Exec("UPDATE client_traffics SET last_sub_fetch = ? WHERE email IN (SELECT email FROM clients WHERE sub_id = ?)", stamp+int64(attempts), "master-sub").Error; err != nil {
						tx.AddError(err)
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			defer db.Callback().Create().Remove(hook)
			_, err := (&InboundService{}).SetRemoteTraffic(1, snap, name == "frozen", false)
			got := readTraffic(t, db, email)
			if name == "exhaustion" {
				var state interface{ SQLState() string }
				if !errors.As(err, &state) || state.SQLState() != "40001" || attempts != 3 {
					t.Fatalf("expected bounded exhaustion, attempts=%d err=%v", attempts, err)
				}
				if got.Up != before.Up || got.Down != before.Down || got.LastSubFetch != stamp+3 {
					t.Fatalf("exhausted transaction changed committed state: %+v", got)
				}
			} else if err != nil || attempts != 2 || got.Up != before.Up+100 || got.Down != before.Down+200 || got.LastSubFetch != stamp+1 {
				t.Fatalf("merge did not recover exactly once: attempts=%d traffic=%+v err=%v", attempts, got, err)
			}
			if err := db.Callback().Create().Remove(hook); err != nil {
				t.Fatal(err)
			}
			if _, err := (&InboundService{}).SetRemoteTraffic(1, snap, false, false); err != nil {
				t.Fatal(err)
			}
			final := readTraffic(t, db, email)
			if final.Up != before.Up+100 || final.Down != before.Down+200 || final.LastSubFetch != got.LastSubFetch || final.InboundId != home {
				t.Fatalf("cold replay changed committed state: %+v", final)
			}
			assertSharedSnapshotIdentity(t, db)
		})
	}
}

func TestNodeAccountingRetryRevalidatesScopePostgres(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != "postgres" || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	for _, name := range []string{"identity", "move", "reset", "renew", "delete"} {
		t.Run(name, func(t *testing.T) {
			db, svc, snap, _ := sharedHomedSnapshotFixture(t, name != "renew")
			startSerializedWriter(t)
			t.Cleanup(func() { withdrawClientTombstones("alias-client") })
			if err := db.Model(&model.Node{}).Where("id = ?", 1).Update("status", "online").Error; err != nil {
				t.Fatal(err)
			}
			node, err := (&NodeService{}).GetById(1)
			if err != nil {
				t.Fatal(err)
			}
			stamp, err := ReadNodeMovePollStamp(t.Context(), 1)
			if err != nil {
				t.Fatal(err)
			}
			var inbound model.Inbound
			if err := db.Where("node_id = ?", 1).First(&inbound).Error; err != nil {
				t.Fatal(err)
			}
			report := &snap.Inbounds[0].ClientStats[0]
			report.Up, report.Down = 100, 200
			if name == "renew" {
				overdue := time.Now().Add(-time.Hour).UnixMilli()
				if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", report.Email).
					Updates(map[string]any{"reset": 1, "expiry_time": overdue}).Error; err != nil {
					t.Fatal(err)
				}
			}
			timestamp := time.Now().UnixMilli()
			foreground := make(chan error, 1)
			injected := false
			const hook = "test:accounting_retry_scope"
			if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
				if injected || tx.Statement.Table != "node_client_traffics" {
					return
				}
				injected = true
				if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", report.Email).Update("last_sub_fetch", timestamp).Error; err != nil {
					tx.AddError(err)
					return
				}
				go func() {
					switch name {
					case "identity":
						foreground <- runSerializedTx(func(tx *gorm.DB) error {
							return tx.Model(&model.Node{}).Where("id = ?", 1).Update("address", "127.0.0.2").Error
						})
					case "move":
						_, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
							OperationID: uuid.NewString(), InboundID: inbound.Id, SourceNodeID: 1, DestinationNodeID: 2,
							SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
						})
						foreground <- err
					case "reset":
						foreground <- svc.ResetClientTrafficByEmail(report.Email)
					case "renew":
						foreground <- runSerializedTx(func(tx *gorm.DB) error {
							_, renewed, err := svc.autoRenewClients(tx, &trafficMutationBatch{})
							if err == nil && renewed != 1 {
								return errors.New("fixture did not renew exactly one client")
							}
							return err
						})
					case "delete":
						_, err := (&ClientService{}).DeleteByEmailContext(t.Context(), svc, report.Email, false)
						foreground <- err
					}
				}()
				waitAccountingQueue(t.Context(), tx)
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Create().Remove(hook) })
			ctx, diagnostic := snapshotdiag.New(t.Context())
			_, err = svc.MergeOnlineNodeTraffic(ctx, node, snap, false, false, svc.BeginNodeOnlinePoll(1), time.Now(), stamp)
			if !injected {
				t.Fatalf("merge never reached accounting write: %v", err)
			}
			if writeErr := waitTrafficWriterErr(t, foreground); writeErr != nil {
				t.Fatal(writeErr)
			}
			wantErr := map[string]error{"identity": ErrIneligibleNodeSnapshot, "move": ErrStaleInboundMovePoll}[name]
			if !errors.Is(err, wantErr) || diagnostic.AccountingConflicts != 1 || diagnostic.AccountingRetries != 1 {
				t.Fatalf("retry did not revalidate %s: %+v err=%v", name, diagnostic, err)
			}
			if name == "delete" {
				var count int64
				if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", report.Email).Count(&count).Error; err != nil || count != 0 {
					t.Fatalf("retry recreated deleted traffic: count=%d err=%v", count, err)
				}
				return
			}
			got := readTraffic(t, db, report.Email)
			if got.LastSubFetch != timestamp {
				t.Fatalf("recovery lost timestamp: %+v", got)
			}
			if wantErr != nil && (got.Up != 0 || got.Down != 0) {
				t.Fatalf("retry applied an ineligible snapshot: %+v", got)
			}
			if name == "reset" && (got.Up != 0 || got.Down != 0) {
				t.Fatalf("retry charged the pre-reset observation: %+v", got)
			}
			if name == "renew" && (got.ResetCount != 1 || got.ExpiryTime <= time.Now().UnixMilli()) {
				t.Fatalf("retry repeated or rolled back renewal: %+v", got)
			}
		})
	}
}

func TestSubscriptionFetchSharesAccountingWriterPostgres(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != "postgres" || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	db, svc, snap, _ := sharedHomedSnapshotFixture(t, true)
	startSerializedWriter(t)
	sibling := "shared-subscription-peer"
	if err := db.Create(&model.ClientRecord{Email: sibling, SubID: "master-sub"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: sibling}).Error; err != nil {
		t.Fatal(err)
	}
	report := &snap.Inbounds[0].ClientStats[0]
	report.Up, report.Down = 100, 200
	timestamp := time.Now().UnixMilli()
	touch := make(chan error, 1)
	const hook = "test:coordinate_subscription_fetch"
	injected := false
	if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if injected || tx.Statement.Table != "node_client_traffics" {
			return
		}
		injected = true
		requestCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done, err := QueueSubscriptionFetch(requestCtx, "master-sub", timestamp)
		if err != nil {
			tx.AddError(err)
			return
		}
		go func() { touch <- <-done }()
		row := readTraffic(t, db, report.Email)
		if row.LastSubFetch != 0 {
			t.Errorf("subscription update bypassed writer: %+v", row)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Create().Remove(hook) })
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if !injected {
		t.Fatal("accounting did not reach the write barrier")
	}
	if err := waitTrafficWriterErr(t, touch); err != nil {
		t.Fatal(err)
	}
	older, err := QueueSubscriptionFetch(t.Context(), "master-sub", timestamp-1)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-older; err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{report.Email, sibling} {
		if got := readTraffic(t, db, email); got.LastSubFetch != timestamp {
			t.Fatalf("shared subscription timestamp regressed: %+v", got)
		}
	}
	got := readTraffic(t, db, report.Email)
	if got.Up != 100 || got.Down != 200 {
		t.Fatalf("lost or duplicated accounting: %+v", got)
	}
}

func waitAccountingQueue(ctx context.Context, tx *gorm.DB) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for trafficWriterQueueLen() == 0 {
		if err := ctx.Err(); err != nil {
			tx.AddError(err)
			return
		}
		runtime.Gosched()
	}
}

type accountingCommitPool struct {
	gorm.ConnPool
	begins int
}

func (p *accountingCommitPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.ConnPool.(gorm.TxBeginner).BeginTx(ctx, opts)
	if err != nil || opts == nil || opts.Isolation != sql.LevelRepeatableRead || opts.ReadOnly {
		return tx, err
	}
	p.begins++
	return &accountingCommitAckLost{tx}, nil
}

type accountingCommitAckLost struct{ *sql.Tx }

func (tx *accountingCommitAckLost) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestNodeAccountingAmbiguousCommitPostgres(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != "postgres" || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	db, svc, snap, _ := sharedHomedSnapshotFixture(t, true)
	report := &snap.Inbounds[0].ClientStats[0]
	report.Up, report.Down = 100, 200
	cache := svc.snapshotMerges[1]
	original := db.Statement.ConnPool
	ackLost := &accountingCommitPool{ConnPool: original}
	db.Statement.ConnPool = ackLost
	defer func() { db.Statement.ConnPool = original }()
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected ambiguous commit, got %v", err)
	}
	if ackLost.begins != 1 || svc.snapshotMerges[1] != cache {
		t.Fatalf("ambiguous commit replayed or published: attempts=%d", ackLost.begins)
	}
	db.Statement.ConnPool = original
	if got := readTraffic(t, db, report.Email); got.Up != 100 || got.Down != 200 {
		t.Fatalf("expected server to have committed: %+v", got)
	}
	if _, err := (&InboundService{}).SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if got := readTraffic(t, db, report.Email); got.Up != 100 || got.Down != 200 {
		t.Fatalf("restart replay duplicated accounting: %+v", got)
	}
}
