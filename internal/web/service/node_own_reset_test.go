package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// countingNode keeps the counters of one inbound and its client, and zeroes them when told to.
type countingNode struct {
	fakeNodeRuntime
	down, clientFails, inboundFails bool
	client, inbound                 int64
	// How often each began again from zero. An old node has them too, but does not tell.
	clientEpoch, inboundEpoch int64
	// told is what each reset it took said about itself.
	told []string
}

func (n *countingNode) tell(ctx context.Context, what string) {
	if runtime.IsScheduledReset(ctx) {
		what += " on schedule"
	}
	n.told = append(n.told, what)
}

func (n *countingNode) begin(client, inbound int64) {
	n.client, n.inbound = client, inbound
	n.clientEpoch++
	n.inboundEpoch++
}

func (n *countingNode) ResetClientTraffic(ctx context.Context, _ *model.Inbound, email string) error {
	if n.down || n.clientFails {
		return errors.New("node unreachable")
	}
	n.tell(ctx, email)
	n.client = 0
	n.clientEpoch++
	return nil
}

func (n *countingNode) ResetInboundTraffic(ctx context.Context, _ *model.Inbound) error {
	if n.down || n.inboundFails {
		return errors.New("node unreachable")
	}
	n.tell(ctx, "inbound")
	n.inbound = 0
	n.inboundEpoch++
	return nil
}

// cutOffPanel is a panel with one inbound on a countingNode, both of which reset it every day.
type cutOffPanel struct {
	*testing.T
	rt    *countingNode
	tells bool
	// pending is a node that still has to take the panel's config, of which only usage is read.
	pending bool
	// limits is a node that switches the client and the inbound off at 5000.
	limits bool
	node   *model.Node
	ib     model.Inbound
	svc    *InboundService
	stamp  int64
}

func newCutOffPanel(t *testing.T, tells bool, used int64) *cutOffPanel {
	t.Helper()
	setupConflictDB(t)
	mgr := useTestRuntimeManager(t)
	p := &cutOffPanel{
		T: t, tells: tells, svc: &InboundService{},
		rt:   &countingNode{client: used, inbound: used, clientEpoch: 1, inboundEpoch: 1},
		node: &model.Node{Name: "n", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: "g", InboundSyncMode: "all"},
	}
	if err := database.GetDB().Create(p.node).Error; err != nil {
		t.Fatal(err)
	}
	mgr.SetRuntimeOverride(p.node.Id, p.rt)
	p.tick()
	return p
}

func (p *cutOffPanel) tick() {
	p.Helper()
	if err := p.svc.DeliverNodeResets(p.Context(), p.node.Id, p.rt); err != nil && !p.rt.clientFails && !p.rt.inboundFails {
		p.Fatal(err)
	}
	ib := identityInbound("in-443-tcp", 443, "a", oursUUID, p.rt.inbound)
	ib.Id, ib.TrafficReset, ib.LastTrafficResetTime = 7, "daily", p.stamp
	ib.ClientStats = []xray.ClientTraffic{{Email: "a", Enable: true, Up: p.rt.client, Total: 5000}}
	if p.limits {
		ib.Total, ib.Enable, ib.ClientStats[0].Enable = 5000, p.rt.inbound < 5000, p.rt.client < 5000
	}
	if p.tells {
		ib.CounterEpoch, ib.ClientStats[0].CounterEpoch = p.rt.inboundEpoch, p.rt.clientEpoch
	}
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&ib}}
	if p.tells {
		snap.StructuralRevision = fmt.Sprintf("reset-at-%d", p.stamp)
	}
	if p.pending {
		pollNode(p.T, p.svc, p.node.Id, snap, false)
	} else if _, err := p.svc.SetRemoteTraffic(p.node.Id, snap, false, false); err != nil {
		p.Fatal(err)
	}
	if err := database.GetDB().Where("node_id = ?", p.node.Id).Take(&p.ib).Error; err != nil {
		p.Fatal(err)
	}
}

func (p *cutOffPanel) resetOnSchedule() {
	p.Helper()
	p.reset(ResetOnSchedule)
}

func (p *cutOffPanel) reset(reason ResetReason) {
	p.Helper()
	if _, err := p.svc.ResetInboundTrafficFor(p.ib.Id, reason); err != nil {
		p.Fatal(err)
	}
	if _, err := (&ClientService{}).ResetAllClientTrafficsFor(p.svc, p.ib.Id, reason); err != nil {
		p.Fatal(err)
	}
}

