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
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func linkBulkDeleteFixture(t *testing.T, port int, clients ...model.Client) *model.Inbound {
	t.Helper()
	inbound := mkInbound(t, port, model.VLESS, clientsSettings(t, clients))
	if err := (&ClientService{}).SyncInbound(nil, inbound.Id, clients); err != nil {
		t.Fatal(err)
	}
	return inbound
}

func expectBulkDeleteLinks(t *testing.T, db *gorm.DB, id int, want int64) {
	t.Helper()
	var count int64
	if err := db.Model(&model.ClientInbound{}).Where("client_id = ?", id).Count(&count).Error; err != nil || count != want {
		t.Fatalf("client %d memberships = %d, want %d, err=%v", id, count, want, err)
	}
}

func expectBulkDeleteStats(t *testing.T, db *gorm.DB, email string, want int64) {
	t.Helper()
	for _, row := range []any{&xray.ClientTraffic{}, &model.ClientGlobalTraffic{}, &model.NodeClientTraffic{}, &model.NodeClientIp{}, &model.InboundClientIps{}} {
		column := "email"
		if _, ok := row.(*model.InboundClientIps); ok {
			column = "client_email"
		}
		var count int64
		if err := db.Model(row).Where(column+" = ?", email).Count(&count).Error; err != nil || count != want {
			t.Fatalf("%s %T rows = %d, want %d, err=%v", email, row, count, want, err)
		}
	}
}

