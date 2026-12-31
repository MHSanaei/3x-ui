package service

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const offOnlyThere = "on on on off"

// limitThere caps the client on the node at total bytes with used of them spent, and has the node told.
func (n *syncedNode) limitThere(email string, used, total int64) {
	n.t.Helper()
	limit := model.ClientNodeLimit{ClientId: lookupClientRecord(n.t, email).Id, NodeId: n.node.Id, Total: total, Down: used}
	if err := database.GetDB().Save(&limit).Error; err != nil {
		n.t.Fatal(err)
	}
	if err := (&NodeService{}).MarkNodeDirty(n.node.Id); err != nil {
		n.t.Fatal(err)
	}
}

func TestClientOverItsNodeLimitIsOffOnlyOnThatNode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps func(n *syncedNode)
		want  string
	}{
		{"within the limit", func(n *syncedNode) { n.limitThere("a", 9, 10) }, allOn},
		{"limit used up", func(n *syncedNode) { n.limitThere("a", 10, 10) }, offOnlyThere},
		{"limit raised", func(n *syncedNode) {
			n.limitThere("a", 10, 10)
			n.tick()
			n.limitThere("a", 10, 20)
		}, allOn},
		{"its inbound edited", func(n *syncedNode) {
			n.limitThere("a", 10, 10)
			n.tick()
			n.edit("a", func(ib *model.Inbound) { ib.Total = 5 })
		}, offOnlyThere},
		{"switched on there by another panel", func(n *syncedNode) {
			n.limitThere("a", 10, 10)
			n.tick()
			n.switchThere("a", true, 0)
		}, offOnlyThere},
		{"switched on there by the node's admin", func(n *syncedNode) {
			n.limitThere("a", 10, 10)
			n.tick()
			n.switchThere("a", true, 100)
		}, offOnlyThere},
		{"switched off here as well", func(n *syncedNode) {
			n.limitThere("a", 10, 10)
			n.tick()
			switchHere(n.t, "a", false)
		}, allOff},
	} {
		for _, shared := range []bool{false, true} {
			name := tc.name + map[bool]string{true: ", also on another server"}[shared]
			t.Run(name, func(t *testing.T) {
				n := newSyncedNode(t, "all", nil)
				n.add("a", 443, oursUUID)
				n.sync()
				if shared {
					entry, err := ParseInboundSettingsClients(n.row("a").Settings)
					if err != nil {
						t.Fatal(err)
					}
					seedMasterInbound(t, database.GetDB(), "local", 41010, subscriberEntry("a", oursUUID, entry[0].SubID))
				}
				tc.steps(n)
				n.tick()
				n.tick()
				pushes, marked := len(n.claims), reloadNode(t, n.node.Id).ConfigDirtyAt
				for range 40 {
					n.later += time.Minute
					n.tick()
				}
				if got := n.clientStates("a"); got != tc.want {
					t.Errorf("record, usage, entry here and there are %q, want %q", got, tc.want)
				}
				if again := n.claims[pushes:]; len(again) > 0 || reloadNode(t, n.node.Id).ConfigDirtyAt != marked {
					t.Errorf("the node was sent %v or marked again once all agreed", again)
				}
			})
		}
	}
}

