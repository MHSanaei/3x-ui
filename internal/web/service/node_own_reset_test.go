package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// countingNode keeps the counters of one inbound and its client, and zeroes them when told to.
type countingNode struct {
	fakeNodeRuntime
	down            bool
	client, inbound int64
}

func (n *countingNode) ResetClientTraffic(context.Context, *model.Inbound, string) error {
	if n.down {
		return errors.New("node unreachable")
	}
	n.client = 0
	return nil
}

func (n *countingNode) ResetInboundTraffic(context.Context, *model.Inbound) error {
	if n.down {
		return errors.New("node unreachable")
	}
	n.inbound = 0
	return nil
}

// Both panels run a reset schedule. When the node was cut off at that moment, it did its own part, and
// what it counted since must neither be wiped nor go missing.
func TestScheduledResetOnANodeThatWasCutOff(t *testing.T) {
	const before = 900
	for _, tc := range []struct {
		name string
		// nights is how many scheduled resets the outage spans.
		nights int
		// atMidnight and since are what the node had and used after the last reset.
		atMidnight, since int64
		// ran is whether the node reports a reset of its own from that moment.
		ran  bool
		want int64
	}{
		{"the node reset itself", 1, 0, 600, false, 650},
		{"it used more since than before", 1, 0, 1500, true, 1550},
		{"the outage spans two resets", 2, 0, 600, true, 650},
		{"the node was down and still counts the old period", 1, before, 20, false, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			db := database.GetDB()
			mgr := useTestRuntimeManager(t)
			node := &model.Node{Name: "n", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: "g", InboundSyncMode: "all"}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			rt := &countingNode{client: before, inbound: before}
			var lastReset int64
			mgr.SetRuntimeOverride(node.Id, rt)
			svc, clients := &InboundService{}, &ClientService{}
			tick := func() {
				t.Helper()
				if err := svc.DeliverNodeResets(t.Context(), node.Id, rt); err != nil {
					t.Fatal(err)
				}
				ib := identityInbound("in-443-tcp", 443, "a", oursUUID, rt.inbound)
				ib.Id, ib.TrafficReset, ib.LastTrafficResetTime = 7, "daily", lastReset
				ib.ClientStats = []xray.ClientTraffic{{Email: "a", Enable: true, Up: rt.client, Total: 5000}}
				if _, err := svc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&ib}}, false, false); err != nil {
					t.Fatal(err)
				}
			}
			tick()
			var ib model.Inbound
			if err := db.Where("node_id = ?", node.Id).Take(&ib).Error; err != nil {
				t.Fatal(err)
			}

			rt.down = true
			for range tc.nights {
				if _, err := svc.ResetInboundTrafficOnSchedule(ib.Id); err != nil {
					t.Fatal(err)
				}
				if _, err := clients.ResetAllClientTrafficsOnSchedule(svc, ib.Id); err != nil {
					t.Fatal(err)
				}
			}
			// Hours go by before the node is back.
			long := time.Now().Add(-6 * time.Hour)
			for table, stamp := range map[string]any{"node_pending_resets": long.UnixNano(), "node_pending_inbound_resets": long.UnixNano()} {
				if err := db.Table(table).Where("1 = 1").UpdateColumn("queued_at", stamp).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).UpdateColumn("last_traffic_reset_time", long.UnixMilli()).Error; err != nil {
				t.Fatal(err)
			}
			rt.client, rt.inbound = tc.atMidnight+tc.since, tc.atMidnight+tc.since
			if tc.ran {
				lastReset = long.Add(20 * time.Second).UnixMilli()
			}

			rt.down = false
			tick()
			tick()
			rt.client, rt.inbound = rt.client+50, rt.inbound+50
			tick()
			if err := db.Take(&ib, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			if got := readClientTraffic(t, "a").Up; got != tc.want || ib.Up != tc.want {
				t.Fatalf("panel counts %d for the client and %d for the inbound, want %d for both", got, ib.Up, tc.want)
			}
		})
	}
}

// A traffic reset and a renewal in one outage: the reset drops the baseline, which must not cost the panel
// what the node counted in the period it began by itself.
func TestRenewalAfterAResetInOneOutage(t *testing.T) {
	ended := time.Now().Add(-time.Second).UnixMilli()
	old := planPeriod{expiry: ended, total: 5000, used: 900, count: 2}
	db, svc, nodeID := seedPlan(t, old, false)
	live := old
	live.expiry = ended + dayMs
	setDeadline := func(at int64) {
		t.Helper()
		if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", planEmail).UpdateColumn("expiry_time", at).Error; err != nil {
			t.Fatal(err)
		}
	}
	setDeadline(live.expiry)
	if err := db.Model(&model.Inbound{}).Where("node_id = ?", nodeID).UpdateColumn("settings", live.inbound("x", 1, nil).Settings).Error; err != nil {
		t.Fatal(err)
	}
	reportPlan(t, svc, nodeID, live)

	var ib model.Inbound
	if err := db.Where("node_id = ?", nodeID).Take(&ib).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := (&ClientService{}).ResetAllClientTraffics(svc, ib.Id); err != nil {
		t.Fatal(err)
	}
	setDeadline(ended)
	maintainPlans(t, svc)
	renewed := readClientTraffic(t, planEmail)
	if renewed.ResetCount != 3 || renewed.ExpiryTime <= ended {
		t.Fatalf("the panel did not renew: count=%d expiry=%d", renewed.ResetCount, renewed.ExpiryTime)
	}

	back := planPeriod{expiry: renewed.ExpiryTime, total: 5000, used: 600, count: 3}
	reportPlan(t, svc, nodeID, back)
	back.used = 650
	reportPlan(t, svc, nodeID, back)
	if got := readClientTraffic(t, planEmail).Up; got != 650 {
		t.Fatalf("panel counts %d in the new period, want the node's 650", got)
	}
}

