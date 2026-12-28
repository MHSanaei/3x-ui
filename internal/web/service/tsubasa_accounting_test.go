package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var testTsubasaAccountingIdentity = tsubasa.ProcessIdentity{BootID: "4f8e61ab-b446-442f-ab32-ac52c7252619", PIDNamespace: "pid:[4026531836]", PID: 12345, StartTicks: 42}

type tsubasaAccountingFixture struct {
	db         *gorm.DB
	inbound    model.Inbound
	clients    []model.ClientRecord
	traffic    []xray.ClientTraffic
	bindings   []TsubasaAccountingBinding
	generation string
	started    time.Time
}

func newTsubasaAccountingFixture(t *testing.T) tsubasaAccountingFixture {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "tsubasa-accounting.db"))
	db := database.GetDB()
	f := tsubasaAccountingFixture{
		db: db, generation: uuid.NewString(), started: time.Now().UTC().Truncate(time.Second),
		inbound: model.Inbound{
			UserId: 1, Protocol: model.Tsubasa, Enable: true, Port: 15300,
			Listen: "198.51.100.1", Tag: "tsubasa-accounting", Settings: `{}`, Up: 100, Down: 200,
		},
	}
	if err := db.Create(&f.inbound).Error; err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		email := fmt.Sprintf("accounting-%d@test.invalid", i+1)
		client := model.ClientRecord{
			Email: email, Enable: true, Password: "not-a-real-test-secret",
			SubID: uuid.NewString(), UUID: uuid.NewString(),
		}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		link := model.ClientInbound{ClientId: client.Id, InboundId: f.inbound.Id}
		if err := db.Create(&link).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("client_id = ? AND inbound_id = ?", client.Id, f.inbound.Id).Take(&link).Error; err != nil {
			t.Fatal(err)
		}
		if link.Incarnation == "" {
			t.Fatal("fixture membership incarnation missing")
		}
		traffic := xray.ClientTraffic{
			Email: email, InboundId: f.inbound.Id, Enable: true,
			Up: 10, Down: 20, CounterEpoch: 7,
		}
		if err := db.Create(&traffic).Error; err != nil {
			t.Fatal(err)
		}
		f.clients = append(f.clients, client)
		f.traffic = append(f.traffic, traffic)
		f.bindings = append(f.bindings, TsubasaAccountingBinding{
			ClientID: client.Id, Incarnation: link.Incarnation, Email: email,
			PeerName: tsubasaAccountingPeerName(email), TrafficID: traffic.Id,
		})
	}
	if err := db.First(&f.inbound, f.inbound.Id).Error; err != nil || f.inbound.SnapshotRevision == "" {
		t.Fatalf("fixture inbound revision missing: %v", err)
	}
	if err := BeginTsubasaAccountingGeneration(context.Background(), f.inbound.Id, f.generation, f.started, testTsubasaAccountingIdentity, f.inbound.SnapshotRevision, f.bindings); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f tsubasaAccountingFixture) sample(firstUp, firstDown, secondUp, secondDown int64) []tsubasa.ControlUser {
	return []tsubasa.ControlUser{
		{Name: f.bindings[0].PeerName, Since: f.started, Sessions: 1, Flows: 2, BytesFromClient: firstUp, BytesToClient: firstDown},
		{Name: f.bindings[1].PeerName, Since: f.started, Sessions: 0, Flows: 1, BytesFromClient: secondUp, BytesToClient: secondDown},
	}
}

func (f tsubasaAccountingFixture) apply(t *testing.T, seconds int, sample []tsubasa.ControlUser) {
	t.Helper()
	if err := ApplyTsubasaAccountingSample(context.Background(), f.inbound.Id, f.generation, f.started.Add(time.Duration(seconds)*time.Second), sample); err != nil {
		t.Fatal(err)
	}
}

func (f tsubasaAccountingFixture) assertUsage(t *testing.T, inboundUp, inboundDown, firstUp, firstDown, secondUp, secondDown int64) {
	t.Helper()
	var ib model.Inbound
	if err := f.db.First(&ib, f.inbound.Id).Error; err != nil {
		t.Fatal(err)
	}
	if ib.Up != inboundUp || ib.Down != inboundDown || !ib.Enable {
		t.Fatalf("inbound usage/state = %d/%d/%v, want %d/%d/true", ib.Up, ib.Down, ib.Enable, inboundUp, inboundDown)
	}
	for i, want := range [][2]int64{{firstUp, firstDown}, {secondUp, secondDown}} {
		var traffic xray.ClientTraffic
		if err := f.db.First(&traffic, f.traffic[i].Id).Error; err != nil {
			t.Fatal(err)
		}
		if traffic.Up != want[0] || traffic.Down != want[1] ||
			traffic.CounterEpoch != 7 || !traffic.Enable || traffic.Total != 0 || traffic.ExpiryTime != 0 {
			t.Fatalf("client %d usage/state changed unexpectedly: up=%d down=%d enable=%v epoch=%d", i, traffic.Up, traffic.Down, traffic.Enable, traffic.CounterEpoch)
		}
	}
}

