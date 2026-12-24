package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// TestAddClientTraffic_MatchesByEmail covers two scenarios that share one fix:
// client_traffics is keyed by email (one shared row per email no matter how many
// inbounds the client is attached to), so local traffic must be applied by email
// regardless of which inbound_id the row happens to carry.
//
//   - staleEmail: the row points at an inbound id that no longer exists (a deleted
//     earlier incarnation, AddClientStat's OnConflict-DoNothing never refreshes it).
//   - dualEmail: the client is attached to both a node inbound and the mother inbound,
//     but the node inbound was attached first, so the shared row carries the node
//     inbound's id (issue #4921). The old `inbound_id NOT IN (node inbounds)` filter
//     dropped this client's local traffic, leaving it stuck at zero and offline.
//
// Both must have their local traffic counted.
func TestAddClientTraffic_MatchesByEmail(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	db := database.GetDB()

	const staleEmail = "stale-user"
	const dualEmail = "dual-user"

	localInbound := &model.Inbound{UserId: 1, Tag: "local-in", Enable: true, Port: 40001, Protocol: model.VLESS}
	if err := db.Create(localInbound).Error; err != nil {
		t.Fatalf("create local inbound: %v", err)
	}
	nodeID := 1
	nodeInbound := &model.Inbound{UserId: 1, Tag: "node-in", Enable: true, Port: 40002, Protocol: model.VLESS, NodeID: &nodeID}
	if err := db.Create(nodeInbound).Error; err != nil {
		t.Fatalf("create node inbound: %v", err)
	}

	if err := db.Create(&xray.ClientTraffic{InboundId: 9999, Email: staleEmail, Enable: true}).Error; err != nil {
		t.Fatalf("create stale client_traffics: %v", err)
	}
	// Attached to both inbounds, but the node inbound won the OnConflict so the
	// shared row is owned by the node inbound id.
	if err := db.Create(&xray.ClientTraffic{InboundId: nodeInbound.Id, Email: dualEmail, Enable: true}).Error; err != nil {
		t.Fatalf("create dual client_traffics: %v", err)
	}

	svc := InboundService{}
	err := svc.addClientTraffic(db, []*xray.ClientTraffic{
		{Email: staleEmail, Up: 10, Down: 20},
		{Email: dualEmail, Up: 30, Down: 40},
	})
	if err != nil {
		t.Fatalf("addClientTraffic: %v", err)
	}

	var stale xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", staleEmail).First(&stale).Error; err != nil {
		t.Fatalf("reload stale row: %v", err)
	}
	if stale.Up != 10 || stale.Down != 20 {
		t.Errorf("stale-pointer row not updated: up=%d down=%d, want 10/20", stale.Up, stale.Down)
	}
	if stale.LastOnline == 0 {
		t.Errorf("stale-pointer row LastOnline not set")
	}

	var dual xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", dualEmail).First(&dual).Error; err != nil {
		t.Fatalf("reload dual row: %v", err)
	}
	if dual.Up != 30 || dual.Down != 40 {
		t.Errorf("node-owned row not updated by local traffic (issue #4921): up=%d down=%d, want 30/40", dual.Up, dual.Down)
	}
	if dual.LastOnline == 0 {
		t.Errorf("node-owned row LastOnline not set (client stayed offline)")
	}
}

// TestAdjustTraffics_DelayedStartConvertsDespiteStaleInboundId covers "Start After
// First Use": a delayed-start client carries a negative expiry (the duration) that
// must convert to an absolute deadline on its first traffic tick. When the client's
// email-keyed client_traffics row still points at a deleted inbound (stale inbound_id
// after an inbound delete+recreate), the conversion used to resolve no inbound and
// silently skip, leaving the client perpetually "not started". The fix resolves the
// owning inbound via the client_inbounds link instead.
func TestAdjustTraffics_DelayedStartConvertsDespiteStaleInboundId(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	db := database.GetDB()

	const email = "delayed-user"
	const uid = "ce8d33df-3a64-4f10-8f9b-91c3a8e0d001"
	const sevenDays = int64(7 * 86400000)

	client := model.Client{Email: email, ID: uid, Auth: uid, Enable: true, ExpiryTime: -sevenDays}
	inbound := &model.Inbound{
		Tag: "vless-delayed", Enable: true, Port: 45001, Protocol: model.VLESS,
		StreamSettings: `{"network":"tcp","security":"reality"}`,
		Settings:       clientsSettings(t, []model.Client{client}),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}

	svc := InboundService{}
	if err := svc.clientService.SyncInbound(db, inbound.Id, []model.Client{client}); err != nil {
		t.Fatalf("SyncInbound: %v", err)
	}

	// The email-keyed traffic row survives an inbound delete+recreate pointing at a
	// dead inbound id; client_inbounds still links the client to the live inbound.
	if err := db.Create(&xray.ClientTraffic{InboundId: 9999, Email: email, Enable: true, ExpiryTime: -sevenDays}).Error; err != nil {
		t.Fatalf("create stale traffic row: %v", err)
	}

	before := time.Now().UnixMilli()
	if err := svc.addClientTraffic(db, []*xray.ClientTraffic{{Email: email, Up: 100, Down: 200}}); err != nil {
		t.Fatalf("addClientTraffic: %v", err)
	}

	var row xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", email).First(&row).Error; err != nil {
		t.Fatalf("reload traffic row: %v", err)
	}
	if row.ExpiryTime <= 0 {
		t.Fatalf("delayed-start expiry not converted: still %d (stale inbound_id skipped the conversion)", row.ExpiryTime)
	}
	if row.ExpiryTime < before+sevenDays-5000 || row.ExpiryTime > before+sevenDays+5000 {
		t.Errorf("converted expiry = %d, want ~now+7d (%d)", row.ExpiryTime, before+sevenDays)
	}

	reloaded, err := svc.GetInbound(inbound.Id)
	if err != nil {
		t.Fatalf("GetInbound: %v", err)
	}
	cs, err := svc.GetClients(reloaded)
	if err != nil {
		t.Fatalf("GetClients: %v", err)
	}
	if len(cs) != 1 || cs[0].ExpiryTime <= 0 {
		t.Errorf("inbound settings expiry not converted: %#v", cs)
	}
}

