package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestTsubasaRuntimeAccountingRequiresExactObservation(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	ctx := context.Background()
	if err := CloseTsubasaAccountingGeneration(ctx, f.inbound.Id, f.generation, f.started.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	next := uuid.NewString()
	started := f.started.Add(2 * time.Second)
	desired := tsubasaDesiredRuntime{inbound: &f.inbound, bindings: f.bindings, now: started}
	sample := tsubasa.UserObservation{
		Generation: next, StartedAt: started, CapturedAt: started.Add(time.Second),
		Identity: testTsubasaAccountingIdentity, Users: f.sample(5, 6, 7, 8),
	}
	sample.Users[0].Since, sample.Users[1].Since = started, started
	wrong := sample
	wrong.Identity = tsubasa.ProcessIdentity{}
	if _, err := newOwnedTsubasaAccounting(ctx, desired, wrong); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("blank identity accepted: %v", err)
	}
	owned, err := newOwnedTsubasaAccounting(ctx, desired, sample)
	if err != nil {
		t.Fatal(err)
	}
	wrong = sample
	wrong.Identity.PIDNamespace = "pid:[4026531837]"
	if err := owned.apply(ctx, wrong); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("different PID namespace accepted: %v", err)
	}
	wrong = sample
	wrong.Identity.StartTicks++
	if err := owned.apply(ctx, wrong); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("reused PID accepted: %v", err)
	}
	f.assertUsage(t, 100, 200, 10, 20, 10, 20)
	if err := owned.apply(ctx, sample); err != nil {
		t.Fatal(err)
	}
	if err := owned.apply(ctx, sample); err != nil {
		t.Fatal(err)
	}
	f.assertUsage(t, 112, 214, 15, 26, 17, 28)
}

func TestTsubasaRuntimeAccountingRecoveryRequiresGoneIdentity(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	ctx := context.Background()
	alive := func(got tsubasa.ProcessIdentity) (bool, error) {
		if got != testTsubasaAccountingIdentity {
			t.Fatal("wrong stored process identity")
		}
		return false, nil
	}
	if err := retireStoppedTsubasaAccounting(ctx, nil, alive); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("live old process generation retired: %v", err)
	}
	failed := func(tsubasa.ProcessIdentity) (bool, error) { return false, errors.New("unreadable process metadata") }
	if err := retireStoppedTsubasaAccounting(ctx, nil, failed); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("unverifiable process generation retired: %v", err)
	}
	f.apply(t, 0, f.sample(1, 2, 3, 4))
	gone := func(got tsubasa.ProcessIdentity) (bool, error) {
		if got != testTsubasaAccountingIdentity {
			t.Fatal("wrong recorded process")
		}
		return true, nil
	}
	if err := retireStoppedTsubasaAccounting(ctx, nil, gone); err != nil {
		t.Fatal(err)
	}
	if err := ApplyTsubasaAccountingSample(ctx, f.inbound.Id, f.generation, f.started.Add(time.Second), f.sample(2, 3, 4, 5)); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("retired process credited: %v", err)
	}
	f.assertUsage(t, 104, 206, 11, 22, 13, 24)
}

func TestTsubasaRuntimeAccountingMissingLegacyIdentityFailsClosed(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	if err := f.db.Model(&model.TsubasaCounterGeneration{}).Where("generation = ?", f.generation).
		UpdateColumn("start_ticks", 0).Error; err != nil {
		t.Fatal(err)
	}
	if err := retireStoppedTsubasaAccounting(context.Background(), nil, func(tsubasa.ProcessIdentity) (bool, error) {
		t.Fatal("legacy incomplete identity must not lead to a process probe")
		return false, nil
	}); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("legacy unknown ownership retired: %v", err)
	}
}