func TestBulkDeleteFinalAccounting(t *testing.T) {
	for _, group := range []bool{false, true} {
		for _, keep := range []bool{false, true} {
			t.Run(fmt.Sprintf("group_%t/keep_%t", group, keep), func(t *testing.T) {
				db := setupDeleteOrphans(t)
				nodeID, _ := setupNodeRuntime(t)
				if err := db.Model(&model.Node{}).Where("id = ?", nodeID).Update("enable", false).Error; err != nil {
					t.Fatal(err)
				}
				linked := seedExplicitOrphan(t, db, "bulk-linked@fixture", "shared-sub")
				unattached := seedExplicitOrphan(t, db, "bulk-unattached@fixture", "unique-sub")
				unrelated := seedExplicitOrphan(t, db, "bulk-unrelated@fixture", " shared-sub ")
				if err := db.Model(&unrelated).Update("group_name", "outside").Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.ClientGroup{Name: linked.Group, ResetUp: 210, ResetDown: 230}).Error; err != nil {
					t.Fatal(err)
				}
				svc, inbounds := &ClientService{}, &InboundService{}
				client := *linked.ToClient()
				legacyLocal := linkBulkDeleteFixture(t, 41301, client)
				legacyPeer := nodeInbound(t, nodeID, 41302, []model.Client{client})
				nodeInbound(t, nodeID, 41303, []model.Client{client})
				// Reproduce mixed identities left by a prior version. Keep a new
				// membership on the same peer so shared accounting is exercised.
				if err := db.Model(&model.ClientInbound{}).Where("inbound_id IN ?", []int{legacyLocal.Id, legacyPeer.Id}).
					UpdateColumn("incarnation", "").Error; err != nil {
					t.Fatal(err)
				}
				if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
					t.Fatal(err)
				}
				db = database.GetDB()
				for _, row := range []any{
					&model.NodePendingReset{NodeId: nodeID, Email: linked.Email},
					&model.NodePendingDepletion{NodeID: nodeID, Email: linked.Email},
					&model.ClientHwid{SubID: "shared-sub", HwidHash: "shared-device"},
					&model.ClientHwid{SubID: "unique-sub", HwidHash: "unique-device"},
				} {
					if err := db.Create(row).Error; err != nil {
						t.Fatal(err)
					}
				}
				var res BulkDeleteResult
				var err error
				wantSkipped := 1
				if group {
					wantSkipped = 0
					scope, scopeErr := ResolveGroupBulkScope(t.Context(), linked.Group, "")
					if scopeErr != nil {
						t.Fatal(scopeErr)
					}
					res, _, err = svc.BulkDeleteGroup(inbounds, scope, keep)
				} else {
					res, _, err = svc.BulkDelete(inbounds, []string{linked.Email, "missing@fixture", unattached.Email}, keep)
				}
				if err != nil || res.Deleted != 2 || len(res.Skipped) != wantSkipped || res.SkippedCount != wantSkipped {
					t.Fatalf("bulk delete = %+v, %v", res, err)
				}
				wantStats := int64(0)
				if keep {
					wantStats = 1
				}
				for _, rec := range []model.ClientRecord{linked, unattached} {
					expectBulkDeleteLinks(t, db, rec.Id, 0)
					expectBulkDeleteStats(t, db, rec.Email, wantStats)
					for _, predicate := range []*gorm.DB{
						db.Model(&model.ClientRecord{}).Where("id = ?", rec.Id),
						db.Model(&model.ClientExternalLink{}).Where("client_id = ?", rec.Id),
					} {
						var count int64
						if err := predicate.Count(&count).Error; err != nil || count != 0 {
							t.Fatalf("deleted client %d retained ownership: %d, %v", rec.Id, count, err)
						}
					}
					if !isClientEmailTombstoned(rec.Email) {
						t.Fatalf("committed deletion of %s did not publish a tombstone", rec.Email)
					}
				}
				assertExplicitOrphanRows(t, db, unrelated, 1)
				for _, table := range []any{&model.NodePendingReset{}, &model.NodePendingDepletion{}, &model.NodePendingClientDelete{}} {
					var count int64
					if err := db.Model(table).Where("node_id = ? AND email = ?", nodeID, linked.Email).Count(&count).Error; err != nil || count != 1 {
						t.Fatalf("pending %T = %d, %v", table, count, err)
					}
				}
				var registrations []string
				if err := db.Model(&model.ClientHwid{}).Pluck("sub_id", &registrations).Error; err != nil || strings.Join(registrations, ",") != "shared-sub" {
					t.Fatalf("registrations = %v, %v", registrations, err)
				}
				var baseline model.ClientGroup
				if err := db.Where("name = ?", linked.Group).Take(&baseline).Error; err != nil || baseline.ResetUp != 70 || baseline.ResetDown != 70 {
					t.Fatalf("group baseline = %+v, %v", baseline, err)
				}
			})
		}
	}
}

