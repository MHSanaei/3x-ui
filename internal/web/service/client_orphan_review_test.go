package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

func TestClientMembershipOwnerGuardReopen(t *testing.T) {
	db := setupDeleteOrphans(t)
	inbound := orphanFixtureInbound(t, db, nil)
	owners := []model.ClientRecord{{Email: "historical-owner@fixture"}, {Email: "retained-owner@fixture"}}
	if err := db.Create(&owners).Error; err != nil {
		t.Fatal(err)
	}
	for _, owner := range owners {
		if err := db.Create(&model.ClientInbound{ClientId: owner.Id, InboundId: inbound.Id}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Delete(&owners[0]).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	var count int64
	if err := db.Model(&model.ClientInbound{}).Where("inbound_id = ?", inbound.Id).Count(&count).Error; err != nil || count != 2 {
		t.Fatalf("reopen changed historical memberships: count=%d err=%v", count, err)
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO client_inbounds (client_id, inbound_id) VALUES (?, ?)", []any{owners[0].Id, inbound.Id + 1}},
		{"UPDATE client_inbounds SET client_id = ? WHERE client_id = ? AND inbound_id = ?", []any{owners[0].Id, owners[1].Id, inbound.Id}},
	} {
		if err := db.Exec(stmt.sql, stmt.args...).Error; err == nil || !strings.Contains(err.Error(), "membership has no owner") {
			t.Fatalf("unexpected owner guard result: %v", err)
		}
	}
}

func TestDeleteOrphansRejectsDirectInsertAfterCleanupWins(t *testing.T) {
	db := setupDeleteOrphans(t)
	if db.Name() != database.DialectPostgres {
		t.Skip("requires concurrent PostgreSQL key and row locking")
	}
	inbound := orphanFixtureInbound(t, db, nil)
	rec := seedExplicitOrphan(t, db, "blocked-direct-attach@fixture", "fixture")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	deleted, proceed := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	defer unblock()
	const hook = "test:orphan_holds_owner_lock"
	if err := db.Callback().Delete().After("gorm:delete").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "clients" && tx.RowsAffected == 1 && tx.Error == nil {
			close(deleted)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Delete().Remove(hook) })
	cleanup := startOrphanCleanup(ctx, &ClientService{})
	awaitOrphanResult(t, deleted)
	attach := make(chan error, 1)
	go func() {
		attach <- db.WithContext(ctx).Exec("INSERT INTO client_inbounds (client_id, inbound_id) VALUES (?, ?)", rec.Id, inbound.Id).Error
	}()
	for {
		var waiting bool
		if err := db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			AND query LIKE 'INSERT INTO client_inbounds%')`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
	}
	unblock()
	if got := awaitOrphanResult(t, cleanup); got.err != nil || got.deleted != 1 {
		t.Fatalf("cleanup = %+v", got)
	}
	if err := awaitOrphanResult(t, attach); err == nil || !strings.Contains(err.Error(), "membership has no owner") {
		t.Fatalf("waiting insert against deleted owner: %v", err)
	}
	assertExplicitOrphanRows(t, db, rec, 0)
}

func TestDeleteOrphansFencesQueuedGlobalTraffic(t *testing.T) {
	db := setupDeleteOrphans(t)
	const email = "queued-global@fixture"
	rec := seedExplicitOrphan(t, db, email, "original")
	svc := &ClientService{}
	inbounds := &InboundService{}
	release := pauseOrphanWriter(t)
	global := make(chan error, 1)
	go func() {
		global <- inbounds.AcceptGlobalTraffic("peer", []*xray.ClientTraffic{{Email: email, Up: 999}})
	}()
	awaitOrphanQueue(t, 1)
	cleanup := startOrphanCleanup(t.Context(), svc)
	awaitOrphanQueue(t, 2)
	recreate := make(chan error, 1)
	go func() {
		recreate <- runSerializedTx(func(tx *gorm.DB) error {
			replacement := rec
			replacement.SubID = "replacement"
			if err := tx.Create(&replacement).Error; err != nil {
				return err
			}
			return tx.Create(&xray.ClientTraffic{Email: email, Up: 13}).Error
		})
	}()
	awaitOrphanQueue(t, 3)
	release()
	if got := awaitOrphanResult(t, cleanup); got.err != nil || got.deleted != 1 {
		t.Fatalf("cleanup = %+v", got)
	}
	if err := awaitOrphanResult(t, recreate); err != nil {
		t.Fatal(err)
	}
	if err := awaitOrphanResult(t, global); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&model.ClientGlobalTraffic{}).Where("email = ?", email).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("queued traffic reached replacement: count=%d err=%v", count, err)
	}
	if err := inbounds.AcceptGlobalTraffic("peer", []*xray.ClientTraffic{{Email: email, Up: 27}}); err != nil {
		t.Fatal(err)
	}
	var row model.ClientGlobalTraffic
	if err := db.Where("email = ?", email).Take(&row).Error; err != nil || row.Up != 27 {
		t.Fatalf("replacement's current traffic = %+v err=%v", row, err)
	}
}

func TestDeleteOrphansFencesStaleBulkAttachment(t *testing.T) {
	testOrphanCleanupFencesStaleAttachment(t, func(ctx context.Context) <-chan orphanCleanupResult {
		return startOrphanCleanup(ctx, &ClientService{})
	}, false, "bulk", "selection")
}

func TestReapSyncOrphansFencesStaleAttachment(t *testing.T) {
	testOrphanCleanupFencesStaleAttachment(t, startSyncOrphanReaper, true, "single", "bulk", "selection")
}

func testOrphanCleanupFencesStaleAttachment(t *testing.T, startCleanup func(context.Context) <-chan orphanCleanupResult, marked bool, modes ...string) {
	t.Helper()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			db := setupDeleteOrphans(t)
			rt := &recordingBatchRuntime{}
			useTestRuntimeManager(t).SetLocalRuntimeOverride(rt)
			inbound := orphanFixtureInbound(t, db, nil)
			rec := seedExplicitOrphan(t, db, "stale-bulk@fixture", "fixture")
			if marked {
				backdateOrphanMark(t, db, rec.Email)
			}
			svc := &ClientService{}
			inbounds := &InboundService{}
			release := pauseOrphanWriter(t)
			cleanup := startCleanup(t.Context())
			awaitOrphanQueue(t, 1)
			recreate := make(chan error, 1)
			go func() {
				recreate <- runSerializedTx(func(tx *gorm.DB) error {
					replacement := rec
					replacement.Comment = "replacement"
					return tx.Create(&replacement).Error
				})
			}()
			awaitOrphanQueue(t, 2)
			attached := make(chan error, 1)
			go func() {
				var err error
				switch mode {
				case "single":
					_, err = svc.Attach(inbounds, rec.Id, []int{inbound.Id})
				case "selection":
					_, _, err = svc.BulkAttachSelection(t.Context(), inbounds, []int{inbound.Id}, AttachSelection{
						Mode: "explicit", ClientIDs: []int{rec.Id},
					})
				case "bulk":
					_, _, err = svc.BulkAttach(inbounds, []string{rec.Email}, []int{inbound.Id})
				}
				attached <- err
			}()
			awaitOrphanQueue(t, 3)
			release()
			if got := awaitOrphanResult(t, cleanup); got.err != nil || got.deleted != 1 {
				t.Fatalf("cleanup = %+v", got)
			}
			if err := awaitOrphanResult(t, recreate); err != nil {
				t.Fatal(err)
			}
			if err := awaitOrphanResult(t, attached); !errors.Is(err, errClientAttachChanged) {
				t.Fatalf("stale attach = %v", err)
			}
			if got, err := svc.GetByID(rec.Id); err != nil || got.Comment != "replacement" {
				t.Fatalf("replacement overwritten: %+v %v", got, err)
			}
			if ids, err := svc.GetInboundIdsForRecord(rec.Id); err != nil || len(ids) != 0 || len(rt.addedEmails) != 0 {
				t.Fatalf("stale attach reached the inbound: %v %v %v", ids, rt.addedEmails, err)
			}
		})
	}
}

type reviewAttachRuntime struct {
	fakeNodeRuntime
	added chan model.Client
}

func (r *reviewAttachRuntime) AddClient(_ context.Context, _ *model.Inbound, client model.Client) (runtime.ClientApplyResult, error) {
	r.added <- client
	return runtime.ClientApplyResult{}, nil
}

func TestBulkAttachFanoutBindsLegacyIdentity(t *testing.T) {
	for _, edit := range []bool{false, true} {
		t.Run(fmt.Sprintf("interleaved_edit_%t", edit), func(t *testing.T) {
			db := setupDeleteOrphans(t)
			mgr := useTestRuntimeManager(t)
			targets := make([]int, 0, 2)
			added := make([]chan model.Client, 0, 2)
			for i := range 2 {
				node := &model.Node{Name: fmt.Sprintf("attach-%d", i), Address: "127.0.0.1", Port: 20100 + i, Enable: true, Status: "online"}
				if err := db.Create(node).Error; err != nil {
					t.Fatal(err)
				}
				inbound := durableTestInbound(&node.Id, fmt.Sprintf("attach-inbound-%d", i), 18310+i)
				inbound.Protocol, inbound.OriginNodeGuid = model.Trojan, "reported"
				if err := db.Create(inbound).Error; err != nil {
					t.Fatal(err)
				}
				rt := &reviewAttachRuntime{added: make(chan model.Client, 1)}
				mgr.SetRuntimeOverride(node.Id, rt)
				targets = append(targets, inbound.Id)
				added = append(added, rt.added)
			}
			rec := seedExplicitOrphan(t, db, "legacy-fanout@fixture", "")
			if err := db.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).
				UpdateColumn("created_at", 0).Error; err != nil {
				t.Fatal(err)
			}
			lock := lockInbound(targets[1])
			release := sync.OnceFunc(lock.Unlock)
			defer release()
			type outcome struct {
				result *BulkAttachResult
				err    error
			}
			done := make(chan outcome, 1)
			svc := &ClientService{}
			go func() {
				result, _, err := svc.BulkAttach(&InboundService{}, []string{rec.Email}, targets)
				done <- outcome{result, err}
			}()
			first := awaitOrphanResult(t, added[0])
			if first.SubID == "" || first.Password == "" || first.CreatedAt == 0 {
				t.Fatalf("first push did not carry the filled legacy identity")
			}
			if edit {
				if err := runSerializedTx(func(tx *gorm.DB) error {
					return tx.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Update("comment", "interleaved edit").Error
				}); err != nil {
					t.Fatal(err)
				}
			}
			release()
			got := awaitOrphanResult(t, done)
			if got.err != nil {
				t.Fatal(got.err)
			}
			if edit {
				if len(got.result.Attached) != 1 || len(got.result.Errors) != 1 || !strings.Contains(got.result.Errors[0], errClientAttachChanged.Error()) {
					t.Fatalf("expected partial success after independent edit: %+v", got.result)
				}
				select {
				case <-added[1]:
					t.Fatal("stale second attachment reached the runtime")
				default:
				}
			} else {
				if len(got.result.Attached) != 2 || len(got.result.Errors) != 0 {
					t.Fatalf("expected both legacy targets to attach: %+v", got.result)
				}
				second := awaitOrphanResult(t, added[1])
				if first.SubID != second.SubID || first.Password != second.Password || first.CreatedAt != second.CreatedAt {
					t.Fatal("fanout changed the client's legacy identity between targets")
				}
			}
			stored, err := svc.GetByID(rec.Id)
			if err != nil || stored.SubID != first.SubID || stored.Password != first.Password || edit && stored.Comment != "interleaved edit" {
				t.Fatalf("canonical attached identity did not survive: %v", err)
			}
		})
	}
}

func TestBulkAttachFanoutPreservesTunnelOwnership(t *testing.T) {
	db := setupDeleteOrphans(t)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(&recordingBatchRuntime{})
	var targets []int
	for i := range 2 {
		settings := fmt.Sprintf(`{"secretKey":%q,"subnetIp":"10.100.%d.0","subnetCidr":24,"clients":[]}`, wgTestSecretKey(), i+1)
		targets = append(targets, mkInbound(t, 18442+i, model.WireGuard, settings).Id)
	}
	rec := &model.ClientRecord{
		Email: "tunnel-fanout@fixture", Enable: true,
		WireguardDevices: []model.WireguardDevice{{Name: "legacy device", Enable: true}},
	}
	if err := db.Create(rec).Error; err != nil {
		t.Fatal(err)
	}
	svc := &ClientService{}
	inbounds := &InboundService{}
	result, _, err := svc.BulkAttach(inbounds, []string{rec.Email}, targets)
	if err != nil || len(result.Attached) != 2 || len(result.Errors) != 0 {
		t.Fatalf("failed to attach both tunnels: %+v %v", result, err)
	}
	load := func(id int) model.Client {
		t.Helper()
		ib, err := inbounds.GetInbound(id)
		if err != nil {
			t.Fatal(err)
		}
		clients, err := inbounds.GetClients(ib)
		if err != nil || len(clients) != 1 || len(clients[0].WireguardDevices) != 1 {
			t.Fatalf("invalid attached tunnel %d: %v", id, err)
		}
		return clients[0]
	}
	first, second := load(targets[0]), load(targets[1])
	if first.SubID == "" || first.SubID != second.SubID ||
		first.PublicKey == "" || first.PublicKey != second.PublicKey ||
		first.WireguardDevices[0].Id != second.WireguardDevices[0].Id ||
		first.WireguardDevices[0].PublicKey != second.WireguardDevices[0].PublicKey {
		t.Fatal("shared tunnel identity changed between targets")
	}
	for i, client := range []model.Client{first, second} {
		prefix := fmt.Sprintf("10.100.%d.", i+1)
		if len(client.AllowedIPs) != 1 || !strings.HasPrefix(client.AllowedIPs[0], prefix) ||
			len(client.WireguardDevices[0].AllowedIPs) != 1 || !strings.HasPrefix(client.WireguardDevices[0].AllowedIPs[0], prefix) {
			t.Fatalf("target %d did not use its own subnet", i)
		}
	}
	stored, err := svc.GetByID(rec.Id)
	if err != nil || !slices.Equal(stored.ToClient().AllowedIPs, first.AllowedIPs) ||
		!slices.Equal(stored.WireguardDevices[0].AllowedIPs, first.WireguardDevices[0].AllowedIPs) {
		t.Fatalf("later inbound changed the canonical owner's addresses: %v", err)
	}
}
