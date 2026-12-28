package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type rosterReloadFixture struct {
	*accountingFixtureController
	reloads   int
	uncertain bool
}

func (c *rosterReloadFixture) ReloadRoster(ctx context.Context, d tsubasa.InboundDraft, now time.Time) (tsubasa.UserObservation, tsubasa.UserObservation, bool, error) {
	var empty tsubasa.UserObservation
	cfg, on, err := tsubasa.ConfigForInbound(d, now)
	if err != nil || !on {
		return empty, empty, false, err
	}
	if TsubasaRunning() {
		return empty, empty, true, errors.New("fixture reload still advertised ready")
	}
	c.reloads++
	if c.uncertain {
		return empty, empty, true, errors.New("fixture uncertain acknowledgement")
	}
	before, err := c.ObserveUsers(ctx)
	if err != nil {
		return empty, empty, true, err
	}
	before.Users = slices.Clone(before.Users)
	c.cfg = cfg
	c.observation.Users[0].BytesFromClient += 5
	c.observation.Users[0].BytesToClient += 7
	after, err := c.ObserveUsers(ctx)
	return before, after, true, err
}

func TestTsubasaRuntimeAccountingSameBindingReload(t *testing.T) {
	enableTsubasaTest(t)
	setupConflictDB(t)
	base := installAccountingFixtureController(t)
	ctl := &rosterReloadFixture{accountingFixtureController: base}
	tsubasaRuntime.Lock()
	tsubasaRuntime.controller = ctl
	tsubasaRuntime.Unlock()
	svc := &InboundService{}
	ib, _, err := svc.AddInbound(&model.Inbound{UserId: 1, Protocol: model.Tsubasa, Port: 15300, Listen: "0.0.0.0", Enable: true, Settings: tsubasaTestSettings, Remark: "reload"})
	if err != nil {
		t.Fatal(err)
	}
	if err = ReconcileTsubasa(); err != nil || !TsubasaRunning() {
		t.Fatalf("fixture launch: %v", err)
	}
	generation := ctl.ReadyGeneration()
	ctl.observation.Users[0].BytesFromClient = 10
	ctl.observation.Users[0].BytesToClient = 20
	if err = ReconcileTsubasa(); err != nil {
		t.Fatal(err)
	}
	rotate := func(old, next string) {
		t.Helper()
		edit, e := svc.GetInboundDetail(ib.Id)
		if e != nil {
			t.Fatal(e)
		}
		edit.Settings = strings.Replace(edit.Settings, old, next, 1)
		if _, _, e = svc.UpdateInbound(edit); e != nil {
			t.Fatal(e)
		}
	}
	rotate("not-a-real-password-for-test", "rotated-password-test-fixture")
	if err = ReconcileTsubasa(); err != nil || !TsubasaRunning() || ctl.ReadyGeneration() != generation || ctl.starts != 1 || ctl.stops != 0 || ctl.reloads != 1 {
		t.Fatalf("same-binding reload replaced healthy process: %v", err)
	}
	// A later identical poll must not count the observation twice.
	if err = ReconcileTsubasa(); err != nil {
		t.Fatal(err)
	}
	var row model.Inbound
	var traffic xray.ClientTraffic
	db := database.GetDB()
	if err = db.First(&row, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Where("email = ?", "alice@test").Take(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	if row.Up != 15 || row.Down != 27 || traffic.Up != 15 || traffic.Down != 27 {
		t.Fatal("reload counters lost or duplicated")
	}
	ctl.uncertain = true
	rotate("rotated-password-test-fixture", "newer-password-test-fixture")
	if err = ReconcileTsubasa(); err == nil || TsubasaRunning() || ctl.Running() || ctl.stops != 1 {
		t.Fatalf("uncertain reload kept old core serving: %v", err)
	}
}
