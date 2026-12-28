package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func setupDeleteOrphans(t *testing.T) *gorm.DB {
	t.Helper()
	release, err := testpg.IsolatePackage("explicit_orphan_cleanup")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	setupBulkDB(t)
	resetTrafficWriterForTest(t)
	StartTrafficWriter()
	return database.GetDB()
}

func seedExplicitOrphan(t *testing.T, db *gorm.DB, email, subID string) model.ClientRecord {
	t.Helper()
	client := model.ClientRecord{
		Email: email, SubID: subID, UUID: "01234567-0123-4123-8123-0123456789ab",
		Enable: true, Group: "orphan-fixture",
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&xray.ClientTraffic{Email: email, Enable: true, Up: 70, Down: 80},
		&model.ClientExternalLink{ClientId: client.Id, Kind: model.ExternalLinkKindLink, Value: "vless://fixture"},
		&model.InboundClientIps{ClientEmail: email, Ips: "[]"},
		&model.NodeClientIp{Email: email, NodeGuid: "fixture", Ips: "[]"},
		&model.ClientGlobalTraffic{Email: email, MasterGuid: "fixture", Up: 33},
		&model.NodeClientTraffic{Email: email, NodeId: 7, Up: 29},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { withdrawClientTombstones(email) })
	return client
}

func assertExplicitOrphanRows(t *testing.T, db *gorm.DB, client model.ClientRecord, want int64) {
	t.Helper()
	for _, query := range []*gorm.DB{
		db.Model(&model.ClientRecord{}).Where("id = ?", client.Id),
		db.Model(&xray.ClientTraffic{}).Where("email = ?", client.Email),
		db.Model(&model.ClientExternalLink{}).Where("client_id = ?", client.Id),
		db.Model(&model.InboundClientIps{}).Where("client_email = ?", client.Email),
		db.Model(&model.NodeClientIp{}).Where("email = ?", client.Email),
		db.Model(&model.ClientGlobalTraffic{}).Where("email = ?", client.Email),
		db.Model(&model.NodeClientTraffic{}).Where("email = ?", client.Email),
	} {
		var count int64
		if err := query.Count(&count).Error; err != nil || count != want {
			t.Fatalf("client %s: dependent rows = %d, want %d, err=%v (SQL: %s)", client.Email, count, want, err, query.Statement.SQL.String())
		}
	}
}