func TestTsubasaRuntimeAccountingMissingNamespaceRecovery(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	if err := f.db.Model(&model.TsubasaCounterGeneration{}).Where("generation = ?", f.generation).
		UpdateColumn("pid_namespace", "").Error; err != nil {
		t.Fatal(err)
	}
	// Check Linux boot identity before PID; legacy rows missing namespace fail closed on the same boot.
	// A positively different boot can retire even an older schema row.
	sameBoot := func(identity tsubasa.ProcessIdentity) (bool, error) {
		if identity.PIDNamespace != "" || identity.BootID != testTsubasaAccountingIdentity.BootID {
			t.Fatal("legacy identity changed")
		}
		return false, errors.New("namespace unknown on this boot")
	}
	if err := retireStoppedTsubasaAccounting(context.Background(), nil, sameBoot); !errors.Is(err, ErrTsubasaAccountingStale) {
		t.Fatalf("legacy namespace accepted on same boot: %v", err)
	}
	rebooted := func(identity tsubasa.ProcessIdentity) (bool, error) {
		if identity.PIDNamespace != "" {
			t.Fatal("legacy namespace unexpectedly reconstructed")
		}
		return true, nil
	}
	if err := retireStoppedTsubasaAccounting(context.Background(), nil, rebooted); err != nil {
		t.Fatal(err)
	}
}