func (f tsubasaAccountingFixture) assertRaw(t *testing.T, want [][2]int64) {
	t.Helper()
	var rows []model.TsubasaCounterCursor
	if err := f.db.Where("generation = ?", f.generation).Order("client_id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d cursor rows, want %d", len(rows), len(want))
	}
	for i, values := range want {
		if rows[i].RawFrom != values[0] || rows[i].RawTo != values[1] {
			t.Fatalf("cursor %d changed unexpectedly: %d/%d", i, rows[i].RawFrom, rows[i].RawTo)
		}
	}
}

func TestTsubasaAccountingMonotonicDeltasAndGeneration(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	first := f.sample(50, 60, 70, 80)
	f.apply(t, 1, first)
	f.assertUsage(t, 220, 340, 60, 80, 80, 100)
	f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
	// Same cumulative sample at the same or a later time is idempotent.
	f.apply(t, 1, first)
	f.apply(t, 2, first)
	f.assertUsage(t, 220, 340, 60, 80, 80, 100)
	var idle xray.ClientTraffic
	if err := f.db.First(&idle, f.traffic[1].Id).Error; err != nil {
		t.Fatal(err)
	}
	if idle.LastOnline != f.started.Add(time.Second).UnixMilli() {
		t.Fatal("unchanged sleeping client falsely refreshed online state")
	}
	// Only new raw bytes accrue; inbound total is the sum of accepted deltas,
	// not the current client's independent usage window.
	second := f.sample(55, 65, 71, 80)
	f.apply(t, 3, second)
	f.assertUsage(t, 226, 345, 65, 85, 81, 100)
	// A new generation cannot be registered until the old one is closed.
	next := uuid.NewString()
	if err := BeginTsubasaAccountingGeneration(context.Background(), f.inbound.Id, next,
		f.started.Add(4*time.Second), testTsubasaAccountingIdentity, f.inbound.SnapshotRevision, f.bindings); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("overlapping generation accepted: %v", err)
	}
	if err := CloseTsubasaAccountingGeneration(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := CloseTsubasaAccountingGeneration(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(4*time.Second)); err != nil {
		t.Fatal("duplicate close failed")
	}
	if err := BeginTsubasaAccountingGeneration(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(5*time.Second), testTsubasaAccountingIdentity, f.inbound.SnapshotRevision, f.bindings); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("closed generation token reused: %v", err)
	}
	if err := BeginTsubasaAccountingGeneration(context.Background(), f.inbound.Id, next,
		f.started.Add(5*time.Second), testTsubasaAccountingIdentity, f.inbound.SnapshotRevision, f.bindings); err != nil {
		t.Fatal(err)
	}
	if err := ApplyTsubasaAccountingSample(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(6*time.Second), f.sample(999, 999, 999, 999)); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("old generation accepted: %v", err)
	}
	// The new process starts from zero; previous usage survives.
	f.generation = next
	f.started = f.started.Add(5 * time.Second)
	f.apply(t, 1, f.sample(1, 2, 3, 4))
	f.assertUsage(t, 230, 351, 66, 87, 84, 104)
	f.assertRaw(t, [][2]int64{{1, 2}, {3, 4}})
}

