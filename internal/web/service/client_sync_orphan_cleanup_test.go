package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func startSyncOrphanReaper(ctx context.Context) <-chan orphanCleanupResult {
	done := make(chan orphanCleanupResult, 1)
	go func() {
		deleted, err := reapSyncOrphans(ctx)
		done <- orphanCleanupResult{deleted, err}
	}()
	return done
}

func TestReapSyncOrphansClearsGlobalTraffic(t *testing.T) {
	db := setupDeleteOrphans(t)
	useTestRuntimeManager(t)
	inbound := orphanFixtureInbound(t, db, nil)
	svc, inbounds := &ClientService{}, &InboundService{}
	removed := seedExplicitOrphan(t, db, "reap-global@fixture", "reap-sub")
	attached := seedExplicitOrphan(t, db, "reap-attached@fixture", "shared-sub")
	standalone := seedExplicitOrphan(t, db, "reap-standalone@fixture", "standalone-sub")
	for _, rec := range []model.ClientRecord{removed, attached} {
		peer := []*xray.ClientTraffic{{Email: rec.Email, Up: 500, Down: 30}}
		if err := inbounds.AcceptGlobalTraffic("fixture", peer); err != nil {
			t.Fatal(err)
		}
		if err := inbounds.AcceptGlobalTraffic("other-master", peer); err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.ClientGlobalTraffic{}).Where("email = ? AND master_guid = ?", rec.Email, "other-master").
			Update("updated_at", time.Now().Add(-2*globalTrafficFreshWindow).UnixMilli()).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", removed.Email).Update("total", 200).Error; err != nil {
		t.Fatal(err)
	}
	assertUsage := func(wantUp, wantDown int64, wantDepleted int64) {
		t.Helper()
		row := readTraffic(t, db, removed.Email)
		overlayGlobalTraffic(db, []*xray.ClientTraffic{&row})
		if row.Up != wantUp || row.Down != wantDown {
			t.Fatalf("overlay = %d/%d, want %d/%d", row.Up, row.Down, wantUp, wantDown)
		}
		for _, predicate := range []string{depletedClientsCond, depletedClientsScanCond} {
			cond, args := depletedCondWithGlobal(db, predicate)
			var count int64
			if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", removed.Email).Where(cond, args...).Count(&count).Error; err != nil || count != wantDepleted {
				t.Fatalf("depleted = %d, want %d, err=%v", count, wantDepleted, err)
			}
		}
	}
	assertUsage(500, 80, 1)
	if err := db.Model(&model.ClientRecord{}).Where("id = ?", removed.Id).
		Update("sync_orphaned_at", time.Now().UnixMilli()).Error; err != nil {
		t.Fatal(err)
	}
	if got, err := svc.ReapSyncOrphans(); got != 0 || err != nil {
		t.Fatalf("inside grace = %d, %v", got, err)
	}
	assertUsage(500, 80, 1)
	backdateOrphanMark(t, db, removed.Email)
	backdateOrphanMark(t, db, attached.Email)
	if _, err := svc.Attach(inbounds, attached.Id, []int{inbound.Id}); err != nil {
		t.Fatal(err)
	}

	pending := []any{
		&model.NodePendingReset{NodeId: 7, Email: removed.Email},
		&model.NodePendingClientDelete{NodeId: 7, Email: removed.Email, ClientId: removed.Id, Generation: "fixture"},
		&model.NodePendingDepletion{NodeID: 7, Email: removed.Email},
	}
	for _, row := range append(pending, &model.ClientHwid{SubID: removed.SubID, HwidHash: "existing"}) {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	invalidations := 0
	unregister := RegisterSubDataInvalidator(func() { invalidations++ })
	defer unregister()
	if got, err := svc.ReapSyncOrphans(); got != 1 || err != nil {
		t.Fatalf("expired reap = %d, %v", got, err)
	}
	if invalidations != 1 || isClientEmailTombstoned(removed.Email) {
		t.Fatalf("subscription invalidations=%d, tombstone=%t", invalidations, isClientEmailTombstoned(removed.Email))
	}
	assertExplicitOrphanRows(t, db, removed, 0)
	assertExplicitOrphanRows(t, db, standalone, 1)
	var survivingMasters []string
	if err := db.Model(&model.ClientGlobalTraffic{}).Where("email = ?", attached.Email).Order("master_guid").
		Pluck("master_guid", &survivingMasters).Error; err != nil || strings.Join(survivingMasters, ",") != "fixture,other-master" {
		t.Fatalf("reattached client's masters = %v, %v", survivingMasters, err)
	}
	for _, row := range pending {
		var count int64
		if err := db.Model(row).Where("email = ?", removed.Email).Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("pending %T = %d, %v", row, count, err)
		}
	}
	var count int64
	if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", removed.SubID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("retained device registrations = %d, %v", count, err)
	}

	// A late push during the gap is ignored. Explicit recreation uses fresh counts.
	if err := inbounds.AcceptGlobalTraffic("fixture", []*xray.ClientTraffic{{Email: removed.Email, Up: 999}}); err != nil {
		t.Fatal(err)
	}
	assertExplicitOrphanRows(t, db, removed, 0)
	if _, err := svc.Create(inbounds, &ClientCreatePayload{
		Client:     model.Client{Email: removed.Email, SubID: "recreated-sub", Enable: true, TotalGB: 200},
		InboundIds: []int{inbound.Id},
	}); err != nil {
		t.Fatal(err)
	}
	if got := readTraffic(t, db, removed.Email); got.Total != 200 {
		t.Fatalf("replacement quota = %d, want 200", got.Total)
	}
	assertUsage(0, 0, 0)
	before := invalidations
	if got, err := svc.ReapSyncOrphans(); got != 0 || err != nil || invalidations != before {
		t.Fatalf("repeat reap = %d, %v, invalidations=%d want %d", got, err, invalidations, before)
	}
}

