package service

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestTsubasaQuotaThresholds(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name                                  string
		enabled                               bool
		expiry, total, up, down               int64
		eligible, expired, exhausted, invalid bool
	}{
		{name: "unlimited saturated", enabled: true, up: database.TrafficMax, down: database.TrafficMax, eligible: true},
		{name: "one-byte remaining", enabled: true, total: 100, up: 50, down: 49, eligible: true},
		{name: "exact", enabled: true, total: 100, up: 50, down: 50, exhausted: true},
		{name: "over", enabled: true, total: 100, up: 99, down: 2, exhausted: true},
		{name: "no overflow", enabled: true, total: database.TrafficMax, up: database.TrafficMax - 1, down: database.TrafficMax, exhausted: true},
		{name: "manual off", total: 100, up: 0, down: 0},
		{name: "manual off over-cap", total: 100, up: 100, exhausted: true},
		{name: "expiry equality", enabled: true, expiry: now.UnixMilli(), expired: true},
		{name: "future expiry", enabled: true, expiry: now.Add(time.Second).UnixMilli(), eligible: true},
		{name: "negative expiry", enabled: true, expiry: -1, invalid: true},
		{name: "negative quota", enabled: true, total: -1, invalid: true},
		{name: "invalid huge quota", enabled: true, total: math.MaxInt64, invalid: true},
		{name: "negative usage unlimited", enabled: true, up: -1, invalid: true},
		{name: "invalid huge usage unlimited", enabled: true, down: math.MaxInt64, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ComputeTsubasaQuotaState(tc.enabled, tc.expiry, tc.total, tc.up, tc.down, now)
			if tc.invalid {
				if !errors.Is(err, errTsubasaQuotaSnapshot) {
					t.Fatalf("malformed state accepted: %v", err)
				}
				return
			}
			if err != nil || got.Eligible() != tc.eligible || got.Expired != tc.expired || got.Exhausted != tc.exhausted || got.OperatorEnabled != tc.enabled {
				t.Fatalf("unexpected effective state: %+v %v", got, err)
			}
		})
	}
}

type quotaFixture struct {
	db      *gorm.DB
	ib      model.Inbound
	clients []model.ClientRecord
	stats   []xray.ClientTraffic
	now     time.Time
}

func newQuotaFixture(t *testing.T) quotaFixture {
	t.Helper()
	setupConflictDB(t)
	f := quotaFixture{
		db: database.GetDB(), now: time.Now().UTC(),
		ib: model.Inbound{
			UserId: 1, Protocol: model.Tsubasa, Enable: true, Port: 15300, Listen: "0.0.0.0",
			Tag: "quota-fixture", Settings: `{"tunnelAddress":"10.42.0.1/24","clients":[]}`,
			Up: 100, Down: 200,
		},
	}
	if err := f.db.Create(&f.ib).Error; err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		c := model.ClientRecord{
			Email: fmt.Sprintf("quota-%d@test.invalid", i), SubID: uuid.NewString(),
			UUID: uuid.NewString(), Enable: true, Password: fmt.Sprintf("fixture-only-password-%d", i),
			AllowedIPs: fmt.Sprintf("10.42.0.%d/32", i+2),
		}
		if err := f.db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err := f.db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: f.ib.Id}).Error; err != nil {
			t.Fatal(err)
		}
		stat := xray.ClientTraffic{Email: c.Email, InboundId: f.ib.Id, Enable: true, Up: 10, Down: 20}
		if err := f.db.Create(&stat).Error; err != nil {
			t.Fatal(err)
		}
		f.clients = append(f.clients, c)
		f.stats = append(f.stats, stat)
	}
	return f
}

