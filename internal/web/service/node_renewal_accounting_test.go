package service

import (
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	planEmail = "plan@x"
	dayMs     = int64(86400000)
)

type planPeriod struct {
	expiry, total, used int64
	resetMax, count     int
}

func (p planPeriod) inbound(tag string, port int, nodeID *int) model.Inbound {
	return model.Inbound{
		UserId: 1, Tag: tag, Enable: true, Port: port, Protocol: model.VLESS, NodeID: nodeID, StreamSettings: `{"network":"tcp","security":"none"}`,
		Settings: fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"enable":true,"totalGB":%d,"expiryTime":%d,"reset":30,"resetMax":%d,"created_at":1000,"updated_at":1000}],"decryption":"none"}`,
			oursUUID, planEmail, p.total, p.expiry, p.resetMax),
	}
}

func (p planPeriod) stats() xray.ClientTraffic {
	return xray.ClientTraffic{Email: planEmail, Enable: true, Total: p.total, ExpiryTime: p.expiry, Reset: 30, ResetMax: p.resetMax, ResetCount: p.count, Up: p.used}
}

// seedPlan hosts the client on a node, and on the panel too when local is set, with the panel's own count.
func seedPlan(t *testing.T, plan planPeriod, local bool) (*gorm.DB, *InboundService, int) {
	t.Helper()
	db := initTrafficTestDB(t)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(&coreReAddProbe{})
	node := model.Node{Name: "n1", Address: "127.0.0.1", Port: 1, Enable: true, Status: "online", Guid: "plan-guid"}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	hosted := []model.Inbound{plan.inbound("n1-in", 42001, &node.Id)}
	hosted[0].OriginNodeGuid = node.Guid
	if local {
		hosted = append(hosted, plan.inbound("local-in", 42002, nil))
	}
	for i := range hosted {
		if err := db.Create(&hosted[i]).Error; err != nil {
			t.Fatal(err)
		}
		clients, err := svc.GetClients(&hosted[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := (&ClientService{}).SyncInbound(db, hosted[i].Id, clients); err != nil {
			t.Fatal(err)
		}
	}
	stats := plan.stats()
	stats.InboundId = hosted[0].Id
	if err := db.Create(&stats).Error; err != nil {
		t.Fatal(err)
	}
	return db, svc, node.Id
}

func reportPlan(t *testing.T, svc *InboundService, nodeID int, plan planPeriod) {
	t.Helper()
	reported := plan.inbound("n1-in", 42001, nil)
	reported.Id = 7
	reported.ClientStats = []xray.ClientTraffic{plan.stats()}
	if _, err := svc.setRemoteTrafficLocked(nodeID, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&reported}}, false, false); err != nil {
		t.Fatal(err)
	}
}

func maintainPlans(t *testing.T, svc *InboundService) {
	t.Helper()
	if _, _, _, _, err := svc.maintainTrafficLockedContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func groupUsage(t *testing.T, name string) int64 {
	t.Helper()
	groups, err := (&ClientService{}).ListGroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range groups {
		if group.Name == name {
			return group.TrafficUsed
		}
	}
	t.Fatalf("group %q is missing", name)
	return 0
}

// The panel counts the periods of a plan. A node attached later has counted fewer, and its number is only
// good for telling that it renewed.
func TestNodeRenewalSpendsThePanelsAllowance(t *testing.T) {
	ended := time.Now().Add(-time.Second).UnixMilli()
	for _, tc := range []struct {
		name          string
		resetMax      int
		master, node  int
		used          int64
		wantCount     int
		wantRenewed   bool
		wantNodeDirty bool
		dirtyTick     bool
	}{
		{name: "idle client, first reported while config was owed", master: 3, node: 0, wantCount: 4, wantRenewed: true, dirtyTick: true},
		{name: "idle client, the node counted fewer", master: 3, node: 0, wantCount: 4, wantRenewed: true},
		{name: "last allowed period", resetMax: 3, master: 2, node: 0, used: 900, wantCount: 3, wantRenewed: true},
		{name: "allowance already spent", resetMax: 3, master: 3, node: 1, used: 900, wantCount: 3, wantNodeDirty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := planPeriod{expiry: ended, used: tc.used, resetMax: tc.resetMax, count: tc.master}
			db, svc, nodeID := seedPlan(t, old, false)
			onNode := old
			onNode.count = tc.node
			reportPlan(t, svc, nodeID, onNode)
			if tc.dirtyTick {
				if err := db.Model(&model.Node{}).Where("id = ?", nodeID).UpdateColumn("config_dirty", true).Error; err != nil {
					t.Fatal(err)
				}
				reportPlan(t, svc, nodeID, planPeriod{expiry: ended + 30*dayMs, resetMax: tc.resetMax, count: tc.node + 1})
				if err := db.Model(&model.Node{}).Where("id = ?", nodeID).UpdateColumn("config_dirty", false).Error; err != nil {
					t.Fatal(err)
				}
			}
			renewed := planPeriod{expiry: ended + 30*dayMs, resetMax: tc.resetMax, count: tc.node + 1}
			reportPlan(t, svc, nodeID, renewed)
			reportPlan(t, svc, nodeID, renewed)

			got := readTraffic(t, db, planEmail)
			if moved := got.ExpiryTime == renewed.expiry; moved != tc.wantRenewed || got.ResetCount != tc.wantCount {
				t.Fatalf("renewed=%t count=%d, want renewed=%t count=%d", moved, got.ResetCount, tc.wantRenewed, tc.wantCount)
			}
			if dirty := reloadNode(t, nodeID).ConfigDirty; dirty != tc.wantNodeDirty {
				t.Fatalf("node owed the panel's deadline = %t, want %t", dirty, tc.wantNodeDirty)
			}
			maintainPlans(t, svc)
			if got := readTraffic(t, db, planEmail); got.Enable != tc.wantRenewed {
				t.Fatalf("after maintenance enable = %t, want %t", got.Enable, tc.wantRenewed)
			}
		})
	}
}

// A period that ends keeps its usage in the history and in the client's group, whoever renews it.
func TestRenewalKeepsTheUsageOfTheClosedPeriod(t *testing.T) {
	ended := time.Now().Add(-time.Second).UnixMilli()
	for _, where := range []string{"panel", "node"} {
		t.Run(where, func(t *testing.T) {
			old := planPeriod{expiry: ended, used: 1500}
			db, svc, nodeID := seedPlan(t, old, where == "panel")
			if err := db.Model(&model.ClientRecord{}).Where("email = ?", planEmail).Update("group_name", "g1").Error; err != nil {
				t.Fatal(err)
			}
			if where == "panel" {
				maintainPlans(t, svc)
			} else {
				reportPlan(t, svc, nodeID, old)
				reportPlan(t, svc, nodeID, planPeriod{expiry: ended + 30*dayMs, used: 20, count: 1})
			}
			want := int64(1500)
			if where == "node" {
				want += 20
			}
			history, err := (&ClientService{}).GetUsageHistory(planEmail)
			if err != nil {
				t.Fatal(err)
			}
			if got := history.LifetimeUp + history.LifetimeDown; got != want {
				t.Errorf("lifetime usage = %d, want %d", got, want)
			}
			if len(history.Changes) != 1 || history.Changes[0].Source != clientChangeSourceRenew || history.Changes[0].NewValue != fmt.Sprint(ended+30*dayMs) {
				t.Errorf("changes = %+v, want the renewed deadline once", history.Changes)
			}
			if got := groupUsage(t, "g1"); got != want {
				t.Errorf("group usage = %d, want %d", got, want)
			}
		})
	}
}

// Cutting off a client its node is about to renew closed its sessions and pushed the ended deadline back.
func TestPanelRenewsAClientOnlyANodeHosts(t *testing.T) {
	ended := time.Now().Add(-50 * time.Millisecond).UnixMilli()
	old := planPeriod{expiry: ended, used: 1500, resetMax: 1}
	db, svc, nodeID := seedPlan(t, old, false)
	reportPlan(t, svc, nodeID, old)
	time.Sleep(time.Until(time.UnixMilli(ended).Truncate(time.Second).Add(time.Second)))

	maintainPlans(t, svc)
	got := readTraffic(t, db, planEmail)
	if !got.Enable || got.ExpiryTime != ended+30*dayMs || got.ResetCount != 1 || got.Up != 0 {
		t.Fatalf("at the deadline: enable=%t moved=%d days count=%d used=%d, want one renewal", got.Enable, (got.ExpiryTime-ended)/dayMs, got.ResetCount, got.Up)
	}
	// The node renews on its own clock: the same period, not another one.
	reportPlan(t, svc, nodeID, planPeriod{expiry: ended + 30*dayMs, used: 20, resetMax: 1, count: 1})
	if got := readTraffic(t, db, planEmail); got.ResetCount != 1 || got.Up != 20 || !got.Enable {
		t.Fatalf("after the node renewed: enable=%t count=%d used=%d, want the same period with the node's usage", got.Enable, got.ResetCount, got.Up)
	}
}

// Two nodes can hold different limits for one client. The panel's own must be the ones it enforces.
func TestSharedClientKeepsThePanelsPlan(t *testing.T) {
	expiry := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	plan := planPeriod{expiry: expiry, total: 1000, resetMax: 4}
	db, svc, nodeID := seedPlan(t, plan, true)
	for tick := range 3 {
		reportPlan(t, svc, nodeID, planPeriod{expiry: expiry, total: 999999, resetMax: 1, used: int64(10 * tick)})
	}
	if got := readTraffic(t, db, planEmail); got.Total != 1000 || got.ResetMax != 4 || got.Up != 20 {
		t.Fatalf("total=%d resetMax=%d used=%d, want the panel's 1000 and 4 with the node's usage 20", got.Total, got.ResetMax, got.Up)
	}
}

// A client only this node hosts follows an edit made there, its renewal cap included.
func TestNodeEditOfARenewalCapReachesThePanel(t *testing.T) {
	expiry := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	db, svc, nodeID := seedPlan(t, planPeriod{expiry: expiry}, false)
	reportPlan(t, svc, nodeID, planPeriod{expiry: expiry, resetMax: 4})
	if got := readTraffic(t, db, planEmail); got.ResetMax != 4 {
		t.Fatalf("resetMax = %d, want the 4 set on the node", got.ResetMax)
	}
}

// A node counts only the renewals it made itself, so its count of a prepaid plan falls behind the panel's.
// Once the plan had ended it went on with periods of its own, which the panel took back one by one.
func TestNodeEndsAPrepaidPlanWithItsPanel(t *testing.T) {
	ended := time.Now().Add(-time.Second).UnixMilli()
	db, svc, _ := seedPlan(t, planPeriod{expiry: ended, total: 1000, resetMax: 2}, true)
	pushed := planPeriod{expiry: ended, total: 1000, resetMax: 2, count: 2, used: 300}.stats()
	if err := svc.AcceptGlobalTraffic("panel-guid", []*xray.ClientTraffic{&pushed}); err != nil {
		t.Fatal(err)
	}
	maintainPlans(t, svc)
	got := readTraffic(t, db, planEmail)
	if got.ExpiryTime != ended || got.Enable || got.ResetCount != 2 {
		t.Fatalf("the plan runs to %d, enabled=%v, after %d renewals; want it ended at %d after 2", got.ExpiryTime, got.Enable, got.ResetCount, ended)
	}
}
