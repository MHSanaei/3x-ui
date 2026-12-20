package service

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func seedFiveTrafficTables(t *testing.T, db *gorm.DB, email string, inboundID int) {
	t.Helper()
	rows := []any{
		&xray.ClientTraffic{InboundId: inboundID, Email: email, Enable: true, Up: 11, Down: 22},
		&model.ClientGlobalTraffic{MasterGuid: "master-guid-1", Email: email, Up: 100, Down: 200},
		&model.InboundClientIps{ClientEmail: email, Ips: `[{"ip":"203.0.113.10","timestamp":1700000000}]`},
		&model.NodeClientTraffic{NodeId: 1, Email: email, Up: 10, Down: 20},
		&model.NodeClientTraffic{NodeId: 2, Email: email, Up: 30, Down: 40},
		&model.NodeClientIp{NodeGuid: "node-guid-1", Email: email, Ips: `[{"ip":"198.51.100.1","timestamp":1700000000}]`},
		&model.NodeClientIp{NodeGuid: "node-guid-2", Email: email, Ips: `[{"ip":"198.51.100.2","timestamp":1700000000}]`},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T for %s: %v", row, email, err)
		}
	}
}

func assertFiveTrafficCounts(t *testing.T, db *gorm.DB, email string, wantLocal, wantGlobal, wantFlatIP, wantNodeBaseline, wantNodeIP int64) {
	t.Helper()
	checks := []struct {
		name  string
		model any
		col   string
		want  int64
	}{
		{"client_traffics", &xray.ClientTraffic{}, "email", wantLocal},
		{"client_global_traffics", &model.ClientGlobalTraffic{}, "email", wantGlobal},
		{"inbound_client_ips", &model.InboundClientIps{}, "client_email", wantFlatIP},
		{"node_client_traffics", &model.NodeClientTraffic{}, "email", wantNodeBaseline},
		{"node_client_ips", &model.NodeClientIp{}, "email", wantNodeIP},
	}
	for _, c := range checks {
		var got int64
		if err := db.Model(c.model).Where(c.col+" = ?", email).Count(&got).Error; err != nil {
			t.Fatalf("count %s for %s: %v", c.name, email, err)
		}
		if got != c.want {
			t.Errorf("%s count for %s = %d, want %d", c.name, email, got, c.want)
		}
	}
}

func TestClientDelete_CleansNodeBaselines(t *testing.T) {
	db := initTrafficTestDB(t)

	const (
		email     = "orphan@example.com"
		unrelated = "unrelated@example.com"
	)
	rec := &model.ClientRecord{Email: email, SubID: "sub-orphan", Enable: true}
	other := &model.ClientRecord{Email: unrelated, SubID: "sub-unrelated", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client record: %v", err)
	}
	if err := db.Create(other).Error; err != nil {
		t.Fatalf("seed unrelated client record: %v", err)
	}
	seedFiveTrafficTables(t, db, email, 1)
	seedFiveTrafficTables(t, db, unrelated, 1)

	// Pending delivery rows are owned by their workers and must not be removed by final delete.
	pending := []any{
		&model.NodePendingReset{NodeId: 1, Email: email, QueuedAt: 1},
		&model.NodePendingClientDelete{NodeId: 1, Email: email, ClientId: rec.Id, Generation: "gen-1", LastAttemptAt: 1},
		&model.NodePendingDepletion{NodeID: 1, Email: email, ClientID: rec.Id, LastAttemptAt: 1},
	}
	for _, row := range pending {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed pending %T: %v", row, err)
		}
	}

	svc := &ClientService{}
	if _, err := svc.Delete(&InboundService{}, rec.Id, false); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	assertFiveTrafficCounts(t, db, email, 0, 0, 0, 0, 0)
	assertFiveTrafficCounts(t, db, unrelated, 1, 1, 1, 2, 2)

	var resetCnt, delCnt, depCnt int64
	if err := db.Model(&model.NodePendingReset{}).Where("email = ?", email).Count(&resetCnt).Error; err != nil || resetCnt != 1 {
		t.Fatalf("pending resets = %d (%v), want 1", resetCnt, err)
	}
	if err := db.Model(&model.NodePendingClientDelete{}).Where("email = ?", email).Count(&delCnt).Error; err != nil || delCnt != 1 {
		t.Fatalf("pending deletes = %d (%v), want 1", delCnt, err)
	}
	if err := db.Model(&model.NodePendingDepletion{}).Where("email = ?", email).Count(&depCnt).Error; err != nil || depCnt != 1 {
		t.Fatalf("pending depletions = %d (%v), want 1", depCnt, err)
	}
}