// These go to the node one client at a time, past the build of a whole inbound.
func TestSingleClientPushKeepsAClientOverItsNodeLimitOff(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.add("b", 444, heldUUID)
	n.sync()
	n.limitThere("a", 10, 10)
	n.sync()

	n.sentOn = nil
	n.editClient("a", func(c *model.Client) { c.Comment = "vip" })
	n.editClient("b", func(c *model.Client) { c.Comment = "vip" })
	if want := []bool{false, true}; !slices.Equal(n.sentOn, want) {
		t.Fatalf("the node was told the clients are on: %v, want %v", n.sentOn, want)
	}
	if rec := lookupClientRecord(t, "a"); !rec.Enable || rec.Comment != "vip" {
		t.Fatalf("the client here is on: %t, comment %q, want it on and edited", rec.Enable, rec.Comment)
	}

	// One is on the node already, the others join it with their limit used up.
	const cUUID, dUUID = "44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555"
	seedMasterInbound(t, database.GetDB(), "local", 41010, subscriberEntry("c", cUUID, "sub-c")+","+subscriberEntry("d", dUUID, "sub-d"))
	n.limitThere("c", 10, 10)
	n.limitThere("d", 10, 10)
	n.sync()
	n.clientCalls = nil
	for _, email := range []string{"a", "c"} {
		if _, err := (&ClientService{}).AttachByEmail(n.svc, email, []int{n.row("b").Id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (&ClientService{}).Create(n.svc, &ClientCreatePayload{
		Client: model.Client{Email: "d", ID: dUUID, SubID: "sub-d", Enable: true}, InboundIds: []int{n.row("b").Id},
	}); err != nil {
		t.Fatal(err)
	}
	if len(n.clientCalls) > 0 {
		t.Fatalf("the node got %q, which adds a client switched on", n.clientCalls)
	}
	n.sync()
	for _, ib := range n.remote.inbounds() {
		clients, err := ParseInboundSettingsClients(ib.Settings)
		if err != nil {
			t.Fatal(err)
		}
		if ib.Remark == "b" && len(clients) != 4 {
			t.Errorf("inbound b has %d clients there, want 4", len(clients))
		}
		for _, c := range clients {
			if c.Enable != (c.Email == "b") {
				t.Errorf("client %s of inbound %s is on: %t", c.Email, ib.Remark, c.Enable)
			}
		}
	}
}

// The panel has to know what the node runs after such a push, or its next sync sends the whole inbound again.
func TestSingleClientPushNextToAClientOverItsNodeLimitIsEnough(t *testing.T) {
	clients := &ClientService{}
	for name, push := range map[string]func(n *syncedNode) error{
		"edit": func(n *syncedNode) error {
			_, _, err := clients.BulkSetEnable(n.svc, []string{"b"}, false)
			return err
		},
		"create": func(n *syncedNode) error {
			_, err := clients.Create(n.svc, &ClientCreatePayload{
				Client:     model.Client{Email: "new", ID: "44444444-4444-4444-8444-444444444444", SubID: "sub-new", Enable: true},
				InboundIds: []int{n.row("a").Id},
			})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil)
			n.add("a", 443, oursUUID)
			n.sync()
			seedMasterInbound(t, database.GetDB(), "local", 41010, subscriberEntry("b", heldUUID, "sub-b"))
			if _, err := clients.AttachByEmail(n.svc, "b", []int{n.row("a").Id}); err != nil {
				t.Fatal(err)
			}
			n.limitThere("a", 10, 10)
			n.sync()
			n.clientCalls = nil
			if err := push(n); err != nil {
				t.Fatal(err)
			}
			if len(n.clientCalls) != 1 {
				t.Fatalf("the node got %q, want one request for the client", n.clientCalls)
			}
			pushes := len(n.claims)
			if err := (&NodeService{}).MarkNodeDirty(n.node.Id); err != nil {
				t.Fatal(err)
			}
			n.tick()
			if again := n.claims[pushes:]; len(again) > 0 {
				t.Fatalf("the node was sent the inbound again: %v", again)
			}
		})
	}
}

func TestNodeLimitsGoWithTheirClientAndNode(t *testing.T) {
	clients := &ClientService{}
	for _, tc := range []struct {
		name   string
		remove func(n *syncedNode) error
	}{
		{"client deleted", func(n *syncedNode) error {
			_, err := clients.DeleteByEmail(n.svc, "a", false)
			return err
		}},
		{"clients deleted in bulk", func(n *syncedNode) error {
			_, _, err := clients.BulkDelete(n.svc, []string{"a"}, false)
			return err
		}},
		{"client without inbounds deleted", func(n *syncedNode) error {
			if _, err := clients.DetachByEmailMany(n.svc, "a", []int{n.row("a").Id}); err != nil {
				return err
			}
			_, err := clients.DeleteOrphans()
			return err
		}},
		{"node deleted", func(n *syncedNode) error {
			if err := database.GetDB().Where("node_id = ?", n.node.Id).Delete(&model.Inbound{}).Error; err != nil {
				return err
			}
			return (&NodeService{}).Delete(n.node.Id)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil)
			n.add("a", 443, oursUUID)
			n.sync()
			n.limitThere("a", 1, 10)
			if err := tc.remove(n); err != nil {
				t.Fatal(err)
			}
			var left int64
			if err := database.GetDB().Model(&model.ClientNodeLimit{}).Count(&left).Error; err != nil {
				t.Fatal(err)
			}
			if left != 0 {
				t.Fatalf("%d limits are left, want none", left)
			}
		})
	}
}

