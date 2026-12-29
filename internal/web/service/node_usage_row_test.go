package service

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A client that left the node keeps its usage row for its other inbound. Left homed on the node's
// inbound, the row made every later merge report a structural change, and every browser refetch.
func TestUsageRowMovesToTheInboundThatStillHostsTheClient(t *testing.T) {
	plan := planPeriod{expiry: time.Now().UnixMilli() + 20*dayMs, total: 1000, used: 100}
	db, svc, nodeID := seedPlan(t, plan, true)
	reportPlan(t, svc, nodeID, plan)

	hosted, local := loadInboundByTag(t, "n1-in"), loadInboundByTag(t, "local-in")
	const empty = `{"clients":[],"decryption":"none"}`
	if err := db.Model(&model.Inbound{}).Where("id = ?", hosted.Id).Update("settings", empty).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(db, hosted.Id, nil); err != nil {
		t.Fatal(err)
	}

	left := plan.inbound("n1-in", 42001, nil)
	left.Id, left.Settings = 7, empty
	report := func() bool {
		reported := left
		changed, err := svc.setRemoteTrafficLocked(nodeID, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&reported}}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	report()
	var row xray.ClientTraffic
	if err := db.Where("email = ?", planEmail).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.InboundId != local.Id || row.Up != plan.used {
		t.Fatalf("usage row = inbound %d with %d used, want inbound %d with %d", row.InboundId, row.Up, local.Id, plan.used)
	}
	if report() {
		t.Fatal("an unchanged node still reports a structural change")
	}
}

// A node whose clock runs ahead must not leave a last-seen time the client's real activity cannot pass.
func TestNodeCannotReportAFutureLastOnline(t *testing.T) {
	plan := planPeriod{expiry: time.Now().UnixMilli() + 20*dayMs, total: 1000, used: 100}
	db, svc, nodeID := seedPlan(t, plan, false)
	reportPlan(t, svc, nodeID, plan)
	for _, frozen := range []bool{false, true} {
		reported := plan.inbound("n1-in", 42001, nil)
		reported.Id = 7
		stats := plan.stats()
		stats.Up += 10
		stats.LastOnline = time.Now().UnixMilli() + dayMs
		reported.ClientStats = []xray.ClientTraffic{stats}
		if _, err := svc.setRemoteTrafficLocked(nodeID, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&reported}}, false, frozen); err != nil {
			t.Fatal(err)
		}
		if ahead := readTraffic(t, db, planEmail).LastOnline - time.Now().UnixMilli(); ahead > 0 {
			t.Fatalf("frozen=%v: last online is %d ms in the future", frozen, ahead)
		}
	}
}