// hoursLater puts the resets of this panel into the past.
func (p *cutOffPanel) hoursLater() time.Time {
	p.Helper()
	db, past := database.GetDB(), time.Now().Add(-6*time.Hour)
	for _, table := range []string{"node_pending_resets", "node_pending_inbound_resets"} {
		if err := db.Table(table).Where("1 = 1").UpdateColumn("queued_at", past.UnixNano()).Error; err != nil {
			p.Fatal(err)
		}
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", p.ib.Id).UpdateColumn("last_traffic_reset_time", past.UnixMilli()).Error; err != nil {
		p.Fatal(err)
	}
	return past
}

func (p *cutOffPanel) wants(client, inbound int64) {
	p.Helper()
	if got := readClientTraffic(p.T, "a").Up; got != client || p.ib.Up != inbound {
		p.Fatalf("panel counts %d for the client and %d for the inbound, want %d and %d", got, p.ib.Up, client, inbound)
	}
}

// Both panels run a reset schedule. When the node was cut off at that moment, it did its own part, and
// what it counted since must neither be wiped nor go missing.
func TestScheduledResetOnANodeThatWasCutOff(t *testing.T) {
	const before = 900
	for _, tc := range []struct {
		name string
		// tells is whether the node counts how often its counters began again.
		tells bool
		// nights is how many scheduled resets the outage spans, and ownResets how many the node made.
		nights, ownResets int
		since             int64
		client, inbound   int64
	}{
		{"the node reset itself", true, 1, 1, 600, 650, 650},
		{"it used more since than before", true, 1, 1, 1500, 1550, 1550},
		{"the outage spans two resets", true, 2, 2, 600, 650, 650},
		{"the node was down and still counts the old period", true, 1, 0, 20, 70, 70},
		{"an old node reset itself", false, 1, 1, 600, 650, 650},
		{"an old node was down and still counts the old period", false, 1, 0, 20, 70, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCutOffPanel(t, tc.tells, before)
			p.rt.down = true
			for range tc.nights {
				p.resetOnSchedule()
			}
			p.hoursLater()
			for range tc.ownResets {
				p.rt.begin(0, 0)
			}
			p.rt.client, p.rt.inbound = p.rt.client+tc.since, p.rt.inbound+tc.since

			p.rt.down = false
			p.tick()
			p.tick()
			p.rt.client, p.rt.inbound = p.rt.client+50, p.rt.inbound+50
			p.tick()
			p.wants(tc.client, tc.inbound)
		})
	}
}

// The panel was the one that was down at that moment, and makes its own part when it is back.
func TestResetThatThePanelMissed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tells bool
		// up is a node that reset itself in time.
		up         bool
		since      int64
		told       string
		wants, has int64
	}{
		{"the node made it", true, true, 600, "", 650, 650},
		{"the node made it and used more since than before", true, true, 1500, "", 1550, 1550},
		{"the node was down too", true, false, 20, "a, inbound", 70, 50},
		{"an old node made it", false, true, 600, "", 650, 650},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCutOffPanel(t, tc.tells, 900)
			if tc.up {
				p.rt.begin(0, 0)
			}
			p.rt.client, p.rt.inbound = p.rt.client+tc.since, p.rt.inbound+tc.since
			p.reset(ResetMissed)
			p.hoursLater()
			p.tick()
			p.tick()
			p.rt.client, p.rt.inbound = p.rt.client+50, p.rt.inbound+50
			p.tick()
			if got := strings.Join(slices.Sorted(slices.Values(p.rt.told)), ", "); got != tc.told {
				t.Fatalf("the node was told %q, want %q", got, tc.told)
			}
			p.wants(tc.wants, tc.wants)
			if p.rt.client != tc.has || p.rt.inbound != tc.has {
				t.Fatalf("the node counts %d and %d, want %d", p.rt.client, p.rt.inbound, tc.has)
			}
		})
	}
}

// The resets made up for are queued one inbound after the other, while the first is already on its way.
func TestMissedResetIsNotSentWithTheOneBeforeIt(t *testing.T) {
	p := newCutOffPanel(t, true, 900)
	db, hook := database.GetDB(), t.Name()
	queued := false
	if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if _, reads := tx.Statement.Model.(*[]model.NodePendingReset); !reads || queued {
			return
		}
		queued = true
		fresh := db.Session(&gorm.Session{NewDB: true})
		if _, err := queueNodeResets(fresh, []string{"a"}, ResetMissed); err != nil {
			t.Error(err)
		}
		if _, err := queueNodeInboundResets(fresh, p.ib.Id, ResetMissed); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })
	if err := p.svc.DeliverNodeResets(t.Context(), p.node.Id, p.rt); err != nil {
		t.Fatal(err)
	}
	if !queued || len(p.rt.told) != 0 {
		t.Fatalf("queued in between: %v; the node was told %q, want nothing", queued, p.rt.told)
	}
}