func TestTsubasaRuntimeAccountingKnownStoppedRestoreToken(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	known := &tsubasaOwnedAccounting{
		inboundID: f.inbound.Id, generation: f.generation,
		identity: testTsubasaAccountingIdentity, stopped: true,
	}
	if err := retireStoppedTsubasaAccounting(context.Background(), known, func(tsubasa.ProcessIdentity) (bool, error) {
		t.Fatal("confirmed stopped generation need not probe another process")
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
	var row model.TsubasaCounterGeneration
	if err := f.db.Where("generation = ?", f.generation).Take(&row).Error; err != nil || row.Active {
		t.Fatal("confirmed stopped restore token was not closed")
	}
}

func TestTsubasaRuntimeAccountingMembershipIdentityChangesSnapshot(t *testing.T) {
	f := newTsubasaAccountingFixture(t)
	before := tsubasaDesiredRuntime{inbound: &f.inbound, bindings: f.bindings, now: f.started}
	after := before
	after.bindings = append([]TsubasaAccountingBinding(nil), before.bindings...)
	after.bindings[0].Incarnation = uuid.NewString()
	if before.sameSnapshot(after) {
		t.Fatal("same-name recreated member matched original roster snapshot")
	}
	after.bindings[0] = before.bindings[0]
	after.bindings[0].TrafficID++
	if before.sameSnapshot(after) {
		t.Fatal("replaced traffic row matched original roster snapshot")
	}
}

type accountingFixtureController struct {
	running     bool
	cfg         tsubasa.Config
	observation tsubasa.UserObservation
	starts      int
	stops       int
	polls       int
	onObserve   func()
}

func (c *accountingFixtureController) Running() bool { return c.running }
func (c *accountingFixtureController) ReadyGeneration() string {
	if !c.running {
		return ""
	}
	return c.observation.Generation
}

func (c *accountingFixtureController) Stop(context.Context) error {
	if c.running {
		c.stops++
	}
	c.running = false
	return nil
}

func (c *accountingFixtureController) MatchesConfig(d tsubasa.InboundDraft, now time.Time) bool {
	cfg, on, err := tsubasa.ConfigForInbound(d, now)
	return err == nil && on && c.running && reflect.DeepEqual(c.cfg, cfg)
}

func (c *accountingFixtureController) Reconcile(_ context.Context, d tsubasa.InboundDraft, now time.Time) error {
	cfg, on, err := tsubasa.ConfigForInbound(d, now)
	if err != nil {
		return err
	}
	if !on {
		c.running = false
		return nil
	}
	if !c.running {
		c.running = true
		c.starts++
		c.cfg = cfg
		started := time.Now().UTC()
		c.observation = tsubasa.UserObservation{Generation: uuid.NewString(), StartedAt: started, Identity: testTsubasaAccountingIdentity}
		c.observation.Identity.StartTicks += uint64(c.starts)
		for _, peer := range cfg.Clients {
			c.observation.Users = append(c.observation.Users, tsubasa.ControlUser{
				Name: peer.Name, Since: started.Truncate(time.Second),
			})
		}
	}
	return nil
}

func (c *accountingFixtureController) ObserveUsers(context.Context) (tsubasa.UserObservation, error) {
	if !c.running {
		return tsubasa.UserObservation{}, errors.New("fixture process not running")
	}
	c.polls++
	if c.onObserve != nil {
		c.onObserve()
	}
	c.observation.CapturedAt = time.Now().UTC()
	return c.observation, nil
}

func installAccountingFixtureController(t *testing.T) *accountingFixtureController {
	t.Helper()
	controller := &accountingFixtureController{}
	tsubasaRuntime.operation.Lock()
	tsubasaRuntime.Lock()
	oldController, oldActive, oldPending, oldReady, oldOwned := tsubasaRuntime.controller, tsubasaRuntime.active,
		tsubasaRuntime.pending, tsubasaRuntime.readyGeneration, tsubasaRuntime.owned
	tsubasaRuntime.controller, tsubasaRuntime.owned = controller, nil
	tsubasaRuntime.active, tsubasaRuntime.pending, tsubasaRuntime.readyGeneration = true, false, ""
	tsubasaRuntime.Unlock()
	tsubasaRuntime.operation.Unlock()
	t.Cleanup(func() {
		_ = StopTsubasaRuntime()
		tsubasaRuntime.operation.Lock()
		defer tsubasaRuntime.operation.Unlock()
		tsubasaRuntime.Lock()
		defer tsubasaRuntime.Unlock()
		tsubasaRuntime.controller, tsubasaRuntime.owned = oldController, oldOwned
		tsubasaRuntime.active, tsubasaRuntime.pending, tsubasaRuntime.readyGeneration = oldActive, oldPending, oldReady
	})
	return controller
}

func TestTsubasaRuntimeAccountingReconcileAndStop(t *testing.T) {
	enableTsubasaTest(t)
	setupConflictDB(t)
	controller := installAccountingFixtureController(t)
	svc := &InboundService{}
	ib, _, err := svc.AddInbound(&model.Inbound{
		UserId: 1, Protocol: model.Tsubasa, Port: 15300, Listen: "0.0.0.0",
		Enable: true, Settings: tsubasaTestSettings, Remark: "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	controller.onObserve = func() {
		if TsubasaRunning() {
			t.Fatal("initial process marked running before accounting registration")
		}
	}
	if err := ReconcileTsubasa(); err != nil || !TsubasaRunning() || controller.starts != 1 || controller.polls != 1 {
		t.Fatalf("first accounting reconcile failed: %v", err)
	}
	// A ready-but-unregistered replacement must not reuse the previous
	// confirmed display state, even while the new process itself is healthy.
	generation := controller.observation.Generation
	controller.observation.Generation = uuid.NewString()
	if TsubasaRunning() {
		t.Fatal("replacement generation marked running before ledger commit")
	}
	controller.observation.Generation = generation
	controller.onObserve = func() {
		if !TsubasaRunning() {
			t.Fatal("ordinary accounting poll falsely marked healthy process stopped")
		}
		if TsubasaLinkProfileReady(ib) {
			t.Fatal("advanced link became ready during pending reconciliation")
		}
	}
	db := database.GetDB()
	controller.observation.Users[0].BytesFromClient = 10
	controller.observation.Users[0].BytesToClient = 20
	for range 2 {
		if err := ReconcileTsubasa(); err != nil {
			t.Fatal(err)
		}
	}
	var row model.Inbound
	var traffic xray.ClientTraffic
	if err := db.First(&row, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("email = ?", "alice@test").Take(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	if row.Up != 10 || row.Down != 20 || traffic.Up != 10 || traffic.Down != 20 || controller.starts != 1 || controller.polls != 3 {
		t.Fatal("healthy reconciliation skipped or duplicated counters")
	}
	controller.onObserve = func() {
		if TsubasaRunning() {
			t.Fatal("planned stop remained marked running during final scrape")
		}
	}
	controller.observation.Users[0].BytesToClient = 23
	if _, err := svc.SetInboundEnable(ib.Id, false); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileTsubasa(); err != nil || TsubasaRunning() || controller.stops != 1 || controller.polls != 4 {
		t.Fatalf("controlled stop failed: %v", err)
	}
	if err := db.First(&row, ib.Id).Error; err != nil || row.Down != 23 {
		t.Fatal("controlled stop lost observed tail")
	}
	var active int64
	if err := db.Model(&model.TsubasaCounterGeneration{}).Where("active = ?", true).Count(&active).Error; err != nil || active != 0 {
		t.Fatal("controlled stop left active accounting generation")
	}
}

func TestTsubasaQuotaRuntimeStopsAtSampledCap(t *testing.T) {
	enableTsubasaTest(t)
	setupConflictDB(t)
	controller := installAccountingFixtureController(t)
	svc := &InboundService{}
	settings := strings.Replace(tsubasaTestSettings, `"enable":true`, `"enable":true,"totalGB":30`, 1)
	ib, _, err := svc.AddInbound(&model.Inbound{
		UserId: 1, Protocol: model.Tsubasa, Port: 15300, Listen: "0.0.0.0",
		Enable: true, Total: 40, Settings: settings, Remark: "sampled-quota",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ReconcileTsubasa(); err != nil || !TsubasaRunning() || controller.starts != 1 {
		t.Fatalf("quota fixture failed to start: %v", err)
	}
	// Polling accepts the actual bytes, including overshoot; the cap is
	// a sampled eligibility gate, not a truncation of recorded usage.
	controller.observation.Users[0].BytesFromClient = 20
	controller.observation.Users[0].BytesToClient = 11
	if err := ReconcileTsubasa(); err != nil || TsubasaRunning() || controller.stops != 1 {
		t.Fatalf("peer cap did not stop the old roster in same tick: %v", err)
	}
	if err := ReconcileTsubasa(); err != nil || TsubasaRunning() || controller.starts != 1 {
		t.Fatalf("exhausted peer restarted: %v", err)
	}
	db := database.GetDB()
	var rec model.ClientRecord
	var stat xray.ClientTraffic
	if err := db.Where("email = ?", "alice@test").Take(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("email = ?", rec.Email).Take(&stat).Error; err != nil {
		t.Fatal(err)
	}
	if !rec.Enable || !stat.Enable || rec.TotalGB != 30 || stat.Total != 30 || stat.Up != 20 || stat.Down != 11 {
		t.Fatal("sampled cap changed operator intent or truncated counters")
	}
	// Raising the actual panel quota restores an operator-enabled peer
	// without modifying the previously accumulated counter window.
	edit, err := svc.GetInboundDetail(ib.Id)
	if err != nil {
		t.Fatal(err)
	}
	clients, err := ParseInboundSettingsClients(edit.Settings)
	if err != nil || len(clients) != 1 || clients[0].Email != rec.Email || clients[0].TotalGB != 30 {
		t.Fatalf("fixture quota not in decoded settings: %v", err)
	}
	// Preserve all other config and client metadata, independent of JSON
	// indentation or canonical field ordering.
	var settingsObject map[string]json.RawMessage
	var rawClients []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(edit.Settings), &settingsObject); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(settingsObject["clients"], &rawClients); err != nil {
		t.Fatal(err)
	}
	rawClients[0]["totalGB"] = json.RawMessage("60")
	updatedClients, err := json.Marshal(rawClients)
	if err != nil {
		t.Fatal(err)
	}
	settingsObject["clients"] = updatedClients
	updatedSettings, err := json.Marshal(settingsObject)
	if err != nil {
		t.Fatal(err)
	}
	edit.Settings = string(updatedSettings)
	if _, _, err := svc.UpdateInbound(edit); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileTsubasa(); err != nil || !TsubasaRunning() || controller.starts != 2 {
		t.Fatalf("operator-enabled enlarged quota did not restore peer: %v", err)
	}
	// A new raw generation remains independent from historical totals.
	// The inbound, not the individual peer, now reaches its own cap.
	controller.observation.Users[0].BytesFromClient = 9
	if err := ReconcileTsubasa(); err != nil || TsubasaRunning() || controller.stops != 2 {
		t.Fatalf("inbound cap did not stop the process: %v", err)
	}
	stored, err := svc.GetInboundDetail(ib.Id)
	if err != nil || !stored.Enable || stored.Up != 29 || stored.Down != 11 || stored.Total != 40 {
		t.Fatalf("inbound quota mutated policy or counters: %v", err)
	}
	if err := db.Where("email = ?", rec.Email).Take(&stat).Error; err != nil ||
		!stat.Enable || stat.Total != 60 || stat.Up != 29 || stat.Down != 11 {
		t.Fatal("new generation discarded prior usage")
	}
}