// TestAddClientTraffic_ExpiryWriteOnlyForConvertedClients locks in that the
// delayed-start persistence pass touches only clients adjustTraffics actually
// converted this poll: the delayed client's negative expiry becomes an absolute
// deadline while an already-absolute expiry passes through byte-identical.
// Before the fix every polled row got its own no-op expiry UPDATE.
func TestAddClientTraffic_ExpiryWriteOnlyForConvertedClients(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	db := database.GetDB()

	const delayedEmail = "delayed-mixed-user"
	const normalEmail = "normal-mixed-user"
	const delayedUID = "ce8d33df-3a64-4f10-8f9b-91c3a8e0d002"
	const normalUID = "ce8d33df-3a64-4f10-8f9b-91c3a8e0d003"
	const sevenDays = int64(7 * 86400000)
	normalExpiry := time.Now().AddDate(0, 1, 0).UnixMilli()

	clients := []model.Client{
		{Email: delayedEmail, ID: delayedUID, Enable: true, ExpiryTime: -sevenDays},
		{Email: normalEmail, ID: normalUID, Enable: true, ExpiryTime: normalExpiry},
	}
	inbound := &model.Inbound{
		Tag: "vless-mixed", Enable: true, Port: 45002, Protocol: model.VLESS,
		Settings: clientsSettings(t, clients),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}

	svc := InboundService{}
	if err := svc.clientService.SyncInbound(db, inbound.Id, clients); err != nil {
		t.Fatalf("SyncInbound: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: delayedEmail, Enable: true, ExpiryTime: -sevenDays}).Error; err != nil {
		t.Fatalf("create delayed traffic row: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: normalEmail, Enable: true, ExpiryTime: normalExpiry}).Error; err != nil {
		t.Fatalf("create normal traffic row: %v", err)
	}

	before := time.Now().UnixMilli()
	err := svc.addClientTraffic(db, []*xray.ClientTraffic{
		{Email: delayedEmail, Up: 10, Down: 20},
		{Email: normalEmail, Up: 30, Down: 40},
	})
	if err != nil {
		t.Fatalf("addClientTraffic: %v", err)
	}

	var delayed xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", delayedEmail).First(&delayed).Error; err != nil {
		t.Fatalf("reload delayed row: %v", err)
	}
	if delayed.ExpiryTime < before+sevenDays-5000 || delayed.ExpiryTime > before+sevenDays+5000 {
		t.Errorf("delayed expiry = %d, want ~now+7d (%d)", delayed.ExpiryTime, before+sevenDays)
	}

	var normal xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", normalEmail).First(&normal).Error; err != nil {
		t.Fatalf("reload normal row: %v", err)
	}
	if normal.ExpiryTime != normalExpiry {
		t.Errorf("normal expiry changed: %d, want %d", normal.ExpiryTime, normalExpiry)
	}
	if normal.Up != 30 || normal.Down != 40 {
		t.Errorf("normal traffic not applied: up=%d down=%d, want 30/40", normal.Up, normal.Down)
	}
}

func TestAddTrafficClientUpdateFailureRollsBackWholeBatch(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	db := database.GetDB()

	for _, email := range []string{"healthy@x", "rejected@x"} {
		if err := db.Create(&xray.ClientTraffic{Email: email, Enable: true}).Error; err != nil {
			t.Fatalf("create client traffic %s: %v", email, err)
		}
	}
	if err := db.Exec(`
		CREATE TRIGGER reject_client_traffic_update
		BEFORE UPDATE OF up, down ON client_traffics
		WHEN OLD.email = 'rejected@x'
		BEGIN
			SELECT RAISE(ABORT, 'blocked client traffic update');
		END`).Error; err != nil {
		t.Fatalf("create update trigger: %v", err)
	}

	batch := []*xray.ClientTraffic{
		{Email: "healthy@x", Up: 100, Down: 200},
		{Email: "rejected@x", Up: 300, Down: 400},
	}
	svc := &InboundService{}
	if _, _, err := svc.AddTraffic(nil, batch); err == nil {
		t.Fatal("AddTraffic succeeded despite a client UPDATE failure")
	}
	assertTraffic := func(email string, up, down int64) {
		t.Helper()
		var got xray.ClientTraffic
		if err := db.Where("email = ?", email).First(&got).Error; err != nil {
			t.Fatalf("load traffic for %s: %v", email, err)
		}
		if got.Up != up || got.Down != down {
			t.Fatalf("traffic for %s = (%d,%d), want (%d,%d)", email, got.Up, got.Down, up, down)
		}
	}
	assertTraffic("healthy@x", 0, 0)
	assertTraffic("rejected@x", 0, 0)

	if err := db.Exec("DROP TRIGGER reject_client_traffic_update").Error; err != nil {
		t.Fatalf("drop update trigger: %v", err)
	}
	if _, _, err := svc.AddTraffic(nil, batch); err != nil {
		t.Fatalf("retry AddTraffic: %v", err)
	}
	assertTraffic("healthy@x", 100, 200)
	assertTraffic("rejected@x", 300, 400)
}