func TestTsubasaAccountingRejectsMalformedAndRegression(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	duplicate := f.sample(51, 61, 71, 81)
	duplicate[1].Name = duplicate[0].Name
	unknown := f.sample(51, 61, 71, 81)
	unknown[1].Name = "unregistered-peer"
	switchedSince := f.sample(51, 61, 71, 81)
	switchedSince[1].Since = switchedSince[1].Since.Add(time.Second)
	negative := f.sample(51, 61, -1, 81)
	for _, tc := range []struct {
		name string
		rows []tsubasa.ControlUser
		at   time.Time
		want error
	}{
		{"duplicate", duplicate, f.started.Add(2 * time.Second), ErrTsubasaAccountingInvalid},
		{"missing", f.sample(51, 61, 71, 81)[:1], f.started.Add(2 * time.Second), ErrTsubasaAccountingStale},
		{"unknown", unknown, f.started.Add(2 * time.Second), ErrTsubasaAccountingStale},
		{"negative", negative, f.started.Add(2 * time.Second), ErrTsubasaAccountingInvalid},
		{"counter decrease", f.sample(51, 61, 69, 81), f.started.Add(2 * time.Second), ErrTsubasaCounterRegression},
		{"epoch change", switchedSince, f.started.Add(2 * time.Second), ErrTsubasaCounterRegression},
		{"out of order", f.sample(51, 61, 71, 81), f.started, ErrTsubasaCounterRegression},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ApplyTsubasaAccountingSample(context.Background(), f.inbound.Id, f.generation, tc.at, tc.rows); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			f.assertUsage(t, 220, 340, 60, 80, 80, 100)
			f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
		})
	}
}

