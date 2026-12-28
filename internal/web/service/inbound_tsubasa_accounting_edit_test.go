package service

import (
	"errors"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestTsubasaInboundEditPreservesServerUsage(t *testing.T) {
	enableTsubasaTest(t)
	setupConflictDB(t)
	svc := &InboundService{}
	created, _, err := svc.AddInbound(&model.Inbound{
		UserId: 1, Protocol: model.Tsubasa, Port: 15300, Listen: "0.0.0.0",
		Settings: tsubasaTestSettings, Remark: "before",
	})
	if err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	if err := db.Model(&model.Inbound{}).Where("id = ?", created.Id).
		UpdateColumns(map[string]any{"up": 10, "down": 20, "last_traffic_reset_time": 1234}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "alice@test").
		UpdateColumns(map[string]any{"up": 3, "down": 4}).Error; err != nil {
		t.Fatal(err)
	}
	edit, err := svc.GetInboundDetail(created.Id)
	if err != nil {
		t.Fatal(err)
	}
	if edit.TsubasaRevision == "" || len(edit.ClientStats) != 1 {
		t.Fatal("missing test revision or normalized stats")
	}
	// A later accounting tick updates counters only, without changing the
	// structural revision used to guard the whole-roster edit.
	if err := db.Model(&model.Inbound{}).Where("id = ?", created.Id).
		UpdateColumns(map[string]any{"up": 101, "down": 202}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "alice@test").
		UpdateColumns(map[string]any{"up": 31, "down": 42}).Error; err != nil {
		t.Fatal(err)
	}
	// The actual browser may send stale values; malicious payloads can also
	// set their own counters and try to inject fake traffic rows.
	edit.Remark = "after"
	edit.Up = 9999
	edit.Down = -9999
	edit.LastTrafficResetTime = 9999
	edit.ClientStats[0].Up = 9999
	edit.ClientStats[0].Down = -9999
	edit.ClientStats[0].Total = 9999
	edit.ClientStats = append(edit.ClientStats, xray.ClientTraffic{Email: "forged@test.invalid", Up: 10000})
	got, restart, err := svc.UpdateInbound(edit)
	if err != nil || restart {
		t.Fatalf("counter-only edit should succeed without Xray restart: %v, restart=%t", err, restart)
	}
	if got.Remark != "after" || got.Up != 101 || got.Down != 202 || got.LastTrafficResetTime != 1234 ||
		len(got.ClientStats) != 1 || got.ClientStats[0].Email != "alice@test" ||
		got.ClientStats[0].Up != 31 || got.ClientStats[0].Down != 42 || got.ClientStats[0].Total != 0 {
		t.Fatal("edit response did not preserve authoritative server usage")
	}
	stored, err := svc.GetInboundDetail(created.Id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Remark != got.Remark || stored.Up != got.Up || stored.Down != got.Down ||
		stored.LastTrafficResetTime != got.LastTrafficResetTime || len(stored.ClientStats) != 1 ||
		stored.ClientStats[0].Up != got.ClientStats[0].Up || stored.ClientStats[0].Down != got.ClientStats[0].Down {
		t.Fatal("edit changed persisted counters")
	}
	var forged int64
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "forged@test.invalid").Count(&forged).Error; err != nil || forged != 0 {
		t.Fatal("edit injected forged traffic row")
	}

	// The change must not turn unsupported usage limits/reset policy into
	// writable config, even when the fields arrive in the legacy stats array.
	for _, mutate := range []func(*model.Inbound){
		func(ib *model.Inbound) { ib.Total = -1 },
		func(ib *model.Inbound) { ib.TrafficReset = "daily" },
		func(ib *model.Inbound) { ib.ClientStats[0].Reset = 1 },
	} {
		bad, err := svc.GetInboundDetail(created.Id)
		if err != nil {
			t.Fatal(err)
		}
		mutate(bad)
		if _, _, err := svc.UpdateInbound(bad); err == nil {
			t.Fatal("unsupported statistics policy accepted")
		}
	}
}

func TestTsubasaInboundCreateRejectsImportedUsage(t *testing.T) {
	enableTsubasaTest(t)
	setupConflictDB(t)
	svc := &InboundService{}
	for _, mutate := range []func(*model.Inbound){
		func(ib *model.Inbound) { ib.Up = 1 },
		func(ib *model.Inbound) { ib.Down = 1 },
		func(ib *model.Inbound) { ib.LastTrafficResetTime = 1 },
		func(ib *model.Inbound) { ib.ClientStats = []xray.ClientTraffic{{Email: "alice@test", Up: 1}} },
	} {
		bad := &model.Inbound{
			UserId: 1, Protocol: model.Tsubasa, Port: 15300, Listen: "0.0.0.0",
			Settings: tsubasaTestSettings,
		}
		mutate(bad)
		if _, _, err := svc.AddInbound(bad); !errors.Is(err, errTsubasaTraffic) {
			t.Fatalf("imported usage should be rejected: %v", err)
		}
	}
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Where("protocol = ?", model.Tsubasa).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("rejected create left a database row")
	}
}
