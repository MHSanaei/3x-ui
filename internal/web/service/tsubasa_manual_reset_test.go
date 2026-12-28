package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestTsubasaManualResetPreservesRawGenerationAndIndependentWindows(t *testing.T) {
	enableTsubasaTest(t)
	setupConflictDB(t)
	controller := installAccountingFixtureController(t)
	svc := &InboundService{}
	settings := strings.Replace(tsubasaTestSettings, `"enable":true`, `"enable":true,"totalGB":1000`, 1)
	ib, _, err := svc.AddInbound(&model.Inbound{
		UserId: 1, Protocol: model.Tsubasa, Port: 15300, Listen: "0.0.0.0",
		Enable: true, Total: 1000, Settings: settings, Remark: "manual-reset",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ReconcileTsubasa(); err != nil || !TsubasaRunning() {
		t.Fatalf("fixture reconcile: %v", err)
	}
	gen := controller.observation.Generation
	oldSample := controller.observation
	oldSample.Users = append([]tsubasa.ControlUser(nil), oldSample.Users...)
	controller.observation.Users[0].BytesFromClient = 10
	controller.observation.Users[0].BytesToClient = 20
	if restart, err := (&ClientService{}).ResetTrafficByEmail(svc, "alice@test"); err != nil || restart {
		t.Fatalf("manual peer reset: %v restart=%t", err, restart)
	}
	db := database.GetDB()
	assert := func(inUp, inDown, clientUp, clientDown, rawUp, rawDown int64) {
		t.Helper()
		var stored model.Inbound
		var traffic xray.ClientTraffic
		var epoch model.TsubasaCounterGeneration
		var cursor model.TsubasaCounterCursor
		if err := db.First(&stored, ib.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("email = ?", "alice@test").Take(&traffic).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("generation = ?", gen).Take(&epoch).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("generation = ?", gen).Take(&cursor).Error; err != nil {
			t.Fatal(err)
		}
		if !epoch.Active || cursor.RawFrom != rawUp || cursor.RawTo != rawDown ||
			!stored.Enable || !traffic.Enable || stored.Total != 1000 || traffic.Total != 1000 ||
			stored.Up != inUp || stored.Down != inDown || traffic.Up != clientUp || traffic.Down != clientDown ||
			!TsubasaRunning() || controller.starts != 1 || controller.stops != 0 {
			t.Fatalf("reset invalidated independent accounting: inbound=%d/%d client=%d/%d raw=%d/%d",
				stored.Up, stored.Down, traffic.Up, traffic.Down, cursor.RawFrom, cursor.RawTo)
		}
	}
	assert(10, 20, 0, 0, 10, 20)
	var windows []model.ClientTrafficWindow
	if err := db.Where("email = ?", "alice@test").Find(&windows).Error; err != nil || len(windows) != 1 ||
		windows[0].Up != 10 || windows[0].Down != 20 {
		t.Fatal("reset failed to archive exact previous client window")
	}
	if err := ApplyTsubasaAccountingSample(context.Background(), ib.Id, gen, oldSample.CapturedAt, oldSample.Users); err == nil {
		t.Fatal("stale pre-reset raw sample accepted")
	}
	assert(10, 20, 0, 0, 10, 20)
	controller.observation.Users[0].BytesFromClient = 12
	controller.observation.Users[0].BytesToClient = 25
	if err := ReconcileTsubasa(); err != nil {
		t.Fatal(err)
	}
	assert(12, 25, 2, 5, 12, 25)
	if restart, err := svc.ResetInboundTraffic(ib.Id); err != nil || restart {
		t.Fatalf("manual inbound reset: %v restart=%t", err, restart)
	}
	assert(0, 0, 2, 5, 12, 25)
	controller.observation.Users[0].BytesFromClient = 14
	controller.observation.Users[0].BytesToClient = 26
	if err := ReconcileTsubasa(); err != nil {
		t.Fatal(err)
	}
	assert(2, 1, 4, 6, 14, 26)
	if err := db.Where("email = ?", "alice@test").Find(&windows).Error; err != nil || len(windows) != 1 {
		t.Fatal("inbound reset modified independent client usage history")
	}
}

func TestTsubasaManualResetInactiveNeverRevivesOperatorOrExpiredPeer(t *testing.T) {
	f := newQuotaFixture(t)
	controller := installAccountingFixtureController(t)
	a, b := f.clients[0], f.clients[1]
	f.changePeer(t, 0, 30, 0, false, 10, 20)
	f.changePeer(t, 1, 30, f.now.UnixMilli(), true, 10, 20)
	if err := f.db.Model(&model.Inbound{}).Where("id = ?", f.ib.Id).
		UpdateColumns(map[string]any{"total": 300, "enable": false}).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	if restart, err := svc.ResetClientTraffic(f.ib.Id, a.Email); err != nil || restart {
		t.Fatalf("reset of inactive operator-disabled peer failed: %v", err)
	}
	if restart, err := (&ClientService{}).ResetTrafficByEmail(svc, b.Email); err != nil || restart {
		t.Fatalf("reset of expired peer failed: %v", err)
	}
	p := f.project(t)
	if p.Peers[a.Email].State.Eligible() || p.Peers[a.Email].State.OperatorEnabled ||
		p.Peers[b.Email].State.Eligible() || !p.Peers[b.Email].State.Expired ||
		p.Peers[a.Email].State.Up != 0 || p.Peers[b.Email].State.Down != 0 ||
		p.InboundState.Up != 100 || p.InboundState.Down != 200 {
		t.Fatal("inactive reset revived peer or changed independent inbound counters")
	}
	if restart, err := svc.ResetInboundTraffic(f.ib.Id); err != nil || restart {
		t.Fatalf("inactive inbound reset failed: %v", err)
	}
	p = f.project(t)
	if p.InboundState.OperatorEnabled || p.InboundState.Eligible() || len(p.ActiveBindings) != 0 ||
		p.InboundState.Up != 0 || p.InboundState.Down != 0 || controller.starts != 0 {
		t.Fatal("manual reset revived disabled inbound")
	}
	if _, err := svc.ResetInboundTrafficOnSchedule(f.ib.Id); !errors.Is(err, errTsubasaTraffic) {
		t.Fatal("unsupported scheduled reset enabled")
	}
}

func TestTsubasaManualResetRejectsMovedRawBoundary(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	ctx := context.Background()
	// Use an eligible snapshot from a registered generation, then advance its committed high-water
	// while the caller still holds the earlier observation.
	before, err := TsubasaQuotaProjectionSnapshot(f.db, f.inbound.Id, f.started)
	if err != nil {
		t.Fatal(err)
	}
	older := tsubasa.UserObservation{
		Generation: f.generation, Identity: testTsubasaAccountingIdentity,
		StartedAt: f.started, CapturedAt: f.started.Add(time.Second),
		Users: f.sample(5, 6, 7, 8),
	}
	if err := ApplyTsubasaAccountingSample(ctx, f.inbound.Id, f.generation, older.CapturedAt, older.Users); err != nil {
		t.Fatal(err)
	}
	f.apply(t, 2, f.sample(15, 16, 17, 18))
	if err := writeTsubasaUsageReset(ctx, before, f.clients[0].Email, &older); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("reset used stale raw observation boundary: %v", err)
	}
	f.assertUsage(t, 132, 234, 25, 36, 27, 38)
	var windows int64
	if err := f.db.Model(&model.ClientTrafficWindow{}).Where("email = ?", f.clients[0].Email).Count(&windows).Error; err != nil || windows != 0 {
		t.Fatal("rejected reset archived any usage")
	}
}

func TestTsubasaManualResetRejectsRecreatedMembership(t *testing.T) {
	f := newQuotaFixture(t)
	before := f.project(t)
	a := f.clients[0]
	if err := f.db.Where("client_id = ? AND inbound_id = ?", a.Id, f.ib.Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Create(&model.ClientInbound{ClientId: a.Id, InboundId: f.ib.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := writeTsubasaUsageReset(context.Background(), before, a.Email, nil); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("reset applied to recreated membership: %v", err)
	}
	after := f.project(t)
	if after.Peers[a.Email].State.Up != 10 || after.Peers[a.Email].State.Down != 20 {
		t.Fatal("stale reset zeroed replacement membership usage")
	}
}