func nodeLimitOf(t *testing.T, email string, nodeID int) model.ClientNodeLimit {
	t.Helper()
	var limit model.ClientNodeLimit
	if err := database.GetDB().Where("client_id = ? AND node_id = ?", lookupClientRecord(t, email).Id, nodeID).Take(&limit).Error; err != nil {
		t.Fatal(err)
	}
	return limit
}

// useThere is what the node has counted for the client of an inbound by now. This node loses it with a push.
func (n *syncedNode) useThere(remark string, down int64) {
	n.t.Helper()
	for _, ib := range n.remote.inbounds() {
		if ib.Remark == remark {
			n.remote.change(ib.Id, func(ib *model.Inbound) { ib.Down = down })
		}
	}
}

func TestNodeLimitCutsTheClientOffOnceItIsUsedUp(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.sync()
	n.limitThere("a", 30, 100)
	n.sync()
	for _, step := range []struct {
		counted, used int64
		want          string
	}{{60, 90, allOn}, {69, 99, allOn}, {70, 100, offOnlyThere}, {75, 105, offOnlyThere}} {
		n.useThere("a", step.counted)
		n.tick() // reports the usage
		n.tick() // sends what it asks for
		if got := nodeLimitOf(t, "a", n.node.Id).Down; got != step.used {
			t.Fatalf("with %d counted there the client used %d of its limit, want %d", step.counted, got, step.used)
		}
		if got := n.clientStates("a"); got != step.want {
			t.Fatalf("with %d used: record, usage, entry here and there are %q, want %q", step.used, got, step.want)
		}
	}
	if total := readTraffic(t, database.GetDB(), "a"); total.Down != 75 {
		t.Fatalf("the client's own counter is at %d, want the 75 used on the node", total.Down)
	}
}

// The first poll after a push counts usage on its own path, as do those before one that is owed.
func TestNodeLimitCountsUsageReportedAroundAPush(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.sync()
	n.limitThere("a", 0, 100)
	n.sync()
	n.useThere("a", 40)
	n.tick()
	if err := (&NodeService{}).MarkNodeDirty(n.node.Id); err != nil {
		t.Fatal(err)
	}
	n.useThere("a", 100)
	n.tick()
	if got := nodeLimitOf(t, "a", n.node.Id).Down; got != 100 {
		t.Fatalf("%d of the limit are used, want the 100 counted there", got)
	}
	n.tick()
	if got := n.clientStates("a"); got != offOnlyThere {
		t.Fatalf("states are %q, want %q", got, offOnlyThere)
	}
}