func TestReapSyncOrphansCommitsBatchesIndependently(t *testing.T) {
	db := setupDeleteOrphans(t)
	now := time.Now().Add(-2 * syncOrphanReapGrace).UnixMilli()
	records := make([]model.ClientRecord, 13*sqlInChunk)
	for i := range records {
		records[i] = model.ClientRecord{Email: fmt.Sprintf("reap-page-%03d@fixture", i), SyncOrphanedAt: now}
	}
	if err := db.CreateInBatches(records, 100).Error; err != nil {
		t.Fatal(err)
	}
	last := seedExplicitOrphan(t, db, "reap-page-last@fixture", "fixture")
	backdateOrphanMark(t, db, last.Email)
	if err := db.Create(&model.ClientGroup{Name: last.Group, ResetUp: 100, ResetDown: 120}).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const hook = "test:sync_orphan_global_rollback"
	callback := db.Callback().Delete()
	if err := callback.After("gorm:delete").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "client_global_traffics" && tx.RowsAffected != 0 && tx.Error == nil {
			cancel()
			tx.AddError(ctx.Err())
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = callback.Remove(hook) })
	invalidations := 0
	unregister := RegisterSubDataInvalidator(func() { invalidations++ })
	defer unregister()
	committedBatches := len(records) / sqlInChunk
	got, err := reapSyncOrphans(ctx)
	if got != len(records) || !errors.Is(err, context.Canceled) || invalidations != committedBatches {
		t.Fatalf("committed=%d err=%v invalidations=%d", got, err, invalidations)
	}
	assertExplicitOrphanRows(t, db, last, 1)
	var group model.ClientGroup
	if err := db.Where("name = ?", last.Group).Take(&group).Error; err != nil || group.ResetUp != 100 || group.ResetDown != 120 {
		t.Fatalf("rolled-back baselines = %+v, %v", group, err)
	}
	if err := callback.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if got, err := reapSyncOrphans(t.Context()); got != 1 || err != nil || invalidations != committedBatches+1 {
		t.Fatalf("resumed reap = %d, %v, invalidations=%d", got, err, invalidations)
	}
	assertExplicitOrphanRows(t, db, last, 0)
	if err := db.Where("name = ?", last.Group).Take(&group).Error; err != nil || group.ResetUp != 30 || group.ResetDown != 40 {
		t.Fatalf("committed baselines = %+v, %v", group, err)
	}
}

func TestReapSyncOrphansFencesQueuedTraffic(t *testing.T) {
	db := setupDeleteOrphans(t)
	inbounds := &InboundService{}
	rec := seedExplicitOrphan(t, db, "reap-queued@fixture", "original")
	backdateOrphanMark(t, db, rec.Email)
	release := pauseOrphanWriter(t)
	push := func(up int64) error {
		return inbounds.AcceptGlobalTraffic("fixture", []*xray.ClientTraffic{{Email: rec.Email, Up: up}})
	}
	oldReport := make(chan error, 1)
	go func() { oldReport <- push(999) }()
	awaitOrphanQueue(t, 1)
	reap := startSyncOrphanReaper(t.Context())
	awaitOrphanQueue(t, 2)
	recreate := make(chan error, 1)
	go func() {
		recreate <- runSerializedTx(func(tx *gorm.DB) error {
			replacement := rec
			replacement.SubID = "replacement"
			if err := tx.Create(&replacement).Error; err != nil {
				return err
			}
			return tx.Create(&xray.ClientTraffic{Email: rec.Email, Total: 200, Enable: true}).Error
		})
	}()
	awaitOrphanQueue(t, 3)
	release()
	if got := awaitOrphanResult(t, reap); got.deleted != 1 || got.err != nil {
		t.Fatalf("reaper = %+v", got)
	}
	if err := awaitOrphanResult(t, recreate); err != nil {
		t.Fatal(err)
	}
	if err := awaitOrphanResult(t, oldReport); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&model.ClientGlobalTraffic{}).Where("email = ?", rec.Email).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("queued report reached replacement: count=%d err=%v", count, err)
	}
	// A wire report first received after recreation still uses email as its identity.
	for _, up := range []int64{27, 3} {
		if err := push(up); err != nil {
			t.Fatal(err)
		}
		var row model.ClientGlobalTraffic
		if err := db.Where("email = ?", rec.Email).Take(&row).Error; err != nil || row.Up != up {
			t.Fatalf("current wire report = %+v err=%v, want %d", row, err, up)
		}
	}
}