// Going back to 3.13.0 and forward again leaves the epochs of the first run behind, which that build neither
// reads nor writes: a reset it saw was taken for a new one, and what it had counted was added once more.
func TestUsageAfterAnOlderBuildRanInBetween(t *testing.T) {
	p := newCutOffPanel(t, true, 900)
	db := database.GetDB()
	probed := time.Now().Unix()
	if _, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), reloadNode(t, p.node.Id), HeartbeatPatch{Status: "online", ProbedAt: probed}); err != nil {
		t.Fatal(err)
	}
	p.rt.begin(300, 300)
	for _, stored := range []struct {
		table  any
		values map[string]any
	}{
		{&model.Inbound{}, map[string]any{"up": 300}},
		{&model.NodeClientTraffic{}, map[string]any{"up": 300}},
		{&xray.ClientTraffic{}, map[string]any{"up": 300}},
		{&model.Node{}, map[string]any{"last_heartbeat": probed + 60}},
	} {
		if err := db.Model(stored.table).Where("1 = 1").UpdateColumns(stored.values).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
		t.Fatal(err)
	}
	p.tick()
	p.wants(300, 300)
	p.rt.client, p.rt.inbound = 350, 350
	p.tick()
	p.wants(350, 350)
	if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
		t.Fatal(err)
	}
	p.rt.begin(20, 20)
	p.tick()
	p.wants(370, 370)
}

// The link can break between the calls of one scheduled reset. The node stamps its inbound with every reset
// it takes, and that said nothing about the client whose call failed: its old period was charged again.
func TestScheduledResetThatReachedOnlyPartOfTheNode(t *testing.T) {
	for _, tells := range []bool{true, false} {
		for _, lost := range []string{"client", "inbound"} {
			t.Run(fmt.Sprintf("tells=%t/%s call lost", tells, lost), func(t *testing.T) {
				p := newCutOffPanel(t, tells, 900)
				p.rt.clientFails, p.rt.inboundFails = lost == "client", lost == "inbound"
				p.resetOnSchedule()
				p.stamp = p.hoursLater().UnixMilli()
				p.tick()
				p.rt.clientFails, p.rt.inboundFails = false, false
				p.tick()
				p.tick()
				p.wants(0, 0)
				if p.rt.client != 0 || p.rt.inbound != 0 {
					t.Fatalf("the node still counts %d and %d of the old period", p.rt.client, p.rt.inbound)
				}
			})
		}
	}
}