func TestAddClientTrafficResolvesRenamedTuicClientByStableIdentity(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	db := database.GetDB()

	const (
		inboundID  = 18001
		clientUUID = "a0000000-0000-0000-0000-000000000021"
		oldEmail   = "before-rename@x"
		newEmail   = "after-rename@x"
	)
	inbound := &model.Inbound{Id: inboundID, Tag: "tuic-rename", Enable: true, Port: 0, Protocol: model.TUIC}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	client := &model.ClientRecord{Email: newEmail, UUID: clientUUID, Enable: true}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("create renamed client: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inboundID}).Error; err != nil {
		t.Fatalf("create client-inbound link: %v", err)
	}
	for _, email := range []string{oldEmail, newEmail} {
		if err := db.Create(&xray.ClientTraffic{InboundId: inboundID, Email: email, Enable: true}).Error; err != nil {
			t.Fatalf("create traffic row %s: %v", email, err)
		}
	}

	var currentTraffic xray.ClientTraffic
	if err := db.Where("email = ?", newEmail).First(&currentTraffic).Error; err != nil {
		t.Fatal(err)
	}
	stableTrafficID := currentTraffic.Id

	if err := (&InboundService{}).addClientTraffic(db, []*xray.ClientTraffic{{
		Email: oldEmail, TuicTrafficID: stableTrafficID, TuicUUID: clientUUID, TuicInboundId: inboundID, Up: 123, Down: 456,
	}}); err != nil {
		t.Fatalf("add retired snapshot traffic: %v", err)
	}
	for _, test := range []struct {
		email    string
		up, down int64
	}{{oldEmail, 0, 0}, {newEmail, 123, 456}} {
		var got xray.ClientTraffic
		if err := db.Where("email = ?", test.email).First(&got).Error; err != nil {
			t.Fatalf("load traffic for %s: %v", test.email, err)
		}
		if got.Up != test.up || got.Down != test.down {
			t.Errorf("traffic for %s = (%d,%d), want (%d,%d)", test.email, got.Up, got.Down, test.up, test.down)
		}
	}
}