func TestReapSyncOrphansRejectsPreviousDatabaseGeneration(t *testing.T) {
	db := setupDeleteOrphans(t)
	if db.Name() != database.DialectSQLite {
		t.Skip("reopens a SQLite fixture")
	}
	rec := seedExplicitOrphan(t, db, "reap-reopen@fixture", "original")
	backdateOrphanMark(t, db, rec.Email)
	release := pauseOrphanWriter(t)
	done := startSyncOrphanReaper(t.Context())
	awaitOrphanQueue(t, 1)
	if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
		t.Fatal(err)
	}
	release()
	if got := awaitOrphanResult(t, done); got.deleted != 0 || !errors.Is(got.err, ErrDatabaseRestoring) {
		t.Fatalf("old generation reap = %+v", got)
	}
	assertExplicitOrphanRows(t, database.GetDB(), rec, 1)
	if err := pauseDatabaseWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	blocked, err := reapSyncOrphans(t.Context())
	resumeDatabaseWork()
	if blocked != 0 || !errors.Is(err, ErrDatabaseRestoring) {
		t.Fatalf("reap during maintenance = %d, %v", blocked, err)
	}
	if got, err := reapSyncOrphans(t.Context()); got != 1 || err != nil {
		t.Fatalf("reap on reopened database = %d, %v", got, err)
	}
}

func TestReapSyncOrphansDirectMembershipPostgres(t *testing.T) {
	for _, insertFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("insert_first_%t", insertFirst), func(t *testing.T) {
			db := setupDeleteOrphans(t)
			if db.Name() != database.DialectPostgres {
				t.Skip("requires concurrent PostgreSQL key and row locking")
			}
			inbound := orphanFixtureInbound(t, db, nil)
			rec := seedExplicitOrphan(t, db, "reap-direct@fixture", "fixture")
			backdateOrphanMark(t, db, rec.Email)
			const insert = "INSERT INTO client_inbounds (client_id, inbound_id) VALUES (?, ?)"
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			waitForLock := func(pattern string) {
				t.Helper()
				for {
					var blocked bool
					if err := db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
						WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE ?)`, pattern).Scan(&blocked).Error; err != nil {
						t.Fatal(err)
					}
					if blocked {
						return
					}
				}
			}
			if insertFirst {
				tx := db.WithContext(ctx).Begin()
				defer tx.Rollback()
				if err := tx.Exec(insert, rec.Id, inbound.Id).Error; err != nil {
					t.Fatal(err)
				}
				done := startSyncOrphanReaper(ctx)
				waitForLock("%client_inbounds%FOR UPDATE%")
				if err := tx.Commit().Error; err != nil {
					t.Fatal(err)
				}
				if got := awaitOrphanResult(t, done); got.deleted != 0 || got.err != nil {
					t.Fatalf("insert first: %+v", got)
				}
				assertExplicitOrphanRows(t, db, rec, 1)
				if got := readOrphanMark(t, db, rec.Email); got != 0 {
					t.Fatalf("attached client kept mark %d", got)
				}
				return
			}

			entered, proceed := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(proceed) })
			defer unblock()
			const hook = "test:reaper_parent_locked"
			callback := db.Callback().Delete()
			if err := callback.Before("gorm:delete").Register(hook, func(tx *gorm.DB) {
				if tx.Statement.Table == "clients" {
					close(entered)
					select {
					case <-proceed:
					case <-ctx.Done():
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = callback.Remove(hook) })
			done := startSyncOrphanReaper(ctx)
			awaitOrphanResult(t, entered)
			inserted := make(chan error, 1)
			go func() { inserted <- db.WithContext(ctx).Exec(insert, rec.Id, inbound.Id).Error }()
			waitForLock("INSERT INTO client_inbounds%")
			unblock()
			if got := awaitOrphanResult(t, done); got.deleted != 1 || got.err != nil {
				t.Fatalf("reap first: %+v", got)
			}
			if err := awaitOrphanResult(t, inserted); err == nil || !strings.Contains(err.Error(), "membership has no owner") {
				t.Fatalf("insert after reap: %v", err)
			}
			assertExplicitOrphanRows(t, db, rec, 0)
		})
	}
}
