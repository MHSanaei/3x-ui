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

// Observed 0/0 rows must still convert delayed-start expiry without full-row reads for ordinary idle rows (#7536).
func TestAddClientTrafficNarrowsIdleRowsWhilePreservingDelayedStart(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	const sevenDays = int64(7 * 86400000)
	const threeDays = int64(3 * 86400000)
	delayed := model.Client{Email: "delayed@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d101", Enable: true, ExpiryTime: -sevenDays}
	unobserved := model.Client{Email: "unobserved@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d102", Enable: true, ExpiryTime: -sevenDays}
	dupDelayed := model.Client{Email: "dup-delayed@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d103", Enable: true, ExpiryTime: -sevenDays}
	active := model.Client{Email: "active@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d104", Enable: true}
	retryDelayed := model.Client{Email: "retry-delayed@zero", ID: "ce8d33df-3a64-4f10-8f9b-91c3a8e0d105", Enable: true, ExpiryTime: -sevenDays}
	vlessClients := []model.Client{delayed, unobserved, dupDelayed, active, retryDelayed}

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
	for _, c := range []model.Client{unobserved, dupDelayed, active, retryDelayed} {
		if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: c.Email, Enable: true, ExpiryTime: c.ExpiryTime}).Error; err != nil {
			t.Fatalf("seed %s: %v", c.Email, err)
		}
	}
	for i := range 100 {
		if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: fmt.Sprintf("idle-%03d@zero", i), Enable: true}).Error; err != nil {
			t.Fatalf("seed idle-%03d: %v", i, err)
		}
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

	var clientSelects, selectedEmails, inboundUpdates, outboundOps atomic.Int64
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
		if tx.Statement.Table == "client_traffics" && strings.Contains(sqlLower, "email in (") && !strings.Contains(sqlLower, "email in (select") {
			clientSelects.Add(1)
			selectedEmails.Add(int64(len(tx.Statement.Vars)))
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

	// Tick 1: all-zero batch with observed delayed, dupDelayed, renamed TUIC, active, and 100 idle rows.
	zeroClients := make([]*xray.ClientTraffic, 0, 106)
	zeroClients = append(zeroClients,
		&xray.ClientTraffic{Email: delayed.Email},
		&xray.ClientTraffic{Email: dupDelayed.Email},
		&xray.ClientTraffic{Email: dupDelayed.Email},
		&xray.ClientTraffic{Email: "before-rename-tuic@zero", TuicTrafficID: tuicRow.Id},
		&xray.ClientTraffic{Email: active.Email},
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
	if clientSelects.Load() != 1 || selectedEmails.Load() != 3 {
		t.Fatalf("tick 1 full-row select = %d queries / %d emails, want 1 / 3 (delayed, dupDelayed, renamed TUIC)",
			clientSelects.Load(), selectedEmails.Load())
	}
	if inboundUpdates.Load() != 0 || outboundOps.Load() != 0 {
		t.Fatalf("tick 1 inboundUpdates=%d outboundOps=%d, want 0/0", inboundUpdates.Load(), outboundOps.Load())
	}
	firstDelayedExp := assertExpiryPositive(delayed.Email, ib.Id)
	assertExpiryPositive(dupDelayed.Email, ib.Id)
	assertExpiryPositive(tuicClient.Email, tuicIb.Id)

	// Unobserved negative-expiry client must stay negative; idle clients must have no byte writes.
	var unobservedRow xray.ClientTraffic
	if err := db.Where("email = ?", unobserved.Email).First(&unobservedRow).Error; err != nil || unobservedRow.ExpiryTime != -sevenDays {
		t.Fatalf("unobserved client_traffics = %d (%v), want %d", unobservedRow.ExpiryTime, err, -sevenDays)
	}
	var unobservedRec model.ClientRecord
	if err := db.Where("email = ?", unobserved.Email).First(&unobservedRec).Error; err != nil || unobservedRec.ExpiryTime != -sevenDays {
		t.Fatalf("unobserved clients = %d (%v), want %d", unobservedRec.ExpiryTime, err, -sevenDays)
	}
	var idleRow xray.ClientTraffic
	if err := db.Where("email = ?", "idle-000@zero").First(&idleRow).Error; err != nil || idleRow.Up != 0 || idleRow.Down != 0 || idleRow.LastOnline != 0 {
		t.Fatalf("ordinary idle row mutated: %+v (%v)", idleRow, err)
	}

	// Tick 2: repeated all-zero tick must execute 0 full-row email-IN selects and leave converted expiry stable.
	clientSelects.Store(0)
	selectedEmails.Store(0)
	inboundUpdates.Store(0)
	outboundOps.Store(0)
	if _, _, err := svc.AddXrayTrafficBatch("batch-zero-repeat", zeroTraffics, zeroClients); err != nil {
		t.Fatalf("AddXrayTrafficBatch(tick 2): %v", err)
	}
	if clientSelects.Load() != 0 || selectedEmails.Load() != 0 || inboundUpdates.Load() != 0 || outboundOps.Load() != 0 {
		t.Fatalf("tick 2 queries = clientSelects:%d emails:%d inb:%d out:%d, want all 0",
			clientSelects.Load(), selectedEmails.Load(), inboundUpdates.Load(), outboundOps.Load())
	}
	if got := assertExpiryPositive(delayed.Email, ib.Id); got != firstDelayedExp {
		t.Fatalf("delayed expiry changed on repeat tick: %d != %d", got, firstDelayedExp)
	}

	// Tick 3: operator sets negative expiry on a previously observed counter; 0/0 tick must convert it.
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", active.Email).Update("expiry_time", -threeDays).Error; err != nil {
		t.Fatal(err)
	}
	clientSelects.Store(0)
	selectedEmails.Store(0)
	if _, _, err := svc.AddXrayTrafficBatch("batch-zero-rearmed", zeroTraffics, zeroClients); err != nil {
		t.Fatalf("AddXrayTrafficBatch(tick 3): %v", err)
	}
	if clientSelects.Load() != 1 || selectedEmails.Load() != 1 {
		t.Fatalf("tick 3 full-row select = %d / %d, want 1 / 1", clientSelects.Load(), selectedEmails.Load())
	}
	assertExpiryPositive(active.Email, ib.Id)

	// Tick 4: mixed batch (1 active + 100 idle) queries and updates only the 1 active client.
	clientSelects.Store(0)
	selectedEmails.Store(0)
	inboundUpdates.Store(0)
	outboundOps.Store(0)
	mixedClients := append([]*xray.ClientTraffic{{Email: active.Email, Up: 0, Down: 512}}, zeroClients[5:]...)
	mixedTraffics := []*xray.Traffic{
		{Tag: "zero-in", IsInbound: true, Up: 0, Down: 512},
		{Tag: "zero-out", IsOutbound: true},
	}
	if _, _, err := svc.AddXrayTrafficBatch("batch-mixed", mixedTraffics, mixedClients); err != nil {
		t.Fatalf("AddXrayTrafficBatch(tick 4): %v", err)
	}
	if clientSelects.Load() != 1 || selectedEmails.Load() != 1 || inboundUpdates.Load() != 1 || outboundOps.Load() != 0 {
		t.Fatalf("tick 4 queries = sel:%d emails:%d inb:%d out:%d, want 1/1/1/0",
			clientSelects.Load(), selectedEmails.Load(), inboundUpdates.Load(), outboundOps.Load())
	}
	var activeRow xray.ClientTraffic
	if err := db.Where("email = ?", active.Email).First(&activeRow).Error; err != nil || activeRow.Up != 0 || activeRow.Down != 512 {
		t.Fatalf("activeRow = (%d,%d) err=%v, want (0,512)", activeRow.Up, activeRow.Down, err)
	}

	// Tick 5: injected failure rolls back both delayed expiry and bytes; retry commits once and receipt deduplicates.
	const failCB = "test:fail_delayed_retry"
	if err := db.Callback().Update().Before("gorm:update").Register(failCB, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "inbounds" {
			_ = tx.AddError(errors.New("injected batch rollback"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	retryBatchTraffics := []*xray.Traffic{{Tag: "zero-in", IsInbound: true, Up: 100, Down: 0}}
	retryBatchClients := []*xray.ClientTraffic{{Email: retryDelayed.Email}, {Email: active.Email, Up: 100}}
	if _, _, err := svc.AddXrayTrafficBatch("batch-rollback-retry", retryBatchTraffics, retryBatchClients); err == nil {
		t.Fatal("expected injected rollback error")
	}
	_ = db.Callback().Update().Remove(failCB)

	var retryDelayedRow xray.ClientTraffic
	if err := db.Where("email = ?", retryDelayed.Email).First(&retryDelayedRow).Error; err != nil || retryDelayedRow.ExpiryTime != -sevenDays {
		t.Fatalf("rollback leaked delayed expiry: %d (%v)", retryDelayedRow.ExpiryTime, err)
	}
	if err := db.Where("email = ?", active.Email).First(&activeRow).Error; err != nil || activeRow.Up != 0 {
		t.Fatalf("rollback leaked active bytes: up=%d (%v)", activeRow.Up, err)
	}

	if _, _, err := svc.AddXrayTrafficBatch("batch-rollback-retry", retryBatchTraffics, retryBatchClients); err != nil {
		t.Fatalf("retry AddXrayTrafficBatch: %v", err)
	}
	assertExpiryPositive(retryDelayed.Email, ib.Id)
	if _, _, err := svc.AddXrayTrafficBatch("batch-rollback-retry", retryBatchTraffics, retryBatchClients); err != nil {
		t.Fatalf("duplicate receipt AddXrayTrafficBatch: %v", err)
	}
	if err := db.Where("email = ?", active.Email).First(&activeRow).Error; err != nil || activeRow.Up != 100 || activeRow.Down != 512 {
		t.Fatalf("activeRow after receipt retry = (%d,%d), want (100,512)", activeRow.Up, activeRow.Down)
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
	setupBulkDB(b)
	db := database.GetDB()
	const (
		totalClients  = 2000
		activeClients = 10
	)
	rows := make([]xray.ClientTraffic, totalClients)
	traffics := make([]*xray.ClientTraffic, totalClients)
	for i := range totalClients {
		email := fmt.Sprintf("bench-%05d@idle", i)
		rows[i] = xray.ClientTraffic{InboundId: 1, Email: email, Enable: true}
		if i < activeClients {
			traffics[i] = &xray.ClientTraffic{Email: email, Up: 128, Down: 512}
		} else {
			traffics[i] = &xray.ClientTraffic{Email: email}
		}
	}
	if err := db.CreateInBatches(&rows, 500).Error; err != nil {
		b.Fatalf("seed rows: %v", err)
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
}