func TestTsubasaAccountingRejectsReincarnatedMembershipAndRollback(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	// The first row would have accrued before the second, so the second's
	// changed incarnation must roll back the entire transaction and cursor.
	clientID := f.clients[1].Id
	if err := f.db.Where("client_id = ? AND inbound_id = ?", clientID, f.inbound.Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Create(&model.ClientInbound{ClientId: clientID, InboundId: f.inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	var link model.ClientInbound
	if err := f.db.Where("client_id = ? AND inbound_id = ?", clientID, f.inbound.Id).Take(&link).Error; err != nil {
		t.Fatal(err)
	}
	if link.Incarnation == f.bindings[1].Incarnation || link.Incarnation == "" {
		t.Fatal("fixture did not recreate membership")
	}
	if err := ApplyTsubasaAccountingSample(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(2*time.Second), f.sample(51, 61, 71, 81)); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("stale membership accepted: %v", err)
	}
	f.assertUsage(t, 220, 340, 60, 80, 80, 100)
	f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
}

func TestTsubasaAccountingRejectsRecreatedClient(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	client := f.clients[1]
	if err := f.db.Where("client_id = ?", client.Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Delete(&client).Error; err != nil {
		t.Fatal(err)
	}
	client.Id += 100
	if err := f.db.Select("id", "email", "uuid", "password", "sub_id", "enable").Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: f.inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := ApplyTsubasaAccountingSample(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(2*time.Second), f.sample(51, 61, 71, 81)); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("sample credited a recreated client with same email: %v", err)
	}
	f.assertUsage(t, 220, 340, 60, 80, 80, 100)
	f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
}

func TestTsubasaAccountingRejectsReplacedTrafficRow(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	var replacement xray.ClientTraffic
	if err := f.db.First(&replacement, f.traffic[1].Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Delete(&replacement).Error; err != nil {
		t.Fatal(err)
	}
	replacement.Id += 100
	if err := f.db.Create(&replacement).Error; err != nil {
		t.Fatal(err)
	}
	if err := ApplyTsubasaAccountingSample(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(2*time.Second), f.sample(51, 61, 71, 81)); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("sample credited replacement traffic row: %v", err)
	}
	f.traffic[1].Id = replacement.Id
	f.assertUsage(t, 220, 340, 60, 80, 80, 100)
	f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
}

func TestTsubasaAccountingRejectsInvalidRegistration(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	if err := CloseTsubasaAccountingGeneration(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	next := uuid.NewString()
	bindings := append([]TsubasaAccountingBinding(nil), f.bindings...)
	bindings[1].Incarnation = "stale-incarnation"
	if err := BeginTsubasaAccountingGeneration(context.Background(), f.inbound.Id, next,
		f.started.Add(2*time.Second), testTsubasaAccountingIdentity, f.inbound.SnapshotRevision, bindings); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("registered stale membership: %v", err)
	}
	for _, mdl := range []any{&model.TsubasaCounterGeneration{}, &model.TsubasaCounterCursor{}} {
		var rows int64
		if err := f.db.Model(mdl).Where("generation = ?", next).Count(&rows).Error; err != nil || rows != 0 {
			t.Fatalf("invalid registration left a partial ledger: %v", err)
		}
	}
}

func TestTsubasaAccountingRollsBackDatabaseFailureAndRetries(t *testing.T) {
	if database.IsPostgres() {
		t.Skip("SQLite trigger fixture")
	}
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	if err := f.db.Exec(`CREATE TRIGGER fail_tsubasa_accounting
BEFORE UPDATE OF up, down ON inbounds BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	sample := f.sample(51, 61, 71, 81)
	if err := ApplyTsubasaAccountingSample(context.Background(), f.inbound.Id, f.generation,
		f.started.Add(2*time.Second), sample); err == nil {
		t.Fatal("injected transaction failure ignored")
	}
	f.assertUsage(t, 220, 340, 60, 80, 80, 100)
	f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
	if err := f.db.Exec("DROP TRIGGER fail_tsubasa_accounting").Error; err != nil {
		t.Fatal(err)
	}
	f.apply(t, 2, sample)
	f.assertUsage(t, 222, 342, 61, 81, 81, 101)
	f.assertRaw(t, [][2]int64{{51, 61}, {71, 81}})
}

func TestTsubasaAccountingSaturatesWithoutOverflow(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	max := database.TrafficMax
	f.apply(t, 1, f.sample(math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64))
	f.assertUsage(t, max, max, max, max, max, max)
	f.assertRaw(t, [][2]int64{{math.MaxInt64, math.MaxInt64}, {math.MaxInt64, math.MaxInt64}})
	f.apply(t, 2, f.sample(math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64))
	f.assertUsage(t, max, max, max, max, max, max)
}

func TestTsubasaAccountingPreservesIndependentCounterWindows(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	// Model a future independent usage-window reset: only client usage
	// counters change; raw sidecar cursor is deliberately untouched.
	if err := f.db.Model(&xray.ClientTraffic{}).Where("id = ?", f.traffic[0].Id).
		Updates(map[string]any{"up": 0, "down": 0}).Error; err != nil {
		t.Fatal(err)
	}
	f.apply(t, 2, f.sample(51, 61, 71, 81))
	f.assertUsage(t, 222, 342, 1, 1, 81, 101)
	f.assertRaw(t, [][2]int64{{51, 61}, {71, 81}})
}

func (f tsubasaAccountingFixture) finalObservation(users []tsubasa.ControlUser) tsubasa.UserObservation {
	return tsubasa.UserObservation{
		Generation: f.generation, Identity: testTsubasaAccountingIdentity, StartedAt: f.started,
		CapturedAt: f.started.Add(2 * time.Second), Users: users,
	}
}

func (f tsubasaAccountingFixture) assertClosed(t *testing.T, active bool) {
	t.Helper()
	var epoch model.TsubasaCounterGeneration
	if err := f.db.Where("generation = ?", f.generation).Take(&epoch).Error; err != nil {
		t.Fatal(err)
	}
	if epoch.Active != active || (active && epoch.ClosedAt != 0) || (!active &&
		(epoch.ClosedAt != f.started.Add(3*time.Second).UnixMilli() ||
			epoch.LastSampleAt != f.started.Add(2*time.Second).UnixMilli())) {
		t.Fatalf("unexpected generation final state: active=%v closed=%d sampled=%d", epoch.Active, epoch.ClosedAt, epoch.LastSampleAt)
	}
}

func TestTsubasaAccountingFinalRetainsOnlyExactBindings(t *testing.T) {
	for _, mode := range []string{"detached", "reincarnated", "replaced traffic", "shared"} {
		t.Run(mode, func(t *testing.T) {
			f := newTsubasaAccountingFixture(t)
			f.apply(t, 1, f.sample(50, 60, 70, 80))
			client := f.clients[1]
			switch mode {
			case "detached", "reincarnated":
				if err := f.db.Where("client_id = ? AND inbound_id = ?", client.Id, f.inbound.Id).
					Delete(&model.ClientInbound{}).Error; err != nil {
					t.Fatal(err)
				}
				if mode == "reincarnated" {
					if err := f.db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: f.inbound.Id}).Error; err != nil {
						t.Fatal(err)
					}
				}
			case "replaced traffic":
				replacement := f.traffic[1]
				if err := f.db.Delete(&replacement).Error; err != nil {
					t.Fatal(err)
				}
				replacement.Id += 100
				replacement.Up, replacement.Down = 80, 100
				if err := f.db.Create(&replacement).Error; err != nil {
					t.Fatal(err)
				}
				f.traffic[1].Id = replacement.Id
			case "shared":
				other := model.Inbound{Protocol: model.VLESS, Port: 15301, Tag: "shared-fixture", Settings: "{}"}
				if err := f.db.Create(&other).Error; err != nil {
					t.Fatal(err)
				}
				if err := f.db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: other.Id}).Error; err != nil {
					t.Fatal(err)
				}
			}
			sample := f.finalObservation(f.sample(55, 67, 700, 800))
			if err := ApplyTsubasaAccountingSample(t.Context(), f.inbound.Id, sample.Generation, sample.CapturedAt, sample.Users); !errors.Is(err, ErrTsubasaAccountingStale) {
				t.Fatalf("live accounting accepted changed membership: %v", err)
			}
			f.assertUsage(t, 220, 340, 60, 80, 80, 100)
			f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
			if err := finalizeTsubasaAccountingSample(t.Context(), f.inbound.Id, sample, f.started.Add(3*time.Second)); err != nil {
				t.Fatal(err)
			}
			f.assertUsage(t, 225, 347, 65, 87, 80, 100)
			f.assertRaw(t, [][2]int64{{55, 67}, {70, 80}})
			f.assertClosed(t, false)
			if err := finalizeTsubasaAccountingSample(t.Context(), f.inbound.Id, sample, f.started.Add(3*time.Second)); !errors.Is(err, ErrTsubasaAccountingStale) {
				t.Fatalf("final sample reapplied: %v", err)
			}
			f.assertUsage(t, 225, 347, 65, 87, 80, 100)
		})
	}
}

func TestTsubasaAccountingFinalMissingInboundNeverChargesAnyClient(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	if err := f.db.Delete(&f.inbound).Error; err != nil {
		t.Fatal(err)
	}
	sample := f.finalObservation(f.sample(55, 67, 700, 800))
	if err := finalizeTsubasaAccountingSample(t.Context(), f.inbound.Id, sample, f.started.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	f.assertClosed(t, false)
	f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
	for i, want := range [][2]int64{{60, 80}, {80, 100}} {
		var traffic xray.ClientTraffic
		if err := f.db.First(&traffic, f.traffic[i].Id).Error; err != nil ||
			traffic.Up != want[0] || traffic.Down != want[1] {
			t.Fatalf("missing inbound charged client %d: %d/%d %v", i, traffic.Up, traffic.Down, err)
		}
	}
}

func TestTsubasaAccountingFinalRejectsBadObservationEvenWhenPeerRemoved(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	if err := f.db.Where("client_id = ?", f.clients[1].Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	regressed := f.finalObservation(f.sample(55, 67, 69, 80))
	wrongIdentity := f.finalObservation(f.sample(55, 67, 70, 80))
	wrongIdentity.Identity.StartTicks++
	missingPeer := f.finalObservation(f.sample(55, 67, 70, 80)[:1])
	for _, tc := range []struct {
		sample tsubasa.UserObservation
		want   error
	}{
		{regressed, ErrTsubasaCounterRegression}, {wrongIdentity, ErrTsubasaAccountingStale}, {missingPeer, ErrTsubasaAccountingStale},
	} {
		if err := finalizeTsubasaAccountingSample(t.Context(), f.inbound.Id, tc.sample, f.started.Add(3*time.Second)); !errors.Is(err, tc.want) {
			t.Fatalf("invalid final sample error=%v want %v", err, tc.want)
		}
		f.assertUsage(t, 220, 340, 60, 80, 80, 100)
		f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
		f.assertClosed(t, true)
	}
}

func TestTsubasaAccountingFinalDatabaseFailureRollsBackClosure(t *testing.T) {
	if database.IsPostgres() {
		t.Skip("SQLite trigger fixture")
	}
	f := newTsubasaAccountingFixture(t)
	f.apply(t, 1, f.sample(50, 60, 70, 80))
	if err := f.db.Where("client_id = ?", f.clients[1].Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Exec(`CREATE TRIGGER fail_tsubasa_final
BEFORE UPDATE OF active ON tsubasa_counter_generations BEGIN SELECT RAISE(ABORT, 'fixture final failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	sample := f.finalObservation(f.sample(55, 67, 700, 800))
	if err := finalizeTsubasaAccountingSample(t.Context(), f.inbound.Id, sample, f.started.Add(3*time.Second)); err == nil {
		t.Fatal("generation closure failure swallowed")
	}
	f.assertUsage(t, 220, 340, 60, 80, 80, 100)
	f.assertRaw(t, [][2]int64{{50, 60}, {70, 80}})
	f.assertClosed(t, true)
	if err := f.db.Exec("DROP TRIGGER fail_tsubasa_final").Error; err != nil {
		t.Fatal(err)
	}
	if err := finalizeTsubasaAccountingSample(t.Context(), f.inbound.Id, sample, f.started.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	f.assertUsage(t, 225, 347, 65, 87, 80, 100)
	f.assertClosed(t, false)
}