// Only a reset that covers the client proves its counter began again: its own cycle, or that of an inbound
// which resets its clients.
func TestScheduleStampThatCoversAClient(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	for _, rec := range []model.ClientRecord{{Email: "own", TrafficReset: "daily"}, {Email: "plain", TrafficReset: "never"}} {
		if err := db.Create(&rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().Add(-time.Hour)
	stats := []xray.ClientTraffic{{Email: "own"}, {Email: "plain"}}
	scheduled := model.Inbound{TrafficReset: "daily", LastTrafficResetTime: at.UnixMilli(), ClientStats: stats}
	preserving := scheduled
	preserving.PreserveClientTraffic = new(true)
	unscheduled := scheduled
	unscheduled.TrafficReset = "never"
	later := scheduled
	later.LastTrafficResetTime = at.Add(30 * time.Minute).UnixMilli()
	owed := map[string]model.NodePendingReset{
		"own":   {Email: "own", OnSchedule: true, QueuedAt: at.UnixNano()},
		"plain": {Email: "plain", OnSchedule: true, QueuedAt: at.UnixNano()},
	}
	for name, tc := range map[string]struct {
		reported model.Inbound
		want     []string
	}{
		"inbound on schedule":            {scheduled, []string{"own", "plain"}},
		"inbound that keeps its clients": {preserving, []string{"own"}},
		"inbound without a schedule":     {unscheduled, []string{"own"}},
		"stamp of another reset":         {later, nil},
	} {
		t.Run(name, func(t *testing.T) {
			reset, err := clientsResetOnSchedule(db, owed, []*model.Inbound{&tc.reported})
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Sorted(maps.Keys(reset)); !slices.Equal(got, tc.want) {
				t.Fatalf("clients known to be reset = %v, want %v", got, tc.want)
			}
		})
	}
}

// pollNode merges a sample the way the traffic job does, which refuses it when the node changed meanwhile.
func pollNode(t *testing.T, svc *InboundService, nodeID int, snap *runtime.TrafficSnapshot, adopt bool) {
	t.Helper()
	var node model.Node
	if err := database.GetDB().Take(&node, nodeID).Error; err != nil {
		t.Fatal(err)
	}
	stamp, err := (&NodeConfigFence{}).Capture(t.Context(), &node)
	if err != nil {
		t.Fatal(err)
	}
	move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MergeScheduledNodeTraffic(t.Context(), &node, snap, svc.BeginNodeOnlinePoll(node.Id), time.Now(), move, stamp, adopt, nil); err != nil {
		t.Fatal(err)
	}
}

// A calendar plan ends at the panel's midnight. A node in another time zone renews to its own midnight, which
// can be hours away, and taking that over would spend a prepaid period on those hours.
func TestCalendarPlanRenewsOnThePanelsCalendar(t *testing.T) {
	t.Run("the node is polled in between", func(t *testing.T) { testCalendarPlan(t, false) })
	t.Run("the node was cut off", func(t *testing.T) { testCalendarPlan(t, true) })
}

func testCalendarPlan(t *testing.T, cutOff bool) {
	db := initTrafficTestDB(t)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(&coreReAddProbe{})
	if err := (&SettingService{}).saveSetting("timeLocation", "UTC"); err != nil {
		t.Fatal(err)
	}
	node := model.Node{Name: "n1", Address: "192.0.2.1", Port: 1, Enable: true, Status: "online", Guid: "plan-guid"}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	ended := time.Now().Add(-time.Second)
	today := ended.UTC()
	periodEnd := time.Date(today.Year(), today.Month(), today.Day()+3, 0, 0, 0, 0, time.UTC)
	weekday := (int(periodEnd.Weekday())+6)%7 + 1
	hosted := func(expiry time.Time, count int, used int64) model.Inbound {
		ib := identityInbound("n1-in", 42001, planEmail, oursUUID, used)
		ib.Settings = fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"enable":true,"totalGB":1000,"expiryTime":%d,"resetWeekday":%d,"resetMax":1,"created_at":1000,"updated_at":1000}],"decryption":"none"}`,
			oursUUID, planEmail, expiry.UnixMilli(), weekday)
		ib.ClientStats = []xray.ClientTraffic{{
			Email: planEmail, Enable: true, Total: 1000, ExpiryTime: expiry.UnixMilli(), ResetWeekday: weekday, ResetMax: 1, ResetCount: count, Up: used,
		}}
		return ib
	}
	svc := &InboundService{}
	report := func(expiry time.Time, count int, used int64) {
		t.Helper()
		ib := hosted(expiry, count, used)
		ib.Id = 7
		snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&ib}}
		if cutOff {
			pollNode(t, svc, node.Id, snap, true)
		} else if _, err := svc.setRemoteTrafficLocked(node.Id, snap, false, false); err != nil {
			t.Fatal(err)
		}
	}
	report(ended, 0, 900)

	early := ended.Add(210 * time.Minute)
	if !cutOff {
		report(early, 1, 10)
		report(early, 1, 30)
	}
	maintainPlans(t, svc)
	report(early, 1, 40)

	got := readClientTraffic(t, planEmail)
	if got.ExpiryTime != periodEnd.UnixMilli() || got.ResetCount != 1 || got.Up != 40 {
		t.Fatalf("plan runs to %s with %d renewals and %d used; want %s, 1 and 40",
			time.UnixMilli(got.ExpiryTime).UTC(), got.ResetCount, got.Up, periodEnd)
	}
	if err := db.Take(&node, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !node.ConfigDirty {
		t.Fatal("the node is left on its own deadline")
	}
}