// Observed 0/0 rows convert delayed-start expiry using only observed-scoped chunks
// across every batch size without scanning unrelated dormant rows (#7536).
func TestAddClientTrafficNarrowsIdleRowsWhilePreservingDelayedStart(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	const sevenDays = int64(7 * 86400000)
	const threeDays = int64(3 * 86400000)
	delayed := model.Client{Email: "delayed@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d101", Enable: true, ExpiryTime: -sevenDays}
	unobserved := model.Client{Email: "unobserved@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d102", Enable: true, ExpiryTime: -sevenDays}
	dupDelayed := model.Client{Email: "dup-delayed@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d103", Enable: true, ExpiryTime: -sevenDays}
	activeDown := model.Client{Email: "active-down@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d104", Enable: true}
	activeUp := model.Client{Email: "active-up@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d107", Enable: true}
	largeDelayed := model.Client{Email: "large-delayed@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d108", Enable: true, ExpiryTime: -sevenDays}
	retryDelayed := model.Client{Email: "retry-delayed@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d105", Enable: true, ExpiryTime: -sevenDays}
	chunkDelayed := make([]model.Client, 16)
	for i := range chunkDelayed {
		chunkDelayed[i] = model.Client{
			Email:      fmt.Sprintf("chunk-delayed-%02d@zero", i),
			ID:         fmt.Sprintf("ce8d33df-3a64-4f10-8f9b-91c3a8e0d2%02d", i),
			Enable:     true,
			ExpiryTime: -sevenDays,
		}
	}
	vlessClients := append([]model.Client{delayed, unobserved, dupDelayed, activeDown, activeUp, largeDelayed, retryDelayed}, chunkDelayed...)

	ib := &model.Inbound{
		UserId: 1, Tag: "zero-in", Enable: true, Port: 45101, Protocol: model.VLESS,
		StreamSettings: `{"network":"tcp","security":"none"}`,
		Settings:       clientsSettings(t, vlessClients),
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("create vless inbound: %v", err)
	}
	if err := svc.clientService.SyncInbound(db, ib.Id, vlessClients); err != nil {
		t.Fatalf("SyncInbound vless: %v", err)
	}
	// Seed delayed@zero with a stale inbound_id to prove authoritative client_inbounds conversion survives.
	if err := db.Create(&xray.ClientTraffic{InboundId: 99999, Email: delayed.Email, Enable: true, ExpiryTime: -sevenDays}).Error; err != nil {
		t.Fatalf("seed delayed traffic: %v", err)
	}
	for _, c := range vlessClients[1:] {
		if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: c.Email, Enable: true, ExpiryTime: c.ExpiryTime}).Error; err != nil {
			t.Fatalf("seed %s: %v", c.Email, err)
		}
	}
	// Seed many unobserved dormant negative-expiry rows plus 2*sqlInChunk ordinary idle rows.
	dormantRows := make([]xray.ClientTraffic, 50)
	for i := range dormantRows {
		dormantRows[i] = xray.ClientTraffic{
			InboundId: ib.Id, Email: fmt.Sprintf("dormant-%03d@zero", i), Enable: true, ExpiryTime: -sevenDays,
		}
	}
	if err := db.CreateInBatches(&dormantRows, 50).Error; err != nil {
		t.Fatalf("seed dormant rows: %v", err)
	}
	idleRows := make([]xray.ClientTraffic, 2*sqlInChunk)
	for i := range idleRows {
		idleRows[i] = xray.ClientTraffic{InboundId: ib.Id, Email: fmt.Sprintf("idle-%03d@zero", i), Enable: true}
	}
	if err := db.CreateInBatches(&idleRows, 200).Error; err != nil {
		t.Fatalf("seed idle rows: %v", err)
	}

	// Seed a renamed TUIC client with negative expiry and stable traffic ID.
	tuicClient := model.Client{Email: "renamed-tuic@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d106", Password: "pw", Enable: true, ExpiryTime: -sevenDays}
	tuicIb := &model.Inbound{
		UserId: 1, Tag: "tuic-zero", Enable: true, Port: 45102, Protocol: model.TUIC,
		Settings: clientsSettings(t, []model.Client{tuicClient}),
	}
	if err := db.Create(tuicIb).Error; err != nil {
		t.Fatalf("create tuic inbound: %v", err)
	}
	if err := svc.clientService.SyncInbound(db, tuicIb.Id, []model.Client{tuicClient}); err != nil {
		t.Fatalf("SyncInbound tuic: %v", err)
	}
	tuicRow := &xray.ClientTraffic{InboundId: tuicIb.Id, Email: tuicClient.Email, Enable: true, ExpiryTime: -sevenDays}
	if err := db.Create(tuicRow).Error; err != nil {
		t.Fatalf("seed tuic traffic: %v", err)
	}
	if err := db.Create(&model.OutboundTraffics{Tag: "zero-out"}).Error; err != nil {
		t.Fatalf("seed outbound traffic: %v", err)
	}

	var (
		moverSelects, moverRowsReturned   atomic.Int64
		scopedIdleSelects, scopedIdleRows atomic.Int64
		globalNegSelects, globalNegRows   atomic.Int64
		inboundUpdates, outboundOps       atomic.Int64
	)
	resetCounters := func() {
		moverSelects.Store(0)
		moverRowsReturned.Store(0)
		scopedIdleSelects.Store(0)
		scopedIdleRows.Store(0)
		globalNegSelects.Store(0)
		globalNegRows.Store(0)
		inboundUpdates.Store(0)
		outboundOps.Store(0)
	}
	const (
		qCB = "test:count_narrow_idle_queries"
		uCB = "test:count_narrow_idle_updates"
		cCB = "test:count_narrow_idle_creates"
	)
	if err := db.Callback().Query().After("gorm:query").Register(qCB, func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		sqlLower := strings.ToLower(tx.Statement.SQL.String())
		if tx.Statement.Table == "client_traffics" {
			hasEmailIn := strings.Contains(sqlLower, "email in (") && !strings.Contains(sqlLower, "email in (select")
			hasNegExpiry := strings.Contains(sqlLower, "expiry_time < 0")
			switch {
			case hasEmailIn && hasNegExpiry:
				scopedIdleSelects.Add(1)
				scopedIdleRows.Add(tx.RowsAffected)
			case !hasEmailIn && hasNegExpiry:
				globalNegSelects.Add(1)
				globalNegRows.Add(tx.RowsAffected)
			case hasEmailIn:
				moverSelects.Add(1)
				moverRowsReturned.Add(tx.RowsAffected)
			}
		}
		if tx.Statement.Table == "outbound_traffics" {
			outboundOps.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(qCB) })
	if err := db.Callback().Update().After("gorm:update").Register(uCB, func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		sqlLower := strings.ToLower(tx.Statement.SQL.String())
		switch tx.Statement.Table {
		case "inbounds":
			if strings.Contains(sqlLower, "tag =") {
				inboundUpdates.Add(1)
			}
		case "outbound_traffics":
			outboundOps.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(uCB) })
	if err := db.Callback().Create().Before("gorm:create").Register(cCB, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "outbound_traffics" {
			outboundOps.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Create().Remove(cCB) })

	assertExpiryPositive := func(email string, inboundID int) int64 {
		t.Helper()
		var ct xray.ClientTraffic
		if err := db.Where("email = ?", email).First(&ct).Error; err != nil {
			t.Fatalf("load client_traffics %s: %v", email, err)
		}
		if ct.ExpiryTime <= 0 {
			t.Fatalf("client_traffics[%s].ExpiryTime = %d, want > 0", email, ct.ExpiryTime)
		}
		var rec model.ClientRecord
		if err := db.Where("email = ?", email).First(&rec).Error; err != nil {
			t.Fatalf("load clients %s: %v", email, err)
		}
		if rec.ExpiryTime != ct.ExpiryTime {
			t.Fatalf("clients[%s].ExpiryTime = %d, want %d", email, rec.ExpiryTime, ct.ExpiryTime)
		}
		c, ok := settingsClient(t, inboundID, email)
		if !ok || c.ExpiryTime != ct.ExpiryTime {
			t.Fatalf("settings[%s].ExpiryTime = %d (ok=%t), want %d", email, c.ExpiryTime, ok, ct.ExpiryTime)
		}
		return ct.ExpiryTime
	}

	// Tick 0: tiny 2-email 0/0 batch against 50+ unobserved dormant rows must use one scoped SELECT returning 0 rows.
	resetCounters()
	tinyZero := []*xray.ClientTraffic{{Email: "idle-000@zero"}, {Email: "idle-001@zero"}}
	if _, _, err := svc.AddXrayTrafficBatch("batch-tiny-idle", nil, tinyZero); err != nil {
		t.Fatalf("AddXrayTrafficBatch(tick 0): %v", err)
	}
	if scopedIdleSelects.Load() != 1 || scopedIdleRows.Load() != 0 || globalNegSelects.Load() != 0 || moverSelects.Load() != 0 {
		t.Fatalf("tick 0 selects = scoped:%d(rows=%d) globalNeg:%d(rows=%d) mover:%d(rows=%d), want 1(0)/0(0)/0(0)",
			scopedIdleSelects.Load(), scopedIdleRows.Load(), globalNegSelects.Load(), globalNegRows.Load(),
			moverSelects.Load(), moverRowsReturned.Load())
	}

	// Tick 1: single-chunk all-zero batch with observed delayed, dupDelayed, renamed TUIC, active, and 100 idle rows.
	resetCounters()
	zeroClients := make([]*xray.ClientTraffic, 0, 105)
	zeroClients = append(zeroClients,
		&xray.ClientTraffic{Email: delayed.Email},
		&xray.ClientTraffic{Email: dupDelayed.Email},
		&xray.ClientTraffic{Email: dupDelayed.Email},
		&xray.ClientTraffic{Email: "before-rename-tuic@zero", TuicTrafficID: tuicRow.Id},
		&xray.ClientTraffic{Email: activeDown.Email},
	)
	for i := range 100 {
		zeroClients = append(zeroClients, &xray.ClientTraffic{Email: fmt.Sprintf("idle-%03d@zero", i)})
	}
	zeroTraffics := []*xray.Traffic{
		{Tag: "zero-in", IsInbound: true},
		{Tag: "zero-out", IsOutbound: true},
	}

	if _, _, err := svc.AddXrayTrafficBatch("batch-zero-delayed", zeroTraffics, zeroClients); err != nil {
		t.Fatalf("AddXrayTrafficBatch(tick 1): %v", err)
	}
	if scopedIdleSelects.Load() != 1 || scopedIdleRows.Load() != 3 || globalNegSelects.Load() != 0 || moverSelects.Load() != 0 {
		t.Fatalf("tick 1 selects = scoped:%d(rows=%d) globalNeg:%d mover:%d, want 1(3)/0/0",
			scopedIdleSelects.Load(), scopedIdleRows.Load(), globalNegSelects.Load(), moverSelects.Load())
	}
	if inboundUpdates.Load() != 0 || outboundOps.Load() != 0 {
		t.Fatalf("tick 1 inboundUpdates=%d outboundOps=%d, want 0/0", inboundUpdates.Load(), outboundOps.Load())
	}
	firstDelayedExp := assertExpiryPositive(delayed.Email, ib.Id)
	assertExpiryPositive(dupDelayed.Email, ib.Id)
	assertExpiryPositive(tuicClient.Email, tuicIb.Id)

	// Unobserved negative-expiry clients must stay negative; ordinary idle rows must have no byte writes.
	var unobservedRow xray.ClientTraffic
	if err := db.Where("email = ?", unobserved.Email).First(&unobservedRow).Error; err != nil || unobservedRow.ExpiryTime != -sevenDays {
		t.Fatalf("unobserved client_traffics = %d (%v), want %d", unobservedRow.ExpiryTime, err, -sevenDays)
	}
	var unobservedRec model.ClientRecord
	if err := db.Where("email = ?", unobserved.Email).First(&unobservedRec).Error; err != nil || unobservedRec.ExpiryTime != -sevenDays {
		t.Fatalf("unobserved clients = %d (%v), want %d", unobservedRec.ExpiryTime, err, -sevenDays)
	}
	var dormantStillNegative int64
	if err := db.Model(&xray.ClientTraffic{}).Where("email LIKE ? AND expiry_time = ?", "dormant-%@zero", -sevenDays).Count(&dormantStillNegative).Error; err != nil || dormantStillNegative != 50 {
		t.Fatalf("dormant negative count = %d (%v), want 50", dormantStillNegative, err)
	}
	var idleRow xray.ClientTraffic
	if err := db.Where("email = ?", "idle-000@zero").First(&idleRow).Error; err != nil || idleRow.Up != 0 || idleRow.Down != 0 || idleRow.LastOnline != 0 {
		t.Fatalf("ordinary idle row mutated: %+v (%v)", idleRow, err)
	}

	// Tick 2: repeated all-zero single-chunk tick runs 1 scoped SELECT returning 0 rows and 0 mover/write queries.
	resetCounters()
	if _, _, err := svc.AddXrayTrafficBatch("batch-zero-repeat", zeroTraffics, zeroClients); err != nil {
		t.Fatalf("AddXrayTrafficBatch(tick 2): %v", err)
	}
	if scopedIdleSelects.Load() != 1 || scopedIdleRows.Load() != 0 || globalNegSelects.Load() != 0 || moverSelects.Load() != 0 || inboundUpdates.Load() != 0 || outboundOps.Load() != 0 {
		t.Fatalf("tick 2 = scoped:%d(%d) globalNeg:%d mover:%d inb:%d out:%d, want 1(0)/0/0/0/0",
			scopedIdleSelects.Load(), scopedIdleRows.Load(), globalNegSelects.Load(), moverSelects.Load(), inboundUpdates.Load(), outboundOps.Load())
	}
	if got := assertExpiryPositive(delayed.Email, ib.Id); got != firstDelayedExp {
		t.Fatalf("delayed expiry changed on repeat tick: %d != %d", got, firstDelayedExp)
	}

	// Tick 3: operator re-arms negative expiry on a previously observed counter; 0/0 tick must convert it.
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", activeDown.Email).Update("expiry_time", -threeDays).Error; err != nil {
		t.Fatal(err)
	}
	resetCounters()
	if _, _, err := svc.AddXrayTrafficBatch("batch-zero-rearmed", zeroTraffics, zeroClients); err != nil {
		t.Fatalf("AddXrayTrafficBatch(tick 3): %v", err)
	}
	if scopedIdleSelects.Load() != 1 || scopedIdleRows.Load() != 1 || globalNegSelects.Load() != 0 || moverSelects.Load() != 0 {
		t.Fatalf("tick 3 = scoped:%d(%d) globalNeg:%d mover:%d, want 1(1)/0/0",
			scopedIdleSelects.Load(), scopedIdleRows.Load(), globalNegSelects.Load(), moverSelects.Load())
	}
	assertExpiryPositive(activeDown.Email, ib.Id)

	// Tick 4: mixed batch (Up-only mover + Down-only mover + 100 idle) materializes only the 2 movers.
	resetCounters()
	mixedClients := append([]*xray.ClientTraffic{
		{Email: activeDown.Email, Up: 0, Down: 512},
		{Email: activeUp.Email, Up: 256, Down: 0},
	}, zeroClients[5:]...)
	mixedTraffics := []*xray.Traffic{
		{Tag: "zero-in", IsInbound: true, Up: 256, Down: 512},
		{Tag: "zero-out", IsOutbound: true},
	}
	if _, _, err := svc.AddXrayTrafficBatch("batch-mixed", mixedTraffics, mixedClients); err != nil {
		t.Fatalf("AddXrayTrafficBatch(tick 4): %v", err)
	}
	if moverSelects.Load() != 1 || moverRowsReturned.Load() != 2 || scopedIdleSelects.Load() != 1 || scopedIdleRows.Load() != 0 || globalNegSelects.Load() != 0 || inboundUpdates.Load() != 1 || outboundOps.Load() != 0 {
		t.Fatalf("tick 4 = mover:%d(%d) scoped:%d(%d) globalNeg:%d inb:%d out:%d, want 1(2)/1(0)/0/1/0",
			moverSelects.Load(), moverRowsReturned.Load(), scopedIdleSelects.Load(), scopedIdleRows.Load(),
			globalNegSelects.Load(), inboundUpdates.Load(), outboundOps.Load())
	}
	var activeDownRow, activeUpRow xray.ClientTraffic
	if err := db.Where("email = ?", activeDown.Email).First(&activeDownRow).Error; err != nil || activeDownRow.Up != 0 || activeDownRow.Down != 512 {
		t.Fatalf("activeDownRow = (%d,%d) err=%v, want (0,512)", activeDownRow.Up, activeDownRow.Down, err)
	}
	if err := db.Where("email = ?", activeUp.Email).First(&activeUpRow).Error; err != nil || activeUpRow.Up != 256 || activeUpRow.Down != 0 {
		t.Fatalf("activeUpRow = (%d,%d) err=%v, want (256,0)", activeUpRow.Up, activeUpRow.Down, err)
	}

	// Tick 5: boundary sizes (399, 400, 401, 800) always issue ceil(idle/sqlInChunk) scoped selects and 0 global selects.
	for _, size := range []int{sqlInChunk - 1, sqlInChunk} {
		resetCounters()
		batch := make([]*xray.ClientTraffic, size)
		for i := range size {
			batch[i] = &xray.ClientTraffic{Email: idleRows[i].Email}
		}
		if _, _, err := svc.AddXrayTrafficBatch(fmt.Sprintf("batch-boundary-%d", size), nil, batch); err != nil {
			t.Fatalf("AddXrayTrafficBatch(%d): %v", size, err)
		}
		if scopedIdleSelects.Load() != 1 || scopedIdleRows.Load() != 0 || globalNegSelects.Load() != 0 || moverSelects.Load() != 0 {
			t.Fatalf("boundary %d = scoped:%d(%d) globalNeg:%d mover:%d, want 1(0)/0/0",
				size, scopedIdleSelects.Load(), scopedIdleRows.Load(), globalNegSelects.Load(), moverSelects.Load())
		}
	}

	// 401 unique idle emails (400 ordinary idle + largeDelayed) plus 1 active mover: 2 scoped selects, 1 mover select.
	resetCounters()
	batch401 := make([]*xray.ClientTraffic, 0, sqlInChunk+2)
	batch401 = append(batch401,
		&xray.ClientTraffic{Email: activeUp.Email, Up: 64, Down: 0},
		&xray.ClientTraffic{Email: largeDelayed.Email},
	)
	for i := range sqlInChunk {
		batch401 = append(batch401, &xray.ClientTraffic{Email: idleRows[i].Email})
	}
	if _, _, err := svc.AddXrayTrafficBatch("batch-boundary-401", nil, batch401); err != nil {
		t.Fatalf("AddXrayTrafficBatch(401): %v", err)
	}
	if scopedIdleSelects.Load() != 2 || scopedIdleRows.Load() != 1 || globalNegSelects.Load() != 0 || moverSelects.Load() != 1 || moverRowsReturned.Load() != 1 {
		t.Fatalf("boundary 401 = scoped:%d(%d) globalNeg:%d mover:%d(%d), want 2(1)/0/1(1)",
			scopedIdleSelects.Load(), scopedIdleRows.Load(), globalNegSelects.Load(), moverSelects.Load(), moverRowsReturned.Load())
	}
	assertExpiryPositive(largeDelayed.Email, ib.Id)
	if err := db.Where("email = ?", activeUp.Email).First(&activeUpRow).Error; err != nil || activeUpRow.Up != 320 || activeUpRow.Down != 0 {
		t.Fatalf("activeUpRow after 401 batch = (%d,%d) err=%v, want (320,0)", activeUpRow.Up, activeUpRow.Down, err)
	}

	// 800 unique idle emails (16 delayed-start + 784 ordinary idle): 2 scoped selects materializing exactly 16 rows.
	resetCounters()
	batch800 := make([]*xray.ClientTraffic, 0, 2*sqlInChunk)
	for _, c := range chunkDelayed {
		batch800 = append(batch800, &xray.ClientTraffic{Email: c.Email})
	}
	for i := range 2*sqlInChunk - len(chunkDelayed) {
		batch800 = append(batch800, &xray.ClientTraffic{Email: idleRows[i].Email})
	}
	if _, _, err := svc.AddXrayTrafficBatch("batch-boundary-800", nil, batch800); err != nil {
		t.Fatalf("AddXrayTrafficBatch(800): %v", err)
	}
	if scopedIdleSelects.Load() != 2 || scopedIdleRows.Load() != int64(len(chunkDelayed)) || globalNegSelects.Load() != 0 || moverSelects.Load() != 0 {
		t.Fatalf("boundary 800 = scoped:%d(%d) globalNeg:%d mover:%d, want 2(%d)/0/0",
			scopedIdleSelects.Load(), scopedIdleRows.Load(), globalNegSelects.Load(), moverSelects.Load(), len(chunkDelayed))
	}
	for _, c := range chunkDelayed {
		assertExpiryPositive(c.Email, ib.Id)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email LIKE ? AND expiry_time = ?", "dormant-%@zero", -sevenDays).Count(&dormantStillNegative).Error; err != nil || dormantStillNegative != 50 {
		t.Fatalf("dormant negative count after boundary batches = %d (%v), want 50", dormantStillNegative, err)
	}
	var idleRow700 xray.ClientTraffic
	if err := db.Where("email = ?", "idle-700@zero").First(&idleRow700).Error; err != nil || idleRow700.Up != 0 || idleRow700.Down != 0 || idleRow700.LastOnline != 0 {
		t.Fatalf("ordinary idle row mutated after boundary batches: %+v (%v)", idleRow700, err)
	}

	// Tick 6: fail outbound Save AFTER client bytes and delayed-start expiry writes inside the same tx;
	// verify full rollback across receipt/bytes/client/settings and exactly-once commit on retry.
	const failCB = "test:fail_outbound_after_client_writes"
	var reachedAfterClientWrites atomic.Bool
	if err := db.Callback().Update().Before("gorm:update").Register(failCB, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "outbound_traffics" {
			return
		}
		sameTx := tx.Session(&gorm.Session{NewDB: true})
		var inTxDelayed, inTxActive xray.ClientTraffic
		if err := sameTx.Where("email = ?", retryDelayed.Email).First(&inTxDelayed).Error; err != nil {
			_ = tx.AddError(fmt.Errorf("in-tx delayed lookup failed: %w", err))
			return
		}
		if err := sameTx.Where("email = ?", activeDown.Email).First(&inTxActive).Error; err != nil {
			_ = tx.AddError(fmt.Errorf("in-tx active lookup failed: %w", err))
			return
		}
		if inTxDelayed.ExpiryTime > 0 && inTxActive.Up == 100 {
			reachedAfterClientWrites.Store(true)
		}
		_ = tx.AddError(errors.New("injected outbound rollback"))
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(failCB) })

	retryBatchTraffics := []*xray.Traffic{
		{Tag: "zero-in", IsInbound: true, Up: 100, Down: 0},
		{Tag: "zero-out", IsOutbound: true, Up: 10, Down: 20},
	}
	retryBatchClients := []*xray.ClientTraffic{{Email: retryDelayed.Email}, {Email: activeDown.Email, Up: 100}}
	if _, _, err := svc.AddXrayTrafficBatch("batch-rollback-retry", retryBatchTraffics, retryBatchClients); err == nil {
		t.Fatal("expected injected outbound rollback error")
	}
	_ = db.Callback().Update().Remove(failCB)
	if !reachedAfterClientWrites.Load() {
		t.Fatal("outbound failure callback did not observe prior client byte and delayed-expiry writes in the same tx")
	}

	var receipt model.XrayTrafficReceipt
	if err := db.Where("id = ?", 1).First(&receipt).Error; err != nil || receipt.BatchID == "batch-rollback-retry" {
		t.Fatalf("rollback leaked receipt batch_id = %q (%v)", receipt.BatchID, err)
	}
	var retryDelayedRow xray.ClientTraffic
	if err := db.Where("email = ?", retryDelayed.Email).First(&retryDelayedRow).Error; err != nil || retryDelayedRow.ExpiryTime != -sevenDays {
		t.Fatalf("rollback leaked client_traffics delayed expiry: %d (%v)", retryDelayedRow.ExpiryTime, err)
	}
	var retryDelayedRec model.ClientRecord
	if err := db.Where("email = ?", retryDelayed.Email).First(&retryDelayedRec).Error; err != nil || retryDelayedRec.ExpiryTime != -sevenDays {
		t.Fatalf("rollback leaked clients delayed expiry: %d (%v)", retryDelayedRec.ExpiryTime, err)
	}
	if c, ok := settingsClient(t, ib.Id, retryDelayed.Email); !ok || c.ExpiryTime != -sevenDays {
		t.Fatalf("rollback leaked owning Settings delayed expiry: %d (ok=%t)", c.ExpiryTime, ok)
	}
	if err := db.Where("email = ?", activeDown.Email).First(&activeDownRow).Error; err != nil || activeDownRow.Up != 0 || activeDownRow.Down != 512 {
		t.Fatalf("rollback leaked active bytes: (%d,%d) (%v)", activeDownRow.Up, activeDownRow.Down, err)
	}
	var outRow model.OutboundTraffics
	if err := db.Where("tag = ?", "zero-out").First(&outRow).Error; err != nil || outRow.Up != 0 || outRow.Down != 0 {
		t.Fatalf("rollback leaked outbound bytes: (%d,%d) (%v)", outRow.Up, outRow.Down, err)
	}

	if _, _, err := svc.AddXrayTrafficBatch("batch-rollback-retry", retryBatchTraffics, retryBatchClients); err != nil {
		t.Fatalf("retry AddXrayTrafficBatch: %v", err)
	}
	assertExpiryPositive(retryDelayed.Email, ib.Id)
	if _, _, err := svc.AddXrayTrafficBatch("batch-rollback-retry", retryBatchTraffics, retryBatchClients); err != nil {
		t.Fatalf("duplicate receipt AddXrayTrafficBatch: %v", err)
	}
	if err := db.Where("email = ?", activeDown.Email).First(&activeDownRow).Error; err != nil || activeDownRow.Up != 100 || activeDownRow.Down != 512 {
		t.Fatalf("activeDownRow after receipt retry = (%d,%d), want (100,512)", activeDownRow.Up, activeDownRow.Down)
	}
	if err := db.Where("tag = ?", "zero-out").First(&outRow).Error; err != nil || outRow.Up != 10 || outRow.Down != 20 {
		t.Fatalf("outbound after receipt retry = (%d,%d), want (10,20)", outRow.Up, outRow.Down)
	}
}