// Only a node that does not take the switch-off is told less and less often.
func TestNodeLimitUsedUpAgainCutsOffAtOnce(t *testing.T) {
	clients := &ClientService{}
	for name, more := range map[string]func(n *syncedNode) error{
		"limit raised": func(n *syncedNode) error {
			return clients.SetNodeLimitsByEmail("a", []NodeLimitInput{{NodeID: n.node.Id, Total: 200}})
		},
		"traffic reset": func(n *syncedNode) error {
			_, err := clients.ResetTrafficByEmail(n.svc, "a")
			return err
		},
		"usage lowered": func(n *syncedNode) error {
			_, err := clients.SetTrafficByEmail(n.svc, "a", 0, 0)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil)
			n.add("a", 443, oursUUID)
			n.sync()
			n.limitThere("a", 0, 100)
			n.sync()
			n.useThere("a", 100)
			n.tick()
			n.tick()
			if err := more(n); err != nil {
				t.Fatal(err)
			}
			n.sync()
			if got := n.clientStates("a"); got != allOn {
				t.Fatalf("with usage left the states are %q, want %q", got, allOn)
			}
			n.useThere("a", n.remote.inbounds()[0].Down+100)
			n.tick()
			n.tick()
			if got := n.clientStates("a"); got != offOnlyThere {
				t.Fatalf("with %d of the limit used again the states are %q, want %q", nodeLimitOf(t, "a", n.node.Id).Down, got, offOnlyThere)
			}
		})
	}
}

// A mark on the node inside its own merge makes that report look out of date.
func TestRenewalOfAClientOverItsNodeLimitKeepsTheReport(t *testing.T) {
	for _, revision := range []string{"", "negotiated"} {
		t.Run("revision "+revision, func(t *testing.T) {
			db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "renewed.db"))
			if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", scheduledSharedEmail).
				Updates(map[string]any{"expiry_time": renewFirstExpiry, "reset": renewPeriodDays}).Error; err != nil {
				t.Fatal(err)
			}
			for _, row := range []any{
				&model.NodeClientTraffic{NodeId: node.Id, Email: scheduledSharedEmail, Up: 100, Down: 100},
				&model.ClientNodeLimit{ClientId: lookupClientRecord(t, scheduledSharedEmail).Id, NodeId: node.Id, Total: 200, Up: 100, Down: 100},
			} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			snap := scheduledSharedSnapshot(inbounds, revision, 5, 5)
			for _, ib := range snap.Inbounds {
				ib.ClientStats[0].ExpiryTime, ib.ClientStats[0].Reset = renewSecondExpiry, renewPeriodDays
			}
			if err := runScheduledAccounting(t, &InboundService{}, &NodeConfigFence{}, node, snap, nil); err != nil {
				t.Fatalf("the report was refused: %v", err)
			}
			if got := readTraffic(t, db, scheduledSharedEmail); got.Up != 5 || got.ExpiryTime != renewSecondExpiry {
				t.Errorf("the client used %d until %d, want 5 until %d", got.Up, got.ExpiryTime, renewSecondExpiry)
			}
			if got := nodeLimitOf(t, scheduledSharedEmail, node.Id); got.Up != 5 || got.Down != 5 {
				t.Errorf("%d up and %d down of the limit are used, want 5 and 5", got.Up, got.Down)
			}
			if !reloadNode(t, node.Id).ConfigDirty {
				t.Error("the node is not told that the client may be on again")
			}
		})
	}
}

// A client can stay over its limit for weeks, so its node's unchanged reports have to stay cheap to merge.
func TestReportsOfANodeWithAUsedUpLimitAreCached(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.sync()
	n.limitThere("a", 10, 10)
	n.tick()
	n.tick()
	if got := n.clientStates("a"); got != offOnlyThere {
		t.Fatalf("states are %q, want %q", got, offOnlyThere)
	}
	if n.svc.snapshotMerges[n.node.Id] == nil {
		t.Fatal("the unchanged report is merged in full again")
	}
	// Nothing but the limit tells now that the client should be on there.
	if err := database.GetDB().Model(&model.ClientNodeLimit{}).Where("node_id = ?", n.node.Id).Update("down", 0).Error; err != nil {
		t.Fatal(err)
	}
	n.tick()
	n.tick()
	if got := n.clientStates("a"); got != allOn {
		t.Fatalf("with usage left the states are %q, want %q", got, allOn)
	}
}