func TestClientDelete_KeepTrafficPreservesNodeBaselines(t *testing.T) {
	db := initTrafficTestDB(t)

	const email = "kept@example.com"
	rec := &model.ClientRecord{Email: email, SubID: "sub-kept", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client record: %v", err)
	}
	seedFiveTrafficTables(t, db, email, 1)

	svc := &ClientService{}
	if _, err := svc.Delete(&InboundService{}, rec.Id, true); err != nil {
		t.Fatalf("Delete(keepTraffic): %v", err)
	}

	assertFiveTrafficCounts(t, db, email, 1, 1, 1, 2, 2)
}

func TestDeleteByEmail_FallbackCleansNodeBaselines(t *testing.T) {
	db := initTrafficTestDB(t)

	const (
		email     = "recordless@example.com"
		keptEmail = "recordless-kept@example.com"
		unrelated = "unrelated-legacy@example.com"
	)
	ib := &model.Inbound{
		UserId:   1,
		Tag:      "local-fallback",
		Enable:   true,
		Port:     41001,
		Protocol: model.VLESS,
		Settings: fmt.Sprintf(`{"clients": [{"id": "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a001", "email": %q, "enable": true}]}`, email),
	}
	ibKept := &model.Inbound{
		UserId:   1,
		Tag:      "local-fallback-kept",
		Enable:   true,
		Port:     41002,
		Protocol: model.VLESS,
		Settings: fmt.Sprintf(`{"clients": [{"id": "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a002", "email": %q, "enable": true}]}`, keptEmail),
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	if err := db.Create(ibKept).Error; err != nil {
		t.Fatalf("seed kept inbound: %v", err)
	}
	seedFiveTrafficTables(t, db, email, ib.Id)
	seedFiveTrafficTables(t, db, keptEmail, ibKept.Id)
	seedFiveTrafficTables(t, db, unrelated, ib.Id)

	svc := &ClientService{}
	if _, err := svc.DeleteByEmail(&InboundService{}, email, false); err != nil {
		t.Fatalf("DeleteByEmail: %v", err)
	}
	assertFiveTrafficCounts(t, db, email, 0, 0, 0, 0, 0)
	assertFiveTrafficCounts(t, db, unrelated, 1, 1, 1, 2, 2)

	// keepTraffic on legacy delete skips final five-table cleanup.
	if _, err := svc.DeleteByEmail(&InboundService{}, keptEmail, true); err != nil {
		t.Fatalf("DeleteByEmail(keepTraffic): %v", err)
	}
	assertFiveTrafficCounts(t, db, keptEmail, 1, 1, 1, 2, 2)

	// Deleting a missing email must fail without touching unrelated rows.
	if _, err := svc.DeleteByEmail(&InboundService{}, "never-existed@example.com", false); err == nil {
		t.Fatal("expected not-found error for absent email")
	}
	assertFiveTrafficCounts(t, db, unrelated, 1, 1, 1, 2, 2)
}

// Detach, partial fan-out failure, recreated-email incarnation changes, and final-tx errors
// must preserve traffic/IP rows until an authorized final delete commits (#7660).
func TestClientDelete_LifecycleFencesAndFinalTxRollback(t *testing.T) {
	t.Run("detach preserves five traffic and IP tables", func(t *testing.T) {
		db := initTrafficTestDB(t)
		const email = "detach-keep@example.com"
		ib := &model.Inbound{
			UserId: 1, Tag: "detach-ib", Enable: true, Port: 41011, Protocol: model.VLESS,
			Settings: fmt.Sprintf(`{"clients": [{"id": "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a011", "email": %q, "enable": true}]}`, email),
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		rec := &model.ClientRecord{Email: email, UUID: "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a011", Enable: true}
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatal(err)
		}
		seedFiveTrafficTables(t, db, email, ib.Id)

		if _, err := (&ClientService{}).Detach(&InboundService{}, rec.Id, []int{ib.Id}); err != nil {
			t.Fatalf("Detach: %v", err)
		}
		assertFiveTrafficCounts(t, db, email, 1, 1, 1, 2, 2)
	})

	t.Run("partial fanout failure preserves client and traffic rows", func(t *testing.T) {
		db := initTrafficTestDB(t)
		const email = "partial-fail@example.com"
		ibOK := &model.Inbound{
			UserId: 1, Tag: "partial-ok", Enable: true, Port: 41012, Protocol: model.VLESS,
			Settings: fmt.Sprintf(`{"clients": [{"id": "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a012", "email": %q, "enable": true}]}`, email),
		}
		ibBroken := &model.Inbound{
			UserId: 1, Tag: "partial-broken", Enable: true, Port: 41013, Protocol: model.VLESS,
			Settings: "{not-valid-json",
		}
		if err := db.Create(ibOK).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(ibBroken).Error; err != nil {
			t.Fatal(err)
		}
		rec := &model.ClientRecord{Email: email, UUID: "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a012", Enable: true}
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
		for _, ibID := range []int{ibOK.Id, ibBroken.Id} {
			if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ibID}).Error; err != nil {
				t.Fatal(err)
			}
		}
		seedFiveTrafficTables(t, db, email, ibOK.Id)

		if _, err := (&ClientService{}).Delete(&InboundService{}, rec.Id, false); err == nil {
			t.Fatal("expected partial fan-out failure")
		}
		var recCnt int64
		if err := db.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Count(&recCnt).Error; err != nil || recCnt != 1 {
			t.Fatalf("client record count = %d (%v), want 1", recCnt, err)
		}
		assertFiveTrafficCounts(t, db, email, 1, 1, 1, 2, 2)
	})

	t.Run("recreated email incarnation fence preserves new traffic rows", func(t *testing.T) {
		db := initTrafficTestDB(t)
		const email = "recreated@example.com"
		ib := &model.Inbound{
			UserId: 1, Tag: "recreate-ib", Enable: true, Port: 41014, Protocol: model.VLESS,
			Settings: fmt.Sprintf(`{"clients": [{"id": "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a014", "email": %q, "enable": true}]}`, email),
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		rec := &model.ClientRecord{Email: email, UUID: "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a014", Enable: true}
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatal(err)
		}
		seedFiveTrafficTables(t, db, email, ib.Id)

		const cbName = "test:recreate_client_incarnation"
		var (
			swapped       atomic.Bool
			replacementID atomic.Int64
		)
		if err := db.Callback().Update().After("gorm:update").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "inbounds" || !swapped.CompareAndSwap(false, true) {
				return
			}
			sameTx := tx.Session(&gorm.Session{NewDB: true})
			if err := sameTx.Delete(&model.ClientRecord{}, rec.Id).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			replacement := &model.ClientRecord{Email: email, UUID: "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a099", Enable: true}
			if err := sameTx.Create(replacement).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			replacementID.Store(int64(replacement.Id))
			// Seed fresh rows owned by the recreated incarnation after fan-out detached the old one.
			for _, row := range []any{
				&xray.ClientTraffic{InboundId: ib.Id, Email: email, Enable: true, Up: 77, Down: 88},
				&model.ClientGlobalTraffic{MasterGuid: "master-guid-1", Email: email, Up: 77, Down: 88},
				&model.InboundClientIps{ClientEmail: email, Ips: `[{"ip":"203.0.113.77","timestamp":1700000000}]`},
				&model.NodeClientTraffic{NodeId: 1, Email: email, Up: 7, Down: 8},
				&model.NodeClientTraffic{NodeId: 2, Email: email, Up: 9, Down: 10},
			} {
				if err := sameTx.Create(row).Error; err != nil {
					_ = tx.AddError(err)
					return
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

		_, err := (&ClientService{}).Delete(&InboundService{}, rec.Id, false)
		if !errors.Is(err, errClientDeleteIncarnationChanged) {
			t.Fatalf("Delete err = %v, want %v", err, errClientDeleteIncarnationChanged)
		}
		if !swapped.Load() {
			t.Fatal("incarnation swap callback did not fire")
		}
		assertFiveTrafficCounts(t, db, email, 1, 1, 1, 2, 2)

		var gotRec model.ClientRecord
		if err := db.Where("email = ?", email).First(&gotRec).Error; err != nil || gotRec.Id != int(replacementID.Load()) || gotRec.Id == rec.Id || gotRec.UUID != "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a099" {
			t.Fatalf("replacement record = %+v (%v), want id=%d uuid=5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a099", gotRec, err, replacementID.Load())
		}
		var gotLocal xray.ClientTraffic
		if err := db.Where("email = ?", email).First(&gotLocal).Error; err != nil || gotLocal.Up != 77 || gotLocal.Down != 88 {
			t.Fatalf("replacement client_traffics = (%d,%d) (%v), want (77,88)", gotLocal.Up, gotLocal.Down, err)
		}
		var gotGlobal model.ClientGlobalTraffic
		if err := db.Where("email = ?", email).First(&gotGlobal).Error; err != nil || gotGlobal.Up != 77 || gotGlobal.Down != 88 {
			t.Fatalf("replacement client_global_traffics = (%d,%d) (%v), want (77,88)", gotGlobal.Up, gotGlobal.Down, err)
		}
		var gotFlat model.InboundClientIps
		if err := db.Where("client_email = ?", email).First(&gotFlat).Error; err != nil || gotFlat.Ips != `[{"ip":"203.0.113.77","timestamp":1700000000}]` {
			t.Fatalf("replacement inbound_client_ips = %q (%v)", gotFlat.Ips, err)
		}
		var gotNodeIPs []model.NodeClientIp
		if err := db.Where("email = ?", email).Order("node_guid").Find(&gotNodeIPs).Error; err != nil || len(gotNodeIPs) != 2 ||
			gotNodeIPs[0].NodeGuid != "node-guid-1" || gotNodeIPs[0].Ips != `[{"ip":"198.51.100.1","timestamp":1700000000}]` ||
			gotNodeIPs[1].NodeGuid != "node-guid-2" || gotNodeIPs[1].Ips != `[{"ip":"198.51.100.2","timestamp":1700000000}]` {
			t.Fatalf("preserved node_client_ips = %+v (%v)", gotNodeIPs, err)
		}
	})

	t.Run("final tx failure after earlier deletes rolls back and retry succeeds", func(t *testing.T) {
		db := initTrafficTestDB(t)
		const email = "final-rollback@example.com"
		rec := &model.ClientRecord{Email: email, SubID: "sub-final-rb", Enable: true}
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
		seedFiveTrafficTables(t, db, email, 1)

		const cbName = "test:fail_node_client_ips_delete"
		var sawEarlierDeletes atomic.Bool
		if err := db.Callback().Delete().Before("gorm:delete").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "node_client_ips" {
				return
			}
			sameTx := tx.Session(&gorm.Session{NewDB: true})
			var parentCnt, localCnt int64
			if err := sameTx.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Count(&parentCnt).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			if err := sameTx.Model(&xray.ClientTraffic{}).Where("email = ?", email).Count(&localCnt).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			if parentCnt == 0 && localCnt == 0 {
				sawEarlierDeletes.Store(true)
			}
			_ = tx.AddError(errors.New("injected node_client_ips delete failure"))
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Delete().Remove(cbName) })

		svc := &ClientService{}
		if _, err := svc.Delete(&InboundService{}, rec.Id, false); err == nil {
			t.Fatal("expected injected final-tx rollback error")
		}
		_ = db.Callback().Delete().Remove(cbName)
		if !sawEarlierDeletes.Load() {
			t.Fatal("failure callback did not observe prior parent and client_traffics deletes in the same tx")
		}

		var recCnt int64
		if err := db.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Count(&recCnt).Error; err != nil || recCnt != 1 {
			t.Fatalf("client record count after rollback = %d (%v), want 1", recCnt, err)
		}
		assertFiveTrafficCounts(t, db, email, 1, 1, 1, 2, 2)

		if _, err := svc.Delete(&InboundService{}, rec.Id, false); err != nil {
			t.Fatalf("retry Delete: %v", err)
		}
		assertFiveTrafficCounts(t, db, email, 0, 0, 0, 0, 0)
	})
}