func TestBulkDeleteRollbackPreservesAccounting(t *testing.T) {
	for _, failure := range []string{"delivery queue", "final cleanup"} {
		t.Run(failure, func(t *testing.T) {
			db := setupDeleteOrphans(t)
			nodeID, fake := setupNodeRuntime(t)
			rec := seedExplicitOrphan(t, db, "bulk-rollback@fixture", "bulk-rollback")
			client := *rec.ToClient()
			remote := nodeInbound(t, nodeID, 41304, []model.Client{client})
			local := linkBulkDeleteFixture(t, 41305, client)
			svc, inbounds := &ClientService{}, &InboundService{}
			const hook = "test:bulk_delete_rollback"
			fault := errors.New("injected bulk delete failure")
			if failure == "delivery queue" {
				callback := db.Callback().Create()
				if err := callback.After("gorm:create").Register(hook, func(tx *gorm.DB) {
					if tx.Statement.Table == "node_pending_client_deletes" && tx.Error == nil {
						tx.AddError(fault)
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = callback.Remove(hook) })
			} else {
				callback := db.Callback().Delete()
				if err := callback.After("gorm:delete").Register(hook, func(tx *gorm.DB) {
					if tx.Statement.Table == "client_global_traffics" && tx.Error == nil {
						tx.AddError(fault)
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = callback.Remove(hook) })
			}
			res, _, err := svc.BulkDelete(inbounds, []string{rec.Email}, false)
			if res.Deleted != 0 || res.SkippedCount != 1 || res.Skipped[0].Reason != fault.Error() {
				t.Fatalf("result = %+v, %v", res, err)
			}
			wantLinks := int64(0)
			if failure == "delivery queue" {
				wantLinks = 1
				if err != nil || fake.deleteClient.Load() != 0 {
					t.Fatalf("failed queue reached remote or escaped as a final error: %v", err)
				}
			} else if !errors.Is(err, fault) {
				t.Fatalf("final transaction error = %v", err)
			}
			expectBulkDeleteLinks(t, db, rec.Id, wantLinks)
			assertExplicitOrphanRows(t, db, rec, 1)
			if isClientEmailTombstoned(rec.Email) {
				t.Fatal("surviving client has a tombstone")
			}
			gotLocal, localErr := inbounds.GetInbound(local.Id)
			gotRemote, remoteErr := inbounds.GetInbound(remote.Id)
			if localErr != nil || remoteErr != nil || strings.Contains(gotLocal.Settings, rec.Email) ||
				strings.Contains(gotRemote.Settings, rec.Email) != (wantLinks == 1) {
				t.Fatalf("unexpected partial fanout: local=%v remote=%v", localErr, remoteErr)
			}
		})
	}
}

type bulkDeleteBarrierRuntime struct {
	fakeNodeRuntime
	entered chan struct{}
	release chan struct{}
}

func (r *bulkDeleteBarrierRuntime) DeleteClient(ctx context.Context, _ string) (runtime.ClientApplyResult, error) {
	close(r.entered)
	select {
	case <-r.release:
	case <-ctx.Done():
		return runtime.ClientApplyResult{}, ctx.Err()
	}
	return runtime.ClientApplyResult{}, nil
}

type bulkDeleteOutcome struct {
	result BulkDeleteResult
	err    error
}

func TestBulkDeletePreservesConcurrentAttachment(t *testing.T) {
	db := setupDeleteOrphans(t)
	nodeID, _ := setupNodeRuntime(t)
	barrier := &bulkDeleteBarrierRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	runtime.GetManager().SetRuntimeOverride(nodeID, barrier)
	rec := seedExplicitOrphan(t, db, "bulk-attach-race@fixture", "bulk-attach-race")
	nodeInbound(t, nodeID, 41306, []model.Client{*rec.ToClient()})
	other := orphanFixtureInbound(t, db, nil)
	svc, inbounds := &ClientService{}, &InboundService{}
	unblock := sync.OnceFunc(func() { close(barrier.release) })
	done := make(chan bulkDeleteOutcome, 1)
	go func() {
		res, _, err := svc.BulkDelete(inbounds, []string{rec.Email}, false)
		done <- bulkDeleteOutcome{res, err}
	}()
	defer unblock()
	awaitOrphanResult(t, barrier.entered)
	if _, err := svc.Attach(inbounds, rec.Id, []int{other.Id}); err != nil {
		t.Fatal(err)
	}
	unblock()
	got := awaitOrphanResult(t, done)
	if got.err != nil || got.result.Deleted != 0 || got.result.SkippedCount != 1 {
		t.Fatalf("delete after intervening attachment = %+v", got)
	}
	expectBulkDeleteLinks(t, db, rec.Id, 1)
	assertExplicitOrphanRows(t, db, rec, 1)
	if isClientEmailTombstoned(rec.Email) {
		t.Fatal("concurrently attached client has a tombstone")
	}
}

func TestBulkDeleteRejectsStaleFanout(t *testing.T) {
	for _, change := range []string{"replacement", "link replacement", "edit"} {
		t.Run(change, func(t *testing.T) {
			db := setupDeleteOrphans(t)
			rec := seedExplicitOrphan(t, db, "bulk-stale@fixture", "bulk-stale")
			inbound := linkBulkDeleteFixture(t, 41307, *rec.ToClient())
			blocker := lockInbound(inbound.Id)
			unlock := sync.OnceFunc(blocker.Unlock)
			defer unlock()
			planned := make(chan struct{})
			signal := sync.OnceFunc(func() { close(planned) })
			const hook = "test:bulk_delete_plan_ready"
			callback := db.Callback().Query()
			if err := callback.After("gorm:query").Register(hook, func(tx *gorm.DB) {
				if tx.Statement.Table == "client_inbounds" && strings.Contains(tx.Statement.SQL.String(), "incarnation") {
					signal()
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = callback.Remove(hook) })
			done := make(chan bulkDeleteOutcome, 1)
			go func() {
				res, _, err := (&ClientService{}).BulkDelete(&InboundService{}, []string{rec.Email}, false)
				done <- bulkDeleteOutcome{res, err}
			}()
			awaitOrphanResult(t, planned)
			err := runSerializedTx(func(tx *gorm.DB) error {
				if change == "edit" {
					return tx.Model(&rec).Update("comment", "changed").Error
				}
				if err := tx.Where("client_id = ?", rec.Id).Delete(&model.ClientInbound{}).Error; err != nil {
					return err
				}
				if change == "replacement" {
					if err := tx.Delete(&rec).Error; err != nil {
						return err
					}
					if err := tx.Create(&rec).Error; err != nil {
						return err
					}
				}
				return tx.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error
			})
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			got := awaitOrphanResult(t, done)
			if got.err != nil || got.result.Deleted != 0 || got.result.SkippedCount != 1 {
				t.Fatalf("stale bulk delete = %+v", got)
			}
			expectBulkDeleteLinks(t, db, rec.Id, 1)
			assertExplicitOrphanRows(t, db, rec, 1)
			if current, err := (&InboundService{}).GetInbound(inbound.Id); err != nil || current.Settings != inbound.Settings {
				t.Fatalf("stale fanout changed settings: %v", err)
			}
		})
	}
}

func TestBulkDeleteRejectsPreviousDatabaseGeneration(t *testing.T) {
	db := setupDeleteOrphans(t)
	if db.Name() != database.DialectSQLite {
		t.Skip("reopens the SQLite fixture")
	}
	rec := seedExplicitOrphan(t, db, "bulk-old-generation@fixture", "bulk-old-generation")
	inbound := linkBulkDeleteFixture(t, 41308, *rec.ToClient())
	locked := lockInbound(inbound.Id)
	unlock := sync.OnceFunc(locked.Unlock)
	defer unlock()
	planned := make(chan struct{})
	signal := sync.OnceFunc(func() { close(planned) })
	const hook = "test:bulk_delete_before_reopen"
	callback := db.Callback().Query()
	if err := callback.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "client_inbounds" && strings.Contains(tx.Statement.SQL.String(), "incarnation") {
			signal()
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = callback.Remove(hook) })
	done := make(chan bulkDeleteOutcome, 1)
	go func() {
		res, _, err := (&ClientService{}).BulkDelete(&InboundService{}, []string{rec.Email}, false)
		done <- bulkDeleteOutcome{res, err}
	}()
	awaitOrphanResult(t, planned)
	if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
		t.Fatal(err)
	}
	unlock()
	got := awaitOrphanResult(t, done)
	if got.err != nil || got.result.Deleted != 0 || got.result.SkippedCount != 1 ||
		got.result.Skipped[0].Reason != ErrDatabaseRestoring.Error() {
		t.Fatalf("stale generation delete = %+v", got)
	}
	expectBulkDeleteLinks(t, database.GetDB(), rec.Id, 1)
	assertExplicitOrphanRows(t, database.GetDB(), rec, 1)
}

func TestBulkDeleteRejectsSnapshotCapturedBeforeDetach(t *testing.T) {
	db := setupDeleteOrphans(t)
	fastID, fast := setupNodeRuntime(t)
	slow := &model.Node{Name: "blocked-bulk-node", Address: "127.0.0.1", Port: 2097, ApiToken: "tok", Enable: true, Status: "online"}
	if err := db.Create(slow).Error; err != nil {
		t.Fatal(err)
	}
	barrier := &bulkDeleteBarrierRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	runtime.GetManager().SetRuntimeOverride(slow.Id, barrier)
	target := seedExplicitOrphan(t, db, "stale-snapshot-target@fixture", "target")
	delayed := seedExplicitOrphan(t, db, "stale-snapshot-other@fixture", "delayed")
	survivor := seedExplicitOrphan(t, db, "stale-snapshot-survivor@fixture", "survivor")
	inbound := nodeInbound(t, fastID, 41309, []model.Client{*target.ToClient(), *survivor.ToClient()})
	sibling := nodeInbound(t, fastID, 41310, []model.Client{*survivor.ToClient()})
	nodeInbound(t, slow.Id, 41311, []model.Client{*delayed.ToClient()})
	var fastNode model.Node
	if err := db.First(&fastNode, fastID).Error; err != nil {
		t.Fatal(err)
	}
	fence := &NodeConfigFence{}
	authority, err := fence.Capture(t.Context(), &fastNode)
	if err != nil {
		t.Fatal(err)
	}
	move, err := ReadNodeMovePollStamp(t.Context(), fastID)
	if err != nil {
		t.Fatal(err)
	}
	observed := time.Now()
	oldInbound := *inbound
	oldInbound.OriginNodeGuid = fastNode.Guid
	oldInbound.ClientStats = []xray.ClientTraffic{
		{Email: target.Email, Up: 900, Enable: true},
		{Email: survivor.Email, Up: 70, Down: 80, Enable: true},
	}
	stale := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&oldInbound, sibling}}
	inbounds, svc := &InboundService{}, &ClientService{}
	poll := inbounds.BeginNodeOnlinePoll(fastID)
	unblock := sync.OnceFunc(func() { close(barrier.release) })
	done := make(chan struct{})
	var outcome bulkDeleteOutcome
	go func() {
		defer close(done)
		outcome.result, _, outcome.err = svc.BulkDelete(inbounds, []string{target.Email, delayed.Email}, false)
	}()
	defer func() { unblock(); <-done }()
	awaitOrphanResult(t, barrier.entered)
	waitForMaintenanceTest(t, func() bool {
		var count int64
		err := db.Model(&model.NodePendingClientDelete{}).Where("node_id = ? AND email = ?", fastID, target.Email).Count(&count).Error
		return err == nil && fast.deleteClient.Load() == 1 && count == 0
	})
	_, _, dirty, generation, err := (&NodeService{}).NodeSyncState(fastID)
	if err != nil || !dirty || generation == fastNode.ConfigDirtyAt {
		t.Fatalf("node generation after acknowledged detach: dirty=%t generation=%d err=%v", dirty, generation, err)
	}
	if err := (&NodeService{}).ClearNodeDirty(fastID, generation); err != nil {
		t.Fatal(err)
	}
	if changed, err := inbounds.MergeScheduledNodeTraffic(t.Context(), &fastNode, stale, poll, observed, move, authority, true, nil); err != nil || changed {
		t.Fatalf("pre-detach snapshot merged structure: changed=%t err=%v", changed, err)
	}
	expectBulkDeleteLinks(t, db, target.Id, 0)
	expectBulkDeleteLinks(t, db, survivor.Id, 2)
	if row := readTraffic(t, db, survivor.Email); row.Up != 70 || row.Down != 80 {
		t.Fatalf("survivor accounting = %+v", row)
	}
	unblock()
	awaitOrphanResult(t, done)
	if outcome.err != nil || outcome.result.Deleted != 2 || outcome.result.SkippedCount != 0 {
		t.Fatalf("bulk finalization after stale snapshot = %+v", outcome)
	}
	assertExplicitOrphanRows(t, db, target, 0)
	expectBulkDeleteLinks(t, db, survivor.Id, 2)
	var baseline model.NodeClientTraffic
	if err := db.Where("node_id = ? AND email = ?", fastID, survivor.Email).Take(&baseline).Error; err != nil ||
		baseline.Up != 70 || baseline.Down != 80 {
		t.Fatalf("surviving peer baseline = %+v, err=%v", baseline, err)
	}
}