func TestNodeLimitCountsItsNodeOnce(t *testing.T) {
	const settings = `{"clients": [{"email": "shared", "enable": true}, {"email": "other", "enable": true}]}`
	both := []model.Client{{Email: "shared", Enable: true}, {Email: "other", Enable: true}}
	db := initTrafficTestDB(t)
	for i, tag := range []string{"n1-a", "n1-b", "n2-in"} {
		nodeID := 1 + i/2
		createNodeInboundWithSettings(t, db, nodeID, tag, 41001+i, settings)
		var ib model.Inbound
		if err := db.Where("tag = ?", tag).Take(&ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&ClientService{}).SyncInbound(db, ib.Id, both); err != nil {
			t.Fatal(err)
		}
	}
	for _, client := range both {
		if err := db.Create(&model.ClientNodeLimit{ClientId: lookupClientRecord(t, client.Email).Id, NodeId: 1, Total: 1000, Up: 1}).Error; err != nil {
			t.Fatal(err)
		}
	}
	report := func(nodeID int, used int64, tags ...string) {
		t.Helper()
		var inbounds []*model.Inbound
		for _, tag := range tags {
			inbounds = append(inbounds, &model.Inbound{Tag: tag, Settings: settings, ClientStats: []xray.ClientTraffic{
				{Email: "shared", Up: used, Down: 2 * used, Enable: true}, {Email: "other", Up: 3 * used, Down: 0, Enable: true},
			}})
		}
		if err := syncNodeSnapshot(t, &InboundService{}, nodeID, inbounds...); err != nil {
			t.Fatal(err)
		}
	}
	for _, used := range []int64{10, 40, 100} {
		report(1, used, "n1-a", "n1-b")
		report(2, 7*used, "n2-in")
	}
	// What was used before the first report is not known to belong to this period.
	for email, want := range map[string][3]int64{"shared": {91, 180, 1000}, "other": {271, 0, 1000}} {
		if got := nodeLimitOf(t, email, 1); [3]int64{got.Up, got.Down, got.Total} != want {
			t.Errorf("%s used %d up and %d down of %d, want %v", email, got.Up, got.Down, got.Total, want)
		}
	}
}

func TestTrafficResetBeginsTheNodeLimitAnew(t *testing.T) {
	clients := &ClientService{}
	for _, tc := range []struct {
		name  string
		reset func(n *syncedNode) error
		// other is what a client apart from the one that is reset used of its limit then.
		other int64
	}{
		{"one client", func(n *syncedNode) error {
			_, err := clients.ResetTrafficByEmail(n.svc, "a")
			return err
		}, 30},
		{"some clients", func(n *syncedNode) error {
			_, err := clients.BulkResetTraffic(n.svc, []string{"a"})
			return err
		}, 30},
		{"the clients of an inbound", func(n *syncedNode) error {
			_, err := clients.ResetAllClientTrafficsFor(n.svc, n.row("a").Id, ResetOnSchedule)
			return err
		}, 30},
		{"every client", func(n *syncedNode) error {
			_, err := clients.ResetAllTraffics()
			return err
		}, 0},
		{"usage set to zero", func(n *syncedNode) error {
			_, err := clients.SetTrafficByEmail(n.svc, "a", 0, 0)
			return err
		}, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil)
			n.add("a", 443, oursUUID)
			n.add("b", 444, heldUUID)
			n.sync()
			n.limitThere("a", 0, 100)
			n.limitThere("b", 30, 100)
			n.sync()
			n.useThere("a", 100)
			n.tick()
			n.tick()
			if got := n.clientStates("a"); got != offOnlyThere {
				t.Fatalf("before the reset the states are %q, want %q", got, offOnlyThere)
			}
			if err := tc.reset(n); err != nil {
				t.Fatal(err)
			}
			if got := nodeLimitOf(t, "a", n.node.Id); got.Down != 0 || got.Total != 100 {
				t.Fatalf("after the reset %d of %d are used, want 0 of 100", got.Down, got.Total)
			}
			if got := nodeLimitOf(t, "b", n.node.Id).Down; got != tc.other {
				t.Fatalf("after the reset the other client used %d, want %d", got, tc.other)
			}
			n.sync()
			if got := n.clientStates("a"); got != allOn {
				t.Fatalf("after the reset the states are %q, want %q", got, allOn)
			}
		})
	}
}