// A node with nodes of its own passes the reset on, and has to know whether they make it by themselves.
func TestAResetTellsTheNodeWhetherItIsOfTheCycle(t *testing.T) {
	p := newCutOffPanel(t, true, 900)
	p.resetOnSchedule()
	if _, err := p.svc.ResetInboundTraffic(p.ib.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.svc.ResetClientTraffic(p.ib.Id, "a"); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(p.rt.told, ", "), "inbound on schedule, a on schedule, inbound, a"; got != want {
		t.Fatalf("the node was told %q, want %q", got, want)
	}
}

// Resets of both kinds that waited for the node go out together.
func TestWaitingResetsKeepTheirKind(t *testing.T) {
	setupBulkDB(t)
	node := &model.Node{Name: "n", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	rt := &countingNode{down: true}
	useTestRuntimeManager(t).SetRuntimeOverride(node.Id, rt)
	svc := &InboundService{}
	one := nodeInbound(t, node.Id, 41911, []model.Client{{Email: "one", ID: oursUUID, SubID: "s1", Enable: true}})
	two := nodeInbound(t, node.Id, 41912, []model.Client{{Email: "two", ID: heldUUID, SubID: "s2", Enable: true}})
	if _, err := svc.ResetClientTraffic(one.Id, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := (&ClientService{}).ResetAllClientTrafficsFor(svc, two.Id, ResetOnSchedule); err != nil {
		t.Fatal(err)
	}
	rt.down = false
	if err := svc.DeliverNodeResets(t.Context(), node.Id, rt); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(slices.Sorted(slices.Values(rt.told)), ", "), "one, two on schedule"; got != want {
		t.Fatalf("the node was told %q, want %q", got, want)
	}
}

// The panel can lose the node right after it reset a client there: all the node counts from then on is new.
func TestUsageRightAfterADeliveredReset(t *testing.T) {
	for _, tells := range []bool{true, false} {
		t.Run(fmt.Sprintf("tells=%t", tells), func(t *testing.T) {
			p := newCutOffPanel(t, tells, 900)
			if _, err := p.svc.ResetClientTraffic(p.ib.Id, "a"); err != nil {
				t.Fatal(err)
			}
			p.rt.client += 600
			p.tick()
			p.rt.client += 50
			p.tick()
			p.wants(650, 900)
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
	if _, err := (&ClientService{}).ResetAllClientTrafficsFor(svc, ib.Id, ResetByHand); err != nil {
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

// A node restored from a backup reports counts the panel has added long ago.
func TestUsageOfARestoredNode(t *testing.T) {
	for _, tc := range []struct {
		name string
		// resets is how many the node had made since its backup.
		resets int
	}{{"no reset since its backup", 0}, {"a reset since its backup", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCutOffPanel(t, true, 900)
			for range tc.resets {
				p.rt.begin(0, 0)
				p.tick()
			}
			p.rt.client, p.rt.inbound, p.rt.clientEpoch, p.rt.inboundEpoch = 300, 300, 1, 1
			p.tick()
			p.tick()
			p.rt.client, p.rt.inbound = p.rt.client+50, p.rt.inbound+50
			p.tick()
			p.wants(950, 950)
		})
	}
}

// A backup can hold the counts of a period that has ended since. By them the node cut the client and the
// inbound off in the middle of the new one, and the panel took that over for its other nodes too.
func TestARestoredNodeDoesNotCountAnEndedPeriod(t *testing.T) {
	for _, tc := range []struct {
		name string
		// pending is a node that still has to take the config again, as it is right after the restore.
		pending bool
		// restored is what the backup counts, and more what is used until the next poll.
		restored, more int64
		// off is a client the panel itself has cut off, which a reset would let in again on the node.
		off bool
	}{
		{"it reaches the limit later", true, 4990, 20, false},
		{"it has reached the limit", false, 5010, 0, false},
		{"the panel keeps the client off", true, 4900, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCutOffPanel(t, true, 900)
			p.limits = true
			p.rt.begin(100, 100)
			p.tick()
			if p.pending = tc.pending; tc.pending {
				if err := (&NodeService{}).MarkNodeDirty(p.node.Id); err != nil {
					t.Fatal(err)
				}
			}
			if tc.off {
				if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "a").UpdateColumn("enable", false).Error; err != nil {
					t.Fatal(err)
				}
			}
			p.rt.client, p.rt.inbound, p.rt.clientEpoch, p.rt.inboundEpoch = tc.restored, tc.restored, 1, 1
			p.tick()
			if !p.ib.Enable {
				t.Error("the panel took over that the old counts switched the inbound off")
			}
			p.rt.client, p.rt.inbound = p.rt.client+tc.more, p.rt.inbound+tc.more
			if err := (&NodeService{}).ClearNodeDirty(p.node.Id, reloadNode(t, p.node.Id).ConfigDirtyAt); err != nil {
				t.Fatal(err)
			}
			p.pending = false
			p.tick()
			if got := readClientTraffic(t, "a").Enable; got == tc.off || !p.ib.Enable {
				t.Errorf("client enabled=%t inbound enabled=%t, want %t and true", got, p.ib.Enable, !tc.off)
			}
			if tc.off {
				if p.rt.client != tc.restored {
					t.Errorf("the node was told to reset a client that has to stay off")
				}
				return
			}
			p.rt.client, p.rt.inbound = p.rt.client+30, p.rt.inbound+30
			p.tick()
			p.wants(1030, 1030)
			if p.rt.client != 30 || p.rt.inbound != 30 {
				t.Errorf("the node counts %d and %d, want 30 of the new period", p.rt.client, p.rt.inbound)
			}
		})
	}
}

// A reset made on the node itself while the panel still has changes to push there: only usage is read then.
func TestUsageAfterTheNodesOwnReset(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("config pending=%t", pending), func(t *testing.T) {
			p := newCutOffPanel(t, true, 900)
			if p.pending = pending; pending {
				if err := (&NodeService{}).MarkNodeDirty(p.node.Id); err != nil {
					t.Fatal(err)
				}
			}
			p.rt.begin(1500, 1500)
			p.tick()
			p.rt.client, p.rt.inbound, p.rt.clientEpoch, p.rt.inboundEpoch = 300, 300, 1, 1
			p.tick()
			p.wants(2400, 2400)
		})
	}
}

// Another server behind the same entry can hold a copy of the old one's database, or an inbound with a
// history of its own. The panel's count of the inbound neither follows it nor takes that history over.
func TestInboundUsageOnAReplacedNode(t *testing.T) {
	p := newCutOffPanel(t, true, 900)
	if err := database.GetDB().Transaction(func(tx *gorm.DB) error { return (&NodeService{}).forgetNodeServerTx(tx, p.node.Id, p.node.Guid) }); err != nil {
		t.Fatal(err)
	}
	p.rt.client, p.rt.inbound, p.rt.clientEpoch, p.rt.inboundEpoch = 700, 700, 5, 5
	p.tick()
	p.rt.client, p.rt.inbound = 750, 750
	p.tick()
	p.wants(950, 950)
}

// All that starts a counter from zero must show in what the node reports, or its panel takes the new count
// for more of the old one.
func TestNodeTellsWhenItsCountersBegin(t *testing.T) {
	ended := time.Now().Add(-time.Second).UnixMilli()
	running := time.Now().Add(time.Hour).UnixMilli()
	epochs := func(t *testing.T) (client, inbound int64) {
		t.Helper()
		snap, err := nodeTrafficSnapshot(database.GetDB(), 1, "", "serving", nodeSnapshotOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Clients) != 1 || len(snap.InboundTraffic) != 1 {
			t.Fatalf("snapshot holds %d clients and %d inbounds, want one of each", len(snap.Clients), len(snap.InboundTraffic))
		}
		return snap.Clients[0].CounterEpoch, snap.InboundTraffic[0].CounterEpoch
	}
	for name, tc := range map[string]struct {
		expiry          int64
		run             func(t *testing.T, svc *InboundService, inboundID int) error
		client, inbound int64
	}{
		"client reset": {running, func(_ *testing.T, svc *InboundService, id int) error {
			_, err := svc.ResetClientTraffic(id, planEmail)
			return err
		}, 1, 0},
		"bulk client reset": {running, func(_ *testing.T, svc *InboundService, _ int) error {
			_, err := (&ClientService{}).BulkResetTraffic(svc, []string{planEmail})
			return err
		}, 1, 0},
		"clients of an inbound": {running, func(_ *testing.T, svc *InboundService, id int) error {
			_, err := (&ClientService{}).ResetAllClientTrafficsFor(svc, id, ResetByHand)
			return err
		}, 1, 0},
		"all clients": {running, func(*testing.T, *InboundService, int) error {
			_, err := (&ClientService{}).ResetAllTraffics()
			return err
		}, 1, 0},
		"renewal": {ended, func(t *testing.T, svc *InboundService, _ int) error {
			maintainPlans(t, svc)
			return nil
		}, 1, 0},
		"inbound reset": {running, func(_ *testing.T, svc *InboundService, id int) error {
			_, err := svc.ResetInboundTraffic(id)
			return err
		}, 0, 1},
		"all inbounds": {running, func(_ *testing.T, svc *InboundService, _ int) error {
			_, err := svc.ResetAllTraffics()
			return err
		}, 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			db := initTrafficTestDB(t)
			useTestRuntimeManager(t).SetLocalRuntimeOverride(&coreReAddProbe{})
			svc, plan := &InboundService{}, planPeriod{expiry: tc.expiry, total: 5000, used: 900}
			ib := plan.inbound("in", 42001, nil)
			if err := db.Create(&ib).Error; err != nil {
				t.Fatal(err)
			}
			clients, err := svc.GetClients(&ib)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&ClientService{}).SyncInbound(db, ib.Id, clients); err != nil {
				t.Fatal(err)
			}
			stats := plan.stats()
			stats.InboundId = ib.Id
			if err := db.Create(&stats).Error; err != nil {
				t.Fatal(err)
			}
			clientBefore, inboundBefore := epochs(t)
			if err := tc.run(t, svc, ib.Id); err != nil {
				t.Fatal(err)
			}
			client, inbound := epochs(t)
			if client != clientBefore+tc.client || inbound != inboundBefore+tc.inbound {
				t.Fatalf("epochs went from %d to %d for the client and from %d to %d for the inbound, want %d and %d more",
					clientBefore, client, inboundBefore, inbound, tc.client, tc.inbound)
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