func TestBulkDeleteDirectMembershipPostgres(t *testing.T) {
	for _, insertFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("insert_first_%t", insertFirst), func(t *testing.T) {
			db := setupDeleteOrphans(t)
			if db.Name() != database.DialectPostgres {
				t.Skip("requires concurrent PostgreSQL parent and membership locking")
			}
			rec := seedExplicitOrphan(t, db, "bulk-direct-lock@fixture", "bulk-direct")
			inbound := orphanFixtureInbound(t, db, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			waitForLock := func(pattern string) {
				t.Helper()
				for {
					var waiting bool
					if err := db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
						WHERE datname = current_database() AND wait_event_type = 'Lock'
						AND query LIKE ?)`, pattern).Scan(&waiting).Error; err != nil {
						t.Fatal(err)
					}
					if waiting {
						return
					}
				}
			}
			const sqlInsert = "INSERT INTO client_inbounds (client_id, inbound_id) VALUES (?, ?)"
			startDelete := func() <-chan bulkDeleteOutcome {
				done := make(chan bulkDeleteOutcome, 1)
				go func() {
					res, _, err := (&ClientService{}).BulkDelete(&InboundService{}, []string{rec.Email}, false)
					done <- bulkDeleteOutcome{res, err}
				}()
				return done
			}
			if insertFirst {
				tx := db.WithContext(ctx).Begin()
				defer tx.Rollback()
				if err := tx.Exec(sqlInsert, rec.Id, inbound.Id).Error; err != nil {
					t.Fatal(err)
				}
				done := startDelete()
				waitForLock(`%"clients"%FOR UPDATE%`)
				if err := tx.Commit().Error; err != nil {
					t.Fatal(err)
				}
				got := awaitOrphanResult(t, done)
				if got.err != nil || got.result.Deleted != 0 || got.result.SkippedCount != 1 {
					t.Fatalf("direct attach first = %+v", got)
				}
				expectBulkDeleteLinks(t, db, rec.Id, 1)
				assertExplicitOrphanRows(t, db, rec, 1)
				return
			}
			locked, proceed := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(proceed) })
			defer unblock()
			const hook = "test:bulk_delete_holds_parent_lock"
			callback := db.Callback().Delete()
			if err := callback.Before("gorm:delete").Register(hook, func(tx *gorm.DB) {
				if tx.Statement.Table == "clients" && tx.Error == nil {
					close(locked)
					select {
					case <-proceed:
					case <-ctx.Done():
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = callback.Remove(hook) })
			done := startDelete()
			awaitOrphanResult(t, locked)
			inserted := make(chan error, 1)
			go func() { inserted <- db.WithContext(ctx).Exec(sqlInsert, rec.Id, inbound.Id).Error }()
			waitForLock("INSERT INTO client_inbounds%")
			unblock()
			got := awaitOrphanResult(t, done)
			if got.err != nil || got.result.Deleted != 1 || got.result.SkippedCount != 0 {
				t.Fatalf("delete first = %+v", got)
			}
			if err := awaitOrphanResult(t, inserted); err == nil || !strings.Contains(err.Error(), "membership has no owner") {
				t.Fatalf("direct attach after deletion = %v", err)
			}
			expectBulkDeleteLinks(t, db, rec.Id, 0)
			assertExplicitOrphanRows(t, db, rec, 0)
		})
	}
}