func TestUsageSetByHandHoldsForTheNodeLimit(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.sync()
	n.limitThere("a", 0, 100)
	n.sync()
	n.useThere("a", 60)
	n.tick()
	for _, step := range []struct{ set, want int64 }{{500, 60}, {40, 40}, {45, 40}} {
		if _, err := (&ClientService{}).SetTrafficByEmail(n.svc, "a", 0, step.set); err != nil {
			t.Fatal(err)
		}
		if got := nodeLimitOf(t, "a", n.node.Id).Down; got != step.want {
			t.Fatalf("with the client's usage set to %d, %d of the limit are used, want %d", step.set, got, step.want)
		}
	}
}

func TestRenewalBeginsTheNodeLimitAnew(t *testing.T) {
	const email = "renewed"
	seed := func(t *testing.T, traffic xray.ClientTraffic) {
		t.Helper()
		db := initTrafficTestDB(t)
		createNodeInboundWithClient(t, db, 1, "n1-in", 41001, email)
		syncNode(t, &InboundService{}, 1, "n1-in", traffic)
		limit := model.ClientNodeLimit{ClientId: lookupClientRecord(t, email).Id, NodeId: 1, Total: 1000, Down: 1000}
		if err := db.Create(&limit).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Run("by the node", func(t *testing.T) {
		stats := xray.ClientTraffic{Email: email, Down: 1000, ExpiryTime: renewFirstExpiry, Reset: renewPeriodDays, Enable: true}
		seed(t, stats)
		stats.Up, stats.Down, stats.ExpiryTime = 5, 2, renewSecondExpiry
		syncNode(t, &InboundService{}, 1, "n1-in", stats)
		if got := nodeLimitOf(t, email, 1); got.Up != 5 || got.Down != 2 {
			t.Fatalf("used %d up and %d down, want the 5 and 2 of the new period", got.Up, got.Down)
		}
	})
	t.Run("by this panel", func(t *testing.T) {
		seed(t, xray.ClientTraffic{Email: email, Enable: true})
		db := database.GetDB()
		if err := db.Create(&model.Node{Id: 1, Name: "n1"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Updates(map[string]any{
			"down": 1000, "reset": 30, "expiry_time": time.Now().Add(-time.Hour).UnixMilli(),
		}).Error; err != nil {
			t.Fatal(err)
		}
		if _, renewed, err := (&InboundService{}).autoRenewClients(db, newTrafficMutationBatch()); err != nil || renewed != 1 {
			t.Fatalf("renewed %d clients: %v, want 1", renewed, err)
		}
		if got := nodeLimitOf(t, email, 1); got.Down != 0 {
			t.Fatalf("%d are used in the new period, want 0", got.Down)
		}
		if !reloadNode(t, 1).ConfigDirty {
			t.Fatal("the node is not told that the client may be on again")
		}
	})
}

func TestSetNodeLimits(t *testing.T) {
	set := func(n *syncedNode, inputs ...NodeLimitInput) {
		n.t.Helper()
		if err := (&ClientService{}).SetNodeLimitsByEmail("a", inputs); err != nil {
			n.t.Fatal(err)
		}
	}
	start := func(t *testing.T) *syncedNode {
		n := newSyncedNode(t, "all", nil)
		n.add("a", 443, oursUUID)
		n.sync()
		n.useThere("a", 60)
		n.tick()
		return n
	}
	t.Run("a new limit starts from what the period already used there", func(t *testing.T) {
		n := start(t)
		set(n, NodeLimitInput{NodeID: n.node.Id, Total: 50})
		if got := nodeLimitOf(t, "a", n.node.Id); got.Down != 60 || got.Total != 50 {
			t.Fatalf("%d of %d are used, want 60 of 50", got.Down, got.Total)
		}
		n.tick()
		if got := n.clientStates("a"); got != offOnlyThere {
			t.Fatalf("states are %q, want %q", got, offOnlyThere)
		}
	})
	t.Run("a raised limit keeps the usage and lets the client back", func(t *testing.T) {
		n := start(t)
		set(n, NodeLimitInput{NodeID: n.node.Id, Total: 50})
		n.tick()
		set(n, NodeLimitInput{NodeID: n.node.Id, Total: 100})
		if got := nodeLimitOf(t, "a", n.node.Id); got.Down != 60 || got.Total != 100 {
			t.Fatalf("%d of %d are used, want 60 of 100", got.Down, got.Total)
		}
		n.tick()
		if got := n.clientStates("a"); got != allOn {
			t.Fatalf("states are %q, want %q", got, allOn)
		}
	})
	t.Run("a removed limit lets the client back", func(t *testing.T) {
		n := start(t)
		set(n, NodeLimitInput{NodeID: n.node.Id, Total: 50})
		n.tick()
		set(n)
		n.tick()
		if got := n.clientStates("a"); got != allOn {
			t.Fatalf("states are %q, want %q", got, allOn)
		}
	})
	t.Run("usage from before this panel ran the client does not count", func(t *testing.T) {
		n := start(t)
		if err := database.GetDB().Model(&model.NodeClientTraffic{}).Where("email = ?", "a").Update("down", 900).Error; err != nil {
			t.Fatal(err)
		}
		set(n, NodeLimitInput{NodeID: n.node.Id, Total: 500})
		if got := nodeLimitOf(t, "a", n.node.Id).Down; got != 60 {
			t.Fatalf("%d are used, want the 60 that the client's own counter has", got)
		}
	})
	t.Run("what cannot be a limit is refused and changes nothing", func(t *testing.T) {
		n := start(t)
		set(n, NodeLimitInput{NodeID: n.node.Id, Total: 100})
		for _, tc := range []struct {
			inputs []NodeLimitInput
			want   string
		}{
			{[]NodeLimitInput{{NodeID: 1, Total: 0}}, "the traffic limit on node 1 must be above 0 bytes"},
			{[]NodeLimitInput{{NodeID: 1, Total: -5}}, "the traffic limit on node 1 must be above 0 bytes"},
			{[]NodeLimitInput{{NodeID: 1, Total: 5}, {NodeID: 1, Total: 6}}, "node 1 has two traffic limits"},
			{[]NodeLimitInput{{NodeID: 1, Total: 5}, {NodeID: 99, Total: 5}}, "node 99 does not exist"},
		} {
			if err := (&ClientService{}).SetNodeLimitsByEmail("a", tc.inputs); err == nil || err.Error() != tc.want {
				t.Errorf("%v: error %v, want %q", tc.inputs, err, tc.want)
			}
		}
		if got := nodeLimitOf(t, "a", n.node.Id).Total; got != 100 {
			t.Fatalf("the limit is %d now, want it left at 100", got)
		}
	})
}

func TestClientDetailShowsNodeLimits(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.add("b", 444, heldUUID)
	n.sync()
	n.limitThere("a", 30, 100)
	a, b := lookupClientRecord(t, "a"), lookupClientRecord(t, "b")
	payloads, err := (&ClientService{}).BuildClientPayloads(n.svc, []*model.ClientRecord{&a, &b})
	if err != nil {
		t.Fatal(err)
	}
	want := []model.ClientNodeLimit{{ClientId: a.Id, NodeId: n.node.Id, Total: 100, Down: 30}}
	if !slices.Equal(payloads[0].NodeLimits, want) {
		t.Errorf("limits are %+v, want %+v", payloads[0].NodeLimits, want)
	}
	if payloads[1].NodeLimits == nil || len(payloads[1].NodeLimits) != 0 {
		t.Errorf("a client without limits has %#v, want an empty list", payloads[1].NodeLimits)
	}
}