func orphanFixtureInbound(t *testing.T, db *gorm.DB, nodeID *int) *model.Inbound {
	t.Helper()
	inbound := &model.Inbound{
		UserId: 1, Tag: "orphan-probe", Port: 18302, Enable: true,
		Protocol: model.VLESS, NodeID: nodeID, Settings: `{"clients":[],"decryption":"none"}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	return inbound
}

func pauseOrphanWriter(t *testing.T) func() {
	t.Helper()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() { unblock(); <-done })
	go func() {
		defer close(done)
		_ = submitTrafficWrite(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	awaitOrphanResult(t, entered)
	return unblock
}

func awaitOrphanQueue(t *testing.T, count int) {
	t.Helper()
	limit := time.Now().Add(4 * time.Second)
	for trafficWriterQueueLen() < count {
		if time.Now().After(limit) {
			t.Fatalf("writer queue did not reach %d", count)
		}
		goruntime.Gosched()
	}
}

func awaitOrphanResult[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(8 * time.Second):
		t.Fatal("orphan mutation did not complete")
		var zero T
		return zero
	}
}

type orphanCleanupResult struct {
	deleted int
	err     error
}

func startOrphanCleanup(ctx context.Context, svc *ClientService) <-chan orphanCleanupResult {
	done := make(chan orphanCleanupResult, 1)
	go func() {
		deleted, err := svc.DeleteOrphansContext(ctx)
		done <- orphanCleanupResult{deleted, err}
	}()
	return done
}

func TestDeleteOrphansLinearizesWithAttach(t *testing.T) {
	t.Run("attach first", func(t *testing.T) {
		db := setupDeleteOrphans(t)
		mgr := useTestRuntimeManager(t)
		rt := &recordingBatchRuntime{}
		mgr.SetLocalRuntimeOverride(rt)
		inbound := orphanFixtureInbound(t, db, nil)
		svc := &ClientService{}
		survivor := seedExplicitOrphan(t, db, "attach-first@fixture", "shared-sub")
		deleted := seedExplicitOrphan(t, db, "orphan@fixture", "  shared-sub ")
		unique := seedExplicitOrphan(t, db, "unowned-sub@fixture", "unowned-sub")
		for _, subID := range []string{"shared-sub", "unowned-sub"} {
			if err := db.Create(&model.ClientHwid{SubID: subID, HwidHash: subID}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Create(&model.ClientGroup{Name: survivor.Group, ResetUp: 100, ResetDown: 120}).Error; err != nil {
			t.Fatal(err)
		}
		for _, pending := range []any{
			&model.NodePendingReset{NodeId: 7, Email: deleted.Email},
			&model.NodePendingClientDelete{NodeId: 7, Email: deleted.Email, ClientId: deleted.Id, Generation: "fixture"},
			&model.NodePendingDepletion{NodeID: 7, Email: deleted.Email},
		} {
			if err := db.Create(pending).Error; err != nil {
				t.Fatal(err)
			}
		}
		release := pauseOrphanWriter(t)
		attached := make(chan error, 1)
		go func() { _, err := svc.Attach(&InboundService{}, survivor.Id, []int{inbound.Id}); attached <- err }()
		awaitOrphanQueue(t, 1)
		cleanup := startOrphanCleanup(t.Context(), svc)
		awaitOrphanQueue(t, 2)
		release()
		if err := awaitOrphanResult(t, attached); err != nil {
			t.Fatal(err)
		}
		if got := awaitOrphanResult(t, cleanup); got.err != nil || got.deleted != 2 {
			t.Fatalf("cleanup = %+v, want two committed deletes", got)
		}
		assertExplicitOrphanRows(t, db, survivor, 1)
		assertExplicitOrphanRows(t, db, deleted, 0)
		assertExplicitOrphanRows(t, db, unique, 0)
		if got := readTraffic(t, db, survivor.Email); got.Up != 70 || got.Down != 80 {
			t.Fatalf("attach or cleanup changed existing traffic: %+v", got)
		}
		if ids, err := svc.GetInboundIdsForRecord(survivor.Id); err != nil || len(ids) != 1 || ids[0] != inbound.Id {
			t.Fatalf("membership=%v err=%v", ids, err)
		}
		if got, err := (&InboundService{}).GetInbound(inbound.Id); err != nil || !strings.Contains(got.Settings, survivor.Email) {
			t.Fatalf("surviving inbound settings=%+v err=%v", got, err)
		}
		if len(rt.addedEmails) != 1 || rt.addedEmails[0] != survivor.Email || isClientEmailTombstoned(survivor.Email) ||
			!isClientEmailTombstoned(deleted.Email) {
			t.Fatalf("runtime or tombstone state did not follow committed writes: %v", rt.addedEmails)
		}
		var hwids []string
		if err := db.Model(&model.ClientHwid{}).Pluck("sub_id", &hwids).Error; err != nil || len(hwids) != 1 || hwids[0] != "shared-sub" {
			t.Fatalf("HWIDs = %v err=%v", hwids, err)
		}
		var group model.ClientGroup
		if err := db.Where("name = ?", survivor.Group).Take(&group).Error; err != nil || group.ResetUp != -40 || group.ResetDown != -40 {
			t.Fatalf("group baseline = %+v err=%v", group, err)
		}
		for _, pending := range []any{&model.NodePendingReset{}, &model.NodePendingClientDelete{}, &model.NodePendingDepletion{}} {
			var count int64
			if err := db.Model(pending).Where("email = ?", deleted.Email).Count(&count).Error; err != nil || count != 1 {
				t.Fatalf("lost pending %T: count=%d err=%v", pending, count, err)
			}
		}
		if err := (&InboundService{}).AcceptGlobalTraffic("delayed", []*xray.ClientTraffic{{Email: deleted.Email, Up: 999}}); err != nil {
			t.Fatal(err)
		}
		assertExplicitOrphanRows(t, db, deleted, 0)
	})

	for _, mode := range []string{"local", "remote", "reused-id", "changed-sub-id"} {
		t.Run(mode, func(t *testing.T) {
			db := setupDeleteOrphans(t)
			mgr := useTestRuntimeManager(t)
			rt := &recordingBatchRuntime{}
			mgr.SetLocalRuntimeOverride(rt)
			var nodeID *int
			if mode == "remote" {
				node := &model.Node{Name: "edge", Address: "127.0.0.1", Port: 2100, Enable: true, Status: "online"}
				if err := db.Create(node).Error; err != nil {
					t.Fatal(err)
				}
				mgr.SetRuntimeOverride(node.Id, rt)
				nodeID = &node.Id
			}
			inbound := orphanFixtureInbound(t, db, nodeID)
			rec := seedExplicitOrphan(t, db, "cleanup-first-"+mode+"@fixture", "original-sub")
			if mode == "reused-id" {
				if err := db.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).UpdateColumn("created_at", 0).Error; err != nil {
					t.Fatal(err)
				}
			}
			svc := &ClientService{}
			release := pauseOrphanWriter(t)
			var cleanup <-chan orphanCleanupResult
			queued := 0
			if mode != "changed-sub-id" {
				cleanup = startOrphanCleanup(t.Context(), svc)
				queued++
				awaitOrphanQueue(t, queued)
			}
			var change <-chan error
			if mode == "reused-id" || mode == "changed-sub-id" {
				done := make(chan error, 1)
				change = done
				go func() {
					done <- runSerializedTx(func(tx *gorm.DB) error {
						if mode == "changed-sub-id" {
							return tx.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).UpdateColumn("sub_id", "new-sub").Error
						}
						other := rec
						if err := tx.Create(&other).Error; err != nil {
							return err
						}
						return tx.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).UpdateColumn("created_at", 0).Error
					})
				}()
				queued++
				awaitOrphanQueue(t, queued)
			}
			attach := make(chan error, 1)
			go func() {
				var err error
				if mode == "remote" {
					_, err = svc.AttachByEmail(&InboundService{}, rec.Email, []int{inbound.Id})
				} else {
					_, err = svc.Attach(&InboundService{}, rec.Id, []int{inbound.Id})
				}
				attach <- err
			}()
			awaitOrphanQueue(t, queued+1)
			release()
			if cleanup != nil {
				if got := awaitOrphanResult(t, cleanup); got.err != nil || got.deleted != 1 {
					t.Fatalf("cleanup = %+v", got)
				}
			}
			if change != nil {
				if err := awaitOrphanResult(t, change); err != nil {
					t.Fatal(err)
				}
			}
			if err := awaitOrphanResult(t, attach); !errors.Is(err, errClientAttachChanged) {
				t.Fatalf("stale attach error = %v", err)
			}
			if got, err := (&InboundService{}).GetInbound(inbound.Id); err != nil || got.Settings != inbound.Settings || len(rt.addedEmails) != 0 {
				t.Fatalf("stale attach touched the runtime or inbound: %+v %v", got, err)
			}
			if ids, err := svc.GetInboundIdsForRecord(rec.Id); err != nil || len(ids) != 0 {
				t.Fatalf("stale attach committed memberships: %v, %v", ids, err)
			}
			if mode == "remote" {
				var node model.Node
				if err := db.Take(&node, *nodeID).Error; err != nil || node.ConfigDirty {
					t.Fatalf("stale attach advanced the node config: %+v %v", node, err)
				}
			}
			if mode == "local" || mode == "remote" {
				assertExplicitOrphanRows(t, db, rec, 0)
				if _, err := svc.Create(&InboundService{}, &ClientCreatePayload{Client: *rec.ToClient(), InboundIds: []int{inbound.Id}}); err != nil {
					t.Fatal(err)
				}
				if isClientEmailTombstoned(rec.Email) {
					t.Fatal("intentional create left the deleted identity's tombstone")
				}
			} else {
				stored, err := svc.GetByID(rec.Id)
				if err != nil || stored.UUID != rec.UUID || mode == "changed-sub-id" && stored.SubID != "new-sub" || mode == "reused-id" && stored.CreatedAt != 0 {
					t.Fatalf("replacement was overwritten: %+v %v", stored, err)
				}
			}
		})
	}
}

func TestDeleteOrphansTransactionalEffects(t *testing.T) {
	db := setupDeleteOrphans(t)
	svc := &ClientService{}
	old := seedExplicitOrphan(t, db, "already-tombstoned@fixture", "fixture-old")
	rec := seedExplicitOrphan(t, db, "rollback@fixture", "fixture-rollback")
	tombstoneClientEmails([]string{old.Email})
	if err := db.Create(&model.ClientHwid{SubID: rec.SubID, HwidHash: "fixture"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientGroup{Name: old.Group, ResetUp: 100, ResetDown: 120}).Error; err != nil {
		t.Fatal(err)
	}
	assertRolledBack := func() {
		t.Helper()
		assertExplicitOrphanRows(t, db, old, 1)
		assertExplicitOrphanRows(t, db, rec, 1)
		var hwid model.ClientHwid
		if err := db.Where("sub_id = ?", rec.SubID).Take(&hwid).Error; err != nil {
			t.Fatal(err)
		}
		var group model.ClientGroup
		if err := db.Where("name = ?", old.Group).Take(&group).Error; err != nil || group.ResetUp != 100 || group.ResetDown != 120 {
			t.Fatalf("group baseline leaked through rollback: %+v %v", group, err)
		}
		if isClientEmailTombstoned(rec.Email) || !isClientEmailTombstoned(old.Email) {
			t.Fatal("rolled-back cleanup changed a tombstone")
		}
	}
	injected := errors.New("injected late delete failure")
	const hook = "test:orphan_cancel_or_rollback"
	callback := db.Callback().Delete()
	if err := callback.After("gorm:delete").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "node_client_traffics" {
			tx.AddError(injected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if deleted, err := svc.DeleteOrphans(); deleted != 0 || !errors.Is(err, injected) {
		t.Fatalf("rollback = %d, %v", deleted, err)
	}
	if err := callback.Remove(hook); err != nil {
		t.Fatal(err)
	}
	assertRolledBack()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if deleted, err := svc.DeleteOrphansContext(canceled); deleted != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled cleanup = %d, %v", deleted, err)
	}
	release := pauseOrphanWriter(t)
	queued, cancelQueued := context.WithCancel(t.Context())
	defer cancelQueued()
	waiting := startOrphanCleanup(queued, svc)
	awaitOrphanQueue(t, 1)
	cancelQueued()
	if got := awaitOrphanResult(t, waiting); got.deleted != 0 || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("queued cancellation = %+v", got)
	}
	release()

	during, cancelDuring := context.WithCancel(t.Context())
	defer cancelDuring()
	if err := callback.After("gorm:delete").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "client_external_links" {
			cancelDuring()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if deleted, err := svc.DeleteOrphansContext(during); deleted != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("transaction cancellation = %d, %v", deleted, err)
	}
	if err := callback.Remove(hook); err != nil {
		t.Fatal(err)
	}
	assertRolledBack()

	after, cancelAfter := context.WithCancel(t.Context())
	defer cancelAfter()
	unregister := RegisterSubDataInvalidator(cancelAfter)
	defer unregister()
	if deleted, err := svc.DeleteOrphansContext(after); deleted != 2 || err != nil || after.Err() != context.Canceled {
		t.Fatalf("cancellation after commit = %d, %v, context=%v", deleted, err, after.Err())
	}
	assertExplicitOrphanRows(t, db, rec, 0)
	if !isClientEmailTombstoned(rec.Email) {
		t.Fatal("successful deletion did not publish its tombstone")
	}
	inbound := orphanFixtureInbound(t, db, nil)
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error; err == nil {
		t.Fatal("direct SQL membership outlived its deleted owner")
	}
}

func TestDeleteOrphansRejectsAttachFromPreviousDatabaseGeneration(t *testing.T) {
	db := setupDeleteOrphans(t)
	useTestRuntimeManager(t)
	svc := &ClientService{}
	inbound := orphanFixtureInbound(t, db, nil)
	rec := seedExplicitOrphan(t, db, "before-reopen@fixture", "fixture")
	const hook = "test:orphan_attach_before_reopen"
	read, proceed := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	defer unblock()
	if err := db.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "clients" {
			if row, ok := tx.Statement.Dest.(*model.ClientRecord); ok && row.Id == rec.Id {
				close(read)
				<-proceed
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	attached := make(chan error, 1)
	go func() { _, err := svc.Attach(&InboundService{}, rec.Id, []int{inbound.Id}); attached <- err }()
	awaitOrphanResult(t, read)
	if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := awaitOrphanResult(t, attached); !errors.Is(err, ErrDatabaseRestoring) {
		t.Fatalf("stale attach after reopen error = %v", err)
	}
	assertExplicitOrphanRows(t, database.GetDB(), rec, 1)
	if ids, err := svc.GetInboundIdsForRecord(rec.Id); err != nil || len(ids) != 0 {
		t.Fatalf("reopened client attachments = %v, err=%v", ids, err)
	}
}

func TestDeleteOrphansLocksAgainstDirectMembershipInsert(t *testing.T) {
	db := setupDeleteOrphans(t)
	if db.Name() != database.DialectPostgres {
		t.Skip("requires PostgreSQL's concurrent key and row locking")
	}
	inbound := orphanFixtureInbound(t, db, nil)
	rec := seedExplicitOrphan(t, db, "direct-attach@fixture", "fixture")
	tx := db.Begin()
	defer tx.Rollback()
	if err := tx.Exec("INSERT INTO client_inbounds (client_id, inbound_id) VALUES (?, ?)", rec.Id, inbound.Id).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := startOrphanCleanup(ctx, &ClientService{})
	for {
		var waiting bool
		if err := db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			AND query LIKE '%client_inbounds%' AND query LIKE '%FOR UPDATE%')`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if got := awaitOrphanResult(t, done); got.deleted != 0 || got.err != nil {
		t.Fatalf("cleanup deleted client whose locked membership committed: %+v", got)
	}
	assertExplicitOrphanRows(t, db, rec, 1)
}

func TestDeleteOrphansScale(t *testing.T) {
	db := setupDeleteOrphans(t)
	useTestRuntimeManager(t)
	inbound := orphanFixtureInbound(t, db, nil)
	survivor := seedExplicitOrphan(t, db, "scale-survivor@fixture", "scale-survivor")
	if err := db.Create(&model.ClientInbound{ClientId: survivor.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	const size = 5031
	records := make([]model.ClientRecord, size)
	emails := make([]string, size)
	for i := range records {
		records[i] = model.ClientRecord{Email: fmt.Sprintf("scale-%05d@fixture", i), SubID: fmt.Sprintf("sub-%05d", i)}
		emails[i] = records[i].Email
	}
	t.Cleanup(func() { withdrawClientTombstones(emails...) })
	if err := db.CreateInBatches(records, 150).Error; err != nil {
		t.Fatal(err)
	}
	traffic := make([]xray.ClientTraffic, 140)
	for i := range traffic {
		traffic[i] = xray.ClientTraffic{Email: records[i].Email, Up: int64(i + 1)}
	}
	if err := db.CreateInBatches(traffic, 150).Error; err != nil {
		t.Fatal(err)
	}
	const hook = "test:orphan_delete_batch_size"
	callback := db.Callback().Delete()
	entered, proceed := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	defer unblock()
	firstBatch := sync.OnceFunc(func() { close(entered); <-proceed })
	if err := callback.After("gorm:delete").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "clients" && tx.Error == nil {
			if tx.RowsAffected > sqlInChunk {
				tx.AddError(fmt.Errorf("unbounded client delete: %d", tx.RowsAffected))
			}
			firstBatch()
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = callback.Remove(hook) })
	start := time.Now()
	svc := &ClientService{}
	cleanup := startOrphanCleanup(t.Context(), svc)
	awaitOrphanResult(t, entered)
	const added = "scale-foreground@fixture"
	type result struct {
		elapsed time.Duration
		err     error
	}
	foreground, accounting := make(chan result, 1), make(chan result, 1)
	go func() {
		start := time.Now()
		_, err := svc.Create(&InboundService{}, &ClientCreatePayload{Client: model.Client{Email: added, Enable: true}, InboundIds: []int{inbound.Id}})
		foreground <- result{time.Since(start), err}
	}()
	go func() {
		start := time.Now()
		err := (&InboundService{}).AcceptGlobalTraffic("scale-peer", []*xray.ClientTraffic{{Email: survivor.Email, Up: 123}})
		accounting <- result{time.Since(start), err}
	}()
	awaitOrphanQueue(t, 2)
	unblock()
	if got := awaitOrphanResult(t, cleanup); got.err != nil || got.deleted != size {
		t.Fatalf("cleanup=%+v want=%d", got, size)
	}
	t.Logf("%d candidates removed in %s", size, time.Since(start))
	for label, ch := range map[string]<-chan result{"foreground create": foreground, "accounting": accounting} {
		got := awaitOrphanResult(t, ch)
		if got.err != nil {
			t.Fatalf("%s after cleanup: %v", label, got.err)
		}
		t.Logf("%s completed in %s including writer wait", label, got.elapsed)
	}
	if _, err := svc.GetRecordByEmail(nil, added); err != nil {
		t.Fatal(err)
	}
	var global model.ClientGlobalTraffic
	if err := db.Where("master_guid = ? AND email = ?", "scale-peer", survivor.Email).Take(&global).Error; err != nil || global.Up != 123 {
		t.Fatalf("queued accounting was lost: %+v %v", global, err)
	}
	if err := db.Where("master_guid = ?", "scale-peer").Delete(&model.ClientGlobalTraffic{}).Error; err != nil {
		t.Fatal(err)
	}
	assertExplicitOrphanRows(t, db, survivor, 1)
}
