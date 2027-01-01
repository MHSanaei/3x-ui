package service

import (
	"math"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/trafficalert"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// TestCountersAtTheCapKeepTheClientsReadable: a server can report any counter. Up and down of one client
// both at the cap wrapped negative here, and on PostgreSQL failed the whole clients page.
func TestCountersAtTheCapKeepTheClientsReadable(t *testing.T) {
	db := initTrafficTestDB(t)
	svc, inboundSvc := &ClientService{}, &InboundService{}
	rec := &model.ClientRecord{Email: "cap-huge", SubID: "cap-huge", Enable: true, TotalGB: 100}
	if err := db.Create(rec).Error; err != nil {
		t.Fatal(err)
	}
	seedClientRow(t, "cap-huge", 1, database.TrafficMax, database.TrafficMax, 100)

	for _, pushed := range []bool{false, true} {
		if pushed {
			if err := inboundSvc.AcceptGlobalTraffic("master", []*xray.ClientTraffic{
				{Email: "cap-huge", Up: math.MaxInt64, Down: math.MaxInt64},
			}); err != nil {
				t.Fatal(err)
			}
		}
		page, err := svc.ListPaged(inboundSvc, &SettingService{}, ClientPageParams{Page: 1, PageSize: 10, Filter: "depleted", Search: "cap-huge"})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("pushed=%v: depleted clients = %+v, %v; want the client at the cap", pushed, page, err)
		}
		details, err := svc.BuildClientPayloads(inboundSvc, []*model.ClientRecord{rec})
		if err != nil || len(details) != 1 || details[0].UsedTraffic <= database.TrafficMax {
			t.Fatalf("pushed=%v: details = %+v, %v; want more used than one counter holds", pushed, details, err)
		}
	}
	counters, err := inboundSvc.ClientTrafficCounters()
	if err != nil {
		t.Fatal(err)
	}
	id := readTraffic(t, db, "cap-huge").Id
	own := slices.IndexFunc(counters, func(c trafficalert.Counter) bool { return c.ID == id })
	if own < 0 || counters[own].Used <= database.TrafficMax {
		t.Fatalf("counters = %+v; want more used in row %d than one counter holds", counters, id)
	}
}

// TestNodeCountersPastTheCapStillCutTheClientOff: a node's own report is added to the panel's row, and
// unclamped that sum failed the sync of the whole node on PostgreSQL.
func TestNodeCountersPastTheCapStillCutTheClientOff(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	createNodeInbound(t, db, 991, "cap-in", 41991)
	report := xray.ClientTraffic{Email: "cap-node-huge", Enable: true, Total: 100, Up: 1, Down: 1}
	syncNode(t, svc, 991, "cap-in", report)

	report.Enable, report.Up, report.Down = false, math.MaxInt64, math.MaxInt64
	syncNode(t, svc, 991, "cap-in", report)

	got := readTraffic(t, db, "cap-node-huge")
	if got.Enable {
		t.Error("the client is still on, with more used than its quota")
	}
	if least := database.TrafficMax - 1; got.Up < least || got.Down < least {
		t.Errorf("usage = %d up, %d down; want what the node counted, at least %d each", got.Up, got.Down, least)
	}
}