// A BumpClientsLastOnlineContext request timed out in the writer queue must leave no late DB UPDATE (#7536).
func TestBumpClientsLastOnlineContextQueuedCancellationLeavesNoLateWrite(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	if err := db.Create(&xray.ClientTraffic{InboundId: 1, Email: "queued@cancel", Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	startSerializedWriter(t)

	holderStarted, releaseHolder := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseHolder) })
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- submitTrafficWrite(func() error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	waitTrafficWriterSignal(t, holderStarted, "writer holder did not start")

	var lateUpdates atomic.Int64
	const cbName = "test:count_queued_cancel_bump"
	if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "client_traffics" {
			lateUpdates.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := (&InboundService{}).BumpClientsLastOnlineContext(ctx, []string{"queued@cancel"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("BumpClientsLastOnlineContext err = %v, want context.DeadlineExceeded", err)
	}

	releaseOnce.Do(func() { close(releaseHolder) })
	if err := waitTrafficWriterErr(t, holderDone); err != nil {
		t.Fatal(err)
	}
	// Drain writer with one subsequent write to guarantee the canceled entry was dequeued and skipped.
	if err := submitTrafficWriteBackground(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if lateUpdates.Load() != 0 {
		t.Fatalf("canceled queued bump ran %d late client_traffics UPDATEs, want 0", lateUpdates.Load())
	}
	var row xray.ClientTraffic
	if err := db.Where("email = ?", "queued@cancel").First(&row).Error; err != nil || row.LastOnline != 0 {
		t.Fatalf("queued@cancel LastOnline = %d (%v), want 0", row.LastOnline, err)
	}
}

func BenchmarkAddClientTrafficMostlyIdle(b *testing.B) {
	const totalClients = 4000
	cases := []struct {
		name     string
		dormant  int
		observed int
		active   int
	}{
		{"sparse_dormant_tiny_2", 3, 2, 0},
		{"dense_dormant_tiny_2", 2000, 2, 0},
		{"sparse_dormant_401", 3, 401, 0},
		{"dense_dormant_401", 2000, 401, 0},
		{"sparse_dormant_800", 3, 800, 0},
		{"dense_dormant_800", 2000, 800, 0},
		{"sparse_dormant_2000", 3, 2000, 10},
		{"dense_dormant_2000", 2000, 2000, 10},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			setupBulkDB(b)
			db := database.GetDB()
			rows := make([]xray.ClientTraffic, totalClients)
			for i := range totalClients {
				exp := int64(0)
				if i >= totalClients-tc.dormant {
					exp = -86400000
				}
				rows[i] = xray.ClientTraffic{
					InboundId:  1,
					Email:      fmt.Sprintf("bench-%05d@idle", i),
					Enable:     true,
					ExpiryTime: exp,
				}
			}
			if err := db.CreateInBatches(&rows, 500).Error; err != nil {
				b.Fatalf("seed rows: %v", err)
			}
			traffics := make([]*xray.ClientTraffic, tc.observed)
			for i := range tc.observed {
				email := fmt.Sprintf("bench-%05d@idle", i)
				if i < tc.active {
					traffics[i] = &xray.ClientTraffic{Email: email, Up: 128, Down: 512}
				} else {
					traffics[i] = &xray.ClientTraffic{Email: email}
				}
			}
			svc := &InboundService{}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := db.Transaction(func(tx *gorm.DB) error {
					return svc.addClientTraffic(tx, traffics)
				}); err != nil {
					b.Fatalf("addClientTraffic: %v", err)
				}
			}
		})
	}
}

// A VPN daemon bypasses Xray, so the only path for its outbound share is AddTraffic.
func TestAddTrafficPersistsOutboundEntries(t *testing.T) {
	initInboundFeaturesTestDB(t)
	db := database.GetDB()
	ib := &model.Inbound{UserId: 1, Enable: true, Tag: "vpn-in", Port: 40011, Protocol: model.VLESS}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	client := &model.ClientRecord{Email: "vpn@example.test", Password: "pass", Enable: true}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: ib.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: client.Email, InboundId: ib.Id, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}

	_, _, err := (&InboundService{}).AddTraffic(
		[]*xray.Traffic{
			{IsInbound: true, Tag: ib.Tag, Up: 7, Down: 11},
			{IsOutbound: true, Tag: "direct", Up: 7, Down: 11},
		},
		[]*xray.ClientTraffic{{Email: client.Email, Up: 7, Down: 11}},
	)
	if err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	var row model.OutboundTraffics
	if err := db.Where("tag = ?", "direct").First(&row).Error; err != nil {
		t.Fatalf("direct outbound row: %v", err)
	}
	if row.Up != 7 || row.Down != 11 || row.Total != 18 {
		t.Fatalf("direct outbound = %+v, want up 7 down 11 total 18", row)
	}
}