func (f quotaFixture) project(t *testing.T) TsubasaQuotaProjection {
	t.Helper()
	var p TsubasaQuotaProjection
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var err error
		p, err = ReadTsubasaQuotaProjection(tx, f.ib.Id, f.now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f quotaFixture) changePeer(t *testing.T, i int, total, expiry int64, enabled bool, up, down int64) {
	t.Helper()
	if err := f.db.Model(&model.ClientRecord{}).Where("id = ?", f.clients[i].Id).
		UpdateColumns(map[string]any{"total_gb": total, "expiry_time": expiry, "enable": enabled}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&xray.ClientTraffic{}).Where("id = ?", f.stats[i].Id).
		UpdateColumns(map[string]any{"total": total, "expiry_time": expiry, "enable": enabled, "up": up, "down": down}).Error; err != nil {
		t.Fatal(err)
	}
}

func TestTsubasaQuotaNormalizedProjection(t *testing.T) {
	f := newQuotaFixture(t)
	a, b := f.clients[0], f.clients[1]
	f.changePeer(t, 0, 30, 0, true, 10, 20)
	p := f.project(t)
	if p.Peers[a.Email].State.Eligible() || !p.Peers[a.Email].State.OperatorEnabled ||
		!p.Peers[a.Email].State.Exhausted || len(p.ActiveBindings) != 1 || p.ActiveBindings[0].ClientID != b.Id {
		t.Fatal("peer quota incorrectly projected")
	}
	// Fresh subscription and adapter both see exactly the same active gate.
	if _, ok := p.AuthorizedPeer(a.Email, a.SubID); ok {
		t.Fatal("depleted peer was authorized")
	}
	if _, ok := p.AuthorizedPeer(b.Email, a.SubID); ok {
		t.Fatal("another subscription identity was authorized")
	}
	if _, ok := p.AuthorizedPeer(b.Email, b.SubID); !ok {
		t.Fatal("eligible authorized peer was omitted")
	}
	draft := tsubasaDraft(p.EffectiveInbound)
	if _, _, ok := tsubasa.ActivePeer(draft, f.now, a.Email); ok {
		t.Fatal("depleted peer entered adapter roster")
	}
	if _, _, ok := tsubasa.ActivePeer(draft, f.now, b.Email); !ok {
		t.Fatal("eligible peer missing from adapter roster")
	}
	// Reading the projection must never reset persisted policy, flags, or usage.
	var stored model.ClientRecord
	var stat xray.ClientTraffic
	if err := f.db.First(&stored, a.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.First(&stat, f.stats[0].Id).Error; err != nil {
		t.Fatal(err)
	}
	if !stored.Enable || stored.TotalGB != 30 || !stat.Enable || stat.Total != 30 || stat.Up != 10 || stat.Down != 20 {
		t.Fatal("projection modified server-owned records")
	}
	// Inbound cap gates both peers even when their individual caps permit use.
	if err := f.db.Model(&model.Inbound{}).Where("id = ?", f.ib.Id).UpdateColumn("total", 300).Error; err != nil {
		t.Fatal(err)
	}
	p = f.project(t)
	if p.InboundState.Eligible() || !p.InboundState.OperatorEnabled || !p.InboundState.Exhausted ||
		p.EffectiveInbound.Enable || len(p.ActiveBindings) != 0 {
		t.Fatal("inbound quota did not gate entire roster")
	}
	if _, ok := p.AuthorizedPeer(b.Email, b.SubID); ok {
		t.Fatal("inbound-depleted peer authorized")
	}
}

func TestTsubasaQuotaManualOffAndExpiryNeverRevive(t *testing.T) {
	f := newQuotaFixture(t)
	f.changePeer(t, 0, 30, 0, false, 10, 20)
	f.changePeer(t, 1, 0, f.now.UnixMilli(), true, 0, 0)
	p := f.project(t)
	if len(p.ActiveBindings) != 0 || !p.Peers[f.clients[0].Email].State.Exhausted || !p.Peers[f.clients[1].Email].State.Expired {
		t.Fatal("manual disable/expiry not respected")
	}
	// A panel usage reset / limit increase never flips operator intent.
	f.changePeer(t, 0, 100, 0, false, 0, 0)
	p = f.project(t)
	if len(p.ActiveBindings) != 0 || p.Peers[f.clients[0].Email].State.Exhausted ||
		p.Peers[f.clients[0].Email].State.OperatorEnabled {
		t.Fatal("manually disabled or expired peer revived")
	}
	// Explicit re-enable only changes the first (unexpired) peer.
	f.changePeer(t, 0, 100, 0, true, 0, 0)
	p = f.project(t)
	if len(p.ActiveBindings) != 1 || p.ActiveBindings[0].ClientID != f.clients[0].Id {
		t.Fatal("eligible peer did not become active")
	}
}

func TestTsubasaQuotaRejectsMissingDriftedOrSharedMembership(t *testing.T) {
	for _, tc := range []string{"missing", "limit drift", "enable drift", "expiry drift", "reset drift", "negative usage", "shared"} {
		t.Run(tc, func(t *testing.T) {
			f := newQuotaFixture(t)
			stat := f.db.Model(&xray.ClientTraffic{}).Where("id = ?", f.stats[0].Id)
			var err error
			switch tc {
			case "missing":
				err = stat.Delete(&xray.ClientTraffic{}).Error
			case "limit drift":
				err = stat.UpdateColumn("total", 50).Error
			case "enable drift":
				err = stat.UpdateColumn("enable", false).Error
			case "expiry drift":
				err = stat.UpdateColumn("expiry_time", f.now.UnixMilli()).Error
			case "reset drift":
				err = stat.UpdateColumn("reset", 1).Error
			case "negative usage":
				err = stat.UpdateColumn("up", -1).Error
			case "shared":
				other := model.Inbound{UserId: 1, Protocol: model.VLESS, Tag: "other", Port: 12345, Settings: "{}"}
				if err := f.db.Create(&other).Error; err != nil {
					t.Fatal(err)
				}
				err = f.db.Create(&model.ClientInbound{ClientId: f.clients[0].Id, InboundId: other.Id}).Error
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := ReadTsubasaQuotaProjection(f.db, f.ib.Id, f.now); err == nil || got.EffectiveInbound != nil {
				t.Fatalf("%s snapshot was accepted: %v", tc, err)
			}
		})
	}
}

func TestTsubasaQuotaProjectionRetainsExactCurrentMembership(t *testing.T) {
	f := newQuotaFixture(t)
	before := f.project(t)
	a := f.clients[0]
	old := before.Peers[a.Email].Binding
	if err := f.db.Where("client_id = ? AND inbound_id = ?", a.Id, f.ib.Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Create(&model.ClientInbound{ClientId: a.Id, InboundId: f.ib.Id}).Error; err != nil {
		t.Fatal(err)
	}
	after := f.project(t)
	current := after.Peers[a.Email].Binding
	if old.ClientID != current.ClientID || old.PeerName != current.PeerName || old.TrafficID != current.TrafficID ||
		old.Incarnation == current.Incarnation || current.Incarnation == "" {
		t.Fatal("projection reused stale normalized membership identity")
	}
}

func TestTsubasaQuotaExcludedFromGenericDepletionAndReset(t *testing.T) {
	f := newQuotaFixture(t)
	a, b := f.clients[0], f.clients[1]
	f.changePeer(t, 0, 30, 0, true, 10, 20)
	f.changePeer(t, 1, 30, 0, false, 10, 20)
	if err := f.db.Model(&model.Inbound{}).Where("id = ?", f.ib.Id).UpdateColumn("total", 300).Error; err != nil {
		t.Fatal(err)
	}
	ordinary := model.Inbound{
		UserId: 1, Protocol: model.VLESS, Tag: "ordinary", Port: 12345, Enable: true,
		Total: 30, Up: 20, Down: 10,
		Settings: `{"clients":[{"email":"ordinary@test.invalid","id":"11111111-1111-4111-8111-111111111111","enable":true}]}`,
	}
	if err := f.db.Create(&ordinary).Error; err != nil {
		t.Fatal(err)
	}
	rec := model.ClientRecord{Email: "ordinary@test.invalid", Enable: true, TotalGB: 30}
	if err := f.db.Create(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ordinary.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Create(&xray.ClientTraffic{Email: rec.Email, InboundId: ordinary.Id, Enable: true, Total: 30, Up: 20, Down: 10}).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	batch := newTrafficMutationBatch()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		_, count, _, err := svc.disableInvalidClients(tx, batch)
		if err != nil {
			return err
		}
		if count != 1 {
			t.Fatalf("generic client depletion touched Tsubasa: %d", count)
		}
		_, count, err = svc.disableInvalidInbounds(tx, batch)
		if err != nil {
			return err
		}
		if count != 1 {
			t.Fatalf("generic inbound depletion touched Tsubasa: %d", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p := f.project(t)
	if !p.InboundState.OperatorEnabled || !p.Peers[a.Email].State.OperatorEnabled || p.Peers[b.Email].State.OperatorEnabled {
		t.Fatal("generic depletion mutated Tsubasa operator intent")
	}
	ids, err := quotaDisabledInboundIDs(f.db, f.now.UnixMilli())
	if err != nil || slices.Contains(ids, f.ib.Id) || !slices.Contains(ids, ordinary.Id) {
		t.Fatal("generic inbound quota restore included Tsubasa")
	}
	emails, err := quotaDisabledEmails(f.db, nil)
	if err != nil || slices.Contains(emails, a.Email) || slices.Contains(emails, b.Email) || !slices.Contains(emails, rec.Email) {
		t.Fatal("generic peer quota restore included Tsubasa")
	}
	if (&ClientService{}).renewalReenables(b.Email, 100, 0) {
		t.Fatal("generic quota renewal revived manual Tsubasa disable")
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		affected, err := zeroClientTraffics(tx, nil, nil)
		if err == nil && affected != 1 {
			t.Fatalf("generic global reset touched Tsubasa: %d", affected)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p = f.project(t)
	if p.Peers[a.Email].State.Up != 10 || p.Peers[a.Email].State.Down != 20 ||
		p.Peers[b.Email].State.OperatorEnabled || p.InboundState.Up != 100 || p.InboundState.Down != 200 {
		t.Fatal("generic reset modified independent Tsubasa counters or flags")
	}
	var windows int64
	if err := f.db.Model(&model.ClientTrafficWindow{}).Where("email IN ?", []string{a.Email, b.Email}).Count(&windows).Error; err != nil || windows != 0 {
		t.Fatal("generic reset archived Tsubasa window without resetting it")
	}
}
