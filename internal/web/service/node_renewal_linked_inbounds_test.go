package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	renewalPeriodDays = 30
	renewalQuota      = int64(1 << 30)
)

// renewalFixture is one client with a single prepaid renewal on a node inbound, a second
// node's inbound and a local inbound, at the moment its period ends.
type renewalFixture struct {
	db             *gorm.DB
	svc            *InboundService
	core           *coreReAddProbe
	nodeID         int
	siblingNodeID  int
	nodeTag, email string
	local, sibling int
	ended, renewed int64
}

func (f renewalFixture) settings(expiry int64, enable bool) string {
	return fmt.Sprintf(`{"clients":[{"id":"5f3a2c1e-7b44-4d0e-9a55-000000000001","email":%q,"enable":%v,"totalGB":%d,"expiryTime":%d,"reset":%d,"resetMax":1,"created_at":1000,"updated_at":1000}],"decryption":"none"}`,
		f.email, enable, renewalQuota, expiry, renewalPeriodDays)
}

func newRenewalFixture(t *testing.T, db *gorm.DB) renewalFixture {
	t.Helper()
	tag := fmt.Sprintf("renewal-%d", time.Now().UnixNano())
	f := renewalFixture{db: db, svc: &InboundService{}, core: &coreReAddProbe{}, nodeTag: tag + "-n1", email: tag + "@x"}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(f.core)
	f.ended = time.Now().Add(-time.Second).UnixMilli()
	f.renewed = f.ended + renewalPeriodDays*24*time.Hour.Milliseconds()
	attach := func(inboundTag string, port int, nodeID *int) int {
		t.Helper()
		ib := &model.Inbound{
			UserId: 1, Tag: inboundTag, Enable: true, Port: port, Protocol: model.VLESS, NodeID: nodeID,
			Settings: f.settings(f.ended, true), StreamSettings: `{"network":"tcp","security":"none"}`,
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		clients, err := f.svc.GetClients(ib)
		if err != nil {
			t.Fatal(err)
		}
		if err := (&ClientService{}).SyncInbound(db, ib.Id, clients); err != nil {
			t.Fatal(err)
		}
		return ib.Id
	}
	var nodeIDs []int
	for _, suffix := range []string{"-n1", "-n2"} {
		node := model.Node{Name: tag + suffix, Address: "127.0.0.1", Port: 1, Enable: true}
		if err := db.Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		nodeIDs = append(nodeIDs, node.Id)
	}
	f.nodeID, f.siblingNodeID = nodeIDs[0], nodeIDs[1]
	home := attach(f.nodeTag, 42551, &nodeIDs[0])
	f.sibling = attach(tag+"-n2", 42552, &nodeIDs[1])
	f.local = attach(tag+"-local", 42553, nil)
	if err := db.Create(&xray.ClientTraffic{
		InboundId: home, Email: f.email, Enable: true, Total: renewalQuota, ExpiryTime: f.ended, Reset: renewalPeriodDays, ResetMax: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	f.report(t, xray.ClientTraffic{Up: 100, Down: 100, ExpiryTime: f.ended})
	return f
}

func (f renewalFixture) report(t *testing.T, stats xray.ClientTraffic) {
	t.Helper()
	stats.Email, stats.Enable, stats.Total, stats.Reset, stats.ResetMax = f.email, true, renewalQuota, renewalPeriodDays, 1
	f.merge(t, f.settings(stats.ExpiryTime, true), stats)
}

func (f renewalFixture) merge(t *testing.T, settings string, stats xray.ClientTraffic) {
	t.Helper()
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{
		Tag: f.nodeTag, Enable: true, Protocol: model.VLESS, Settings: settings, ClientStats: []xray.ClientTraffic{stats},
	}}}
	if _, err := f.svc.setRemoteTrafficLocked(f.nodeID, snap, false, false); err != nil {
		t.Fatal(err)
	}
}

func (f renewalFixture) renewOnNode(t *testing.T) {
	t.Helper()
	f.report(t, xray.ClientTraffic{Up: 5, Down: 5, ExpiryTime: f.renewed, ResetCount: 1})
}

func (f renewalFixture) maintain(t *testing.T) {
	t.Helper()
	if _, _, _, _, err := f.svc.maintainTrafficLockedContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// assertRenewedOnce checks the period the node granted is the one running everywhere.
func (f renewalFixture) assertRenewedOnce(t *testing.T) {
	t.Helper()
	for name, id := range map[string]int{"local": f.local, "second node": f.sibling} {
		if got := f.clientIn(t, id); got.ExpiryTime != f.renewed || !got.Enable {
			t.Errorf("%s inbound settings expiry %d, enable %v; want %d, true", name, got.ExpiryTime, got.Enable, f.renewed)
		}
	}
	got := readTraffic(t, f.db, f.email)
	if got.ExpiryTime != f.renewed || got.ResetCount != 1 || got.Up != 5 || !got.Enable {
		t.Errorf("client_traffics expiry %d, renewals %d, up %d, enable %v; want %d, 1, 5, true",
			got.ExpiryTime, got.ResetCount, got.Up, got.Enable, f.renewed)
	}
}

// depleteAndDeliver spends the quota, lets the panel switch the client off, and leaves the
// nodes clean, as they are once that disable has reached them.
func (f renewalFixture) depleteAndDeliver(t *testing.T) {
	t.Helper()
	if err := f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).
		Updates(map[string]any{"up": renewalQuota, "expiry_time": f.ended + time.Minute.Milliseconds()}).Error; err != nil {
		t.Fatal(err)
	}
	f.maintain(t)
	if readTraffic(t, f.db, f.email).Enable {
		t.Fatal("the quota did not switch the client off")
	}
	f.cleanNodes(t)
}

func (f renewalFixture) cleanNodes(t *testing.T) {
	t.Helper()
	if err := f.db.Model(&model.Node{}).Where("id > 0").UpdateColumn("config_dirty", false).Error; err != nil {
		t.Fatal(err)
	}
}

func (f renewalFixture) storeLocalSettings(t *testing.T, settings string) {
	t.Helper()
	if err := f.db.Model(&model.Inbound{}).Where("id = ?", f.local).Update("settings", settings).Error; err != nil {
		t.Fatal(err)
	}
}

func (f renewalFixture) assertOneCoreAdd(t *testing.T) {
	t.Helper()
	if len(f.core.addUsers) != 1 || f.core.addErrs[0] != nil || f.core.addUsers[0]["email"] != f.email {
		t.Errorf("core adds = %v (errors %v), want the client added once", f.core.addUsers, f.core.addErrs)
	}
}

func saveUntouchedInbound(t *testing.T, svc *InboundService, id int) {
	t.Helper()
	form, err := svc.GetInbound(id)
	if err != nil {
		t.Fatal(err)
	}
	form.Remark = "renamed"
	if _, _, err := svc.UpdateInbound(form); err != nil {
		t.Fatal(err)
	}
}

func TestNodeRenewalReachesLinkedInbounds(t *testing.T) {
	testNodeRenewalReachesLinkedInbounds(t, initTrafficTestDB(t))
}

func TestNodeRenewalReachesLinkedInboundsPostgres(t *testing.T) {
	testNodeRenewalReachesLinkedInbounds(t, durablePostgresDB(t))
}

func testNodeRenewalReachesLinkedInbounds(t *testing.T, db *gorm.DB) {
	t.Helper()
	f := newRenewalFixture(t, db)
	f.renewOnNode(t)
	f.assertRenewedOnce(t)
	if len(f.core.addUsers) != 0 {
		t.Errorf("a client that was never cut off was added to the core again: %v", f.core.addUsers)
	}
}

// A client its quota cut off is back on every inbound after a local renewal; a node's
// renewal must bring it back too, in the stored settings and in the running core.
func TestNodeRenewalRestoresDepletedClientOnLocalInbound(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	f.depleteAndDeliver(t)
	f.renewOnNode(t)
	f.assertRenewedOnce(t)
	f.assertOneCoreAdd(t)
}

// A node before v3.12 is judged by what cut the client off, and that is the node's own usage here: the
// master undercounts it (#4917).
func TestNodeRenewalRestoresClientTheNodeCutOff(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	if err := f.db.Model(&model.Node{}).Where("id = ?", f.nodeID).UpdateColumn("panel_version", "3.11.0").Error; err != nil {
		t.Fatal(err)
	}
	f.reportCutOff(t, xray.ClientTraffic{Up: renewalQuota, Down: 100, ExpiryTime: f.ended})
	if readTraffic(t, f.db, f.email).Enable || f.localClient(t).Enable {
		t.Fatal("the node's cut-off did not switch the client off")
	}
	if err := f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumn("up", 1).Error; err != nil {
		t.Fatal(err)
	}
	f.cleanNodes(t)
	f.renewOnNode(t)
	f.assertRenewedOnce(t)
	f.assertOneCoreAdd(t)
}

// The local entry can still hold the duration of a first use that began on a node (#7714). Putting the
// deadline there first must not hide that the running core lacks the client.
func TestNodeRenewalRestoresDriftedClientInCore(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	f.depleteAndDeliver(t)
	f.storeLocalSettings(t, f.settings(-renewalPeriodDays*24*time.Hour.Milliseconds(), true))
	f.renewOnNode(t)
	f.assertRenewedOnce(t)
	f.assertOneCoreAdd(t)
	f.renewOnNode(t)
	f.assertRenewedOnce(t)
	f.assertOneCoreAdd(t)
}

// A node renews by its own clock and counters. A period the master already sees ended or spent brings
// nobody back: the core does not check either limit.
func TestNodeRenewalIntoSpentPeriodKeepsClientOff(t *testing.T) {
	for name, stats := range map[string]func(f renewalFixture) xray.ClientTraffic{
		"quota spent": func(f renewalFixture) xray.ClientTraffic {
			return xray.ClientTraffic{Up: renewalQuota, ExpiryTime: f.renewed, ResetCount: 1}
		},
		"deadline passed": func(f renewalFixture) xray.ClientTraffic {
			return xray.ClientTraffic{Up: 5, ExpiryTime: time.Now().Add(-10 * time.Millisecond).UnixMilli(), ResetCount: 1}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRenewalFixture(t, initTrafficTestDB(t))
			f.depleteAndDeliver(t)
			if err := f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumn("expiry_time", f.ended).Error; err != nil {
				t.Fatal(err)
			}
			f.report(t, stats(f))
			if got := readTraffic(t, f.db, f.email); got.Enable || got.ResetCount != 1 {
				t.Errorf("client_traffics enable %v, renewals %d; want false, 1", got.Enable, got.ResetCount)
			}
			if f.localClient(t).Enable {
				t.Error("local settings have the client on")
			}
			if len(f.core.addUsers) != 0 {
				t.Errorf("core adds = %v, want none", f.core.addUsers)
			}
		})
	}
}

// One snapshot can renew more clients than a query binds. Their shared inbound is still one row to
// read and one to write.
func TestNodeRenewalOfManyClientsWritesInboundOnce(t *testing.T) {
	db := initTrafficTestDB(t)
	core := &coreReAddProbe{}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(core)
	const clients = sqliteMaxVars + 5
	renewed := time.Now().Add(24 * time.Hour).UnixMilli()
	list := make([]model.Client, clients)
	renewals := make(map[string]nodeRenewal, clients)
	for i := range list {
		email := fmt.Sprintf("many-%04d@x", i)
		list[i] = model.Client{ID: uuid.NewString(), Email: email, Enable: false, ExpiryTime: 1000}
		renewals[email] = nodeRenewal{deadline: renewed, restore: true}
	}
	ib := &model.Inbound{UserId: 1, Tag: "many", Enable: true, Port: 42560, Protocol: model.VLESS, Settings: clientsSettings(t, list)}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(db, ib.Id, list); err != nil {
		t.Fatal(err)
	}
	reads, writes := 0, 0
	const name = "test:inbound_settings_io"
	count := func(n *int) func(*gorm.DB) {
		return func(tx *gorm.DB) {
			if tx.Statement.Table == "inbounds" {
				*n++
			}
		}
	}
	if err := errors.Join(db.Callback().Query().After("gorm:query").Register(name, count(&reads)),
		db.Callback().Update().After("gorm:update").Register(name, count(&writes))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Query().Remove(name)
		_ = db.Callback().Update().Remove(name)
	})

	batch := newTrafficMutationBatch()
	if carried, err := carryNodeRenewals(db, renewals, batch); err != nil || !carried {
		t.Fatalf("carried = %v, err %v", carried, err)
	}
	if reads != 1 || writes != 1 || len(batch.localPlans) != clients {
		t.Errorf("inbound reads = %d, writes = %d, core adds planned = %d; want 1, 1, %d", reads, writes, len(batch.localPlans), clients)
	}
	var stored model.Inbound
	if err := db.First(&stored, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	got, err := (&InboundService{}).GetClients(&stored)
	if err != nil || len(got) != clients {
		t.Fatalf("clients = %d, err %v; want %d", len(got), err, clients)
	}
	for i := range got {
		if !got[i].Enable || got[i].ExpiryTime != renewed {
			t.Fatalf("client %s enable %v, expiry %d; want true, %d", got[i].Email, got[i].Enable, got[i].ExpiryTime, renewed)
		}
	}
}

// Only the operator brings back a client that was switched off by hand, whatever the renewing node says: old
// ones switch every client on, and so does one that never learned of the disable.
func TestNodeRenewalKeepsHandDisabledClientOff(t *testing.T) {
	for name, nodeEnable := range map[string]bool{"node switched it on": true, "node kept it off": false} {
		t.Run(name, func(t *testing.T) {
			f := newRenewalFixture(t, initTrafficTestDB(t))
			if err := errors.Join(
				f.db.Model(&model.Inbound{}).Where("1 = 1").Update("settings", f.settings(f.ended, false)).Error,
				f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumn("enable", false).Error,
				f.db.Model(&model.ClientRecord{}).Where("email = ?", f.email).
					UpdateColumns(map[string]any{"enable": false, "updated_at": f.ended - time.Hour.Milliseconds()}).Error); err != nil {
				t.Fatal(err)
			}
			f.cleanNodes(t)
			stats := xray.ClientTraffic{Up: 5, Down: 5, ExpiryTime: f.renewed, ResetCount: 1}
			if nodeEnable {
				f.report(t, stats)
			} else {
				f.reportCutOff(t, stats)
			}

			var ids []int
			if err := f.db.Model(&model.Inbound{}).Order("id").Pluck("id", &ids).Error; err != nil || len(ids) != 3 {
				t.Fatalf("inbounds = %v, err %v; want 3", ids, err)
			}
			for _, id := range ids {
				if got := f.clientIn(t, id); got.Enable || got.ExpiryTime != f.renewed {
					t.Errorf("inbound %d settings enable %v, expiry %d; want false, %d", id, got.Enable, got.ExpiryTime, f.renewed)
				}
			}
			if got := readTraffic(t, f.db, f.email); got.Enable || got.ExpiryTime != f.renewed || f.recordEnabled(t) {
				t.Errorf("client_traffics enable %v, expiry %d, record %v; want false, %d, false", got.Enable, got.ExpiryTime, f.recordEnabled(t), f.renewed)
			}
			if len(f.core.addUsers) != 0 {
				t.Errorf("core adds = %v, want none", f.core.addUsers)
			}
			// The node runs the client until the master tells it otherwise.
			if got := f.nodeDirty(t, f.nodeID); got != nodeEnable {
				t.Errorf("renewing node dirty = %v, want %v", got, nodeEnable)
			}
		})
	}
}

func (f renewalFixture) recordEnabled(t *testing.T) bool {
	t.Helper()
	var record model.ClientRecord
	if err := f.db.Where("email = ?", f.email).First(&record).Error; err != nil {
		t.Fatal(err)
	}
	return record.Enable
}

func (f renewalFixture) nodeDirty(t *testing.T, id int) bool {
	t.Helper()
	var node model.Node
	if err := f.db.First(&node, id).Error; err != nil {
		t.Fatal(err)
	}
	return node.ConfigDirty
}

// onSibling is the fixture seen from the second node.
func (f renewalFixture) onSibling(t *testing.T) renewalFixture {
	t.Helper()
	var ib model.Inbound
	if err := f.db.First(&ib, f.sibling).Error; err != nil {
		t.Fatal(err)
	}
	f.nodeID, f.siblingNodeID = f.siblingNodeID, f.nodeID
	f.nodeTag, f.sibling = ib.Tag, 0
	return f
}

// reportCutOff merges a snapshot in which the node has switched the client off.
func (f renewalFixture) reportCutOff(t *testing.T, stats xray.ClientTraffic) {
	t.Helper()
	stats.Email, stats.Enable, stats.Total, stats.Reset, stats.ResetMax = f.email, false, renewalQuota, renewalPeriodDays, 1
	f.merge(t, f.settings(stats.ExpiryTime, false), stats)
}

// The node's counters alone spend the quota here, as the master undercounts them (#4917): its own
// check never finds this client, so only the merge can take it off the other inbounds.
func TestNodeCutOffReachesLinkedInbounds(t *testing.T) {
	testNodeCutOffReachesLinkedInbounds(t, initTrafficTestDB(t))
}

func TestNodeCutOffReachesLinkedInboundsPostgres(t *testing.T) {
	testNodeCutOffReachesLinkedInbounds(t, durablePostgresDB(t))
}

func testNodeCutOffReachesLinkedInbounds(t *testing.T, db *gorm.DB) {
	t.Helper()
	f := newRenewalFixture(t, db)
	if err := (&SettingService{}).saveSetting(restartOnDepletedKey, "true"); err != nil {
		t.Fatal(err)
	}
	wasPending := pendingXraySessionDrop.Swap(false)
	t.Cleanup(func() { pendingXraySessionDrop.Store(wasPending) })
	running := time.Now().Add(time.Hour).UnixMilli()
	if err := f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumn("expiry_time", running).Error; err != nil {
		t.Fatal(err)
	}
	f.report(t, xray.ClientTraffic{Up: renewalQuota - 10, ExpiryTime: running})
	if err := f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumns(map[string]any{"up": 1, "down": 0}).Error; err != nil {
		t.Fatal(err)
	}
	f.cleanNodes(t)
	f.reportCutOff(t, xray.ClientTraffic{Up: renewalQuota, ExpiryTime: running})
	f.maintain(t)

	if readTraffic(t, f.db, f.email).Enable {
		t.Error("client_traffics still has the client on")
	}
	for name, id := range map[string]int{"local": f.local, "second node": f.sibling} {
		if f.clientIn(t, id).Enable {
			t.Errorf("%s settings still have the client on", name)
		}
	}
	if len(f.core.removeUsers) != 1 || f.core.removeUsers[0] != f.email {
		t.Errorf("core removals = %v, want the client removed once", f.core.removeUsers)
	}
	if !f.nodeDirty(t, f.siblingNodeID) {
		t.Error("the second node is not told to switch the client off")
	}
	if f.nodeDirty(t, f.nodeID) {
		t.Error("the node that cut the client off is pushed its own state")
	}
	if f.recordEnabled(t) {
		t.Error("the client record still has the client on")
	}
	// Removing a user leaves the sessions it already has open.
	if !pendingXraySessionDrop.Load() {
		t.Error("the local core is not told to drop the client's sessions")
	}
	var sessions []int
	if err := f.db.Model(&model.NodePendingDepletion{}).Where("email = ?", f.email).Pluck("node_id", &sessions).Error; err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0] != f.siblingNodeID {
		t.Errorf("nodes told to drop sessions = %v, want only %d", sessions, f.siblingNodeID)
	}
}

// The node renewed the client and cut it off again between two polls. The panel's core kept serving it, as only
// clients that are still on are looked at for a spent quota.
func TestClientRenewedAndSpentOnANodeIsOffEverywhere(t *testing.T) {
	for _, tc := range []struct {
		name string
		used int64
		on   bool
	}{
		{"spent", renewalQuota, false},
		{"switched off without a reason", 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRenewalFixture(t, initTrafficTestDB(t))
			f.cleanNodes(t)
			f.merge(t, f.settings(f.renewed, false), xray.ClientTraffic{
				Email: f.email, Total: renewalQuota, Up: tc.used, ExpiryTime: f.renewed, Reset: renewalPeriodDays, ResetMax: 1, ResetCount: 1,
			})
			f.maintain(t)
			row := readTraffic(t, f.db, f.email)
			if row.Enable != tc.on || row.Up != tc.used || row.ExpiryTime != f.renewed || row.ResetCount != 1 {
				t.Errorf("counters on = %v, up %d, expiry %d, renewals %d; want %v, %d, %d, 1", row.Enable, row.Up, row.ExpiryTime, row.ResetCount, tc.on, tc.used, f.renewed)
			}
			if local, sibling, record := f.localClient(t).Enable, f.clientIn(t, f.sibling).Enable, f.recordEnabled(t); local != tc.on || sibling != tc.on || record != tc.on {
				t.Errorf("on here = %v, on the second node = %v, record = %v; want %v", local, sibling, record, tc.on)
			}
			if removed := len(f.core.removeUsers) != 0; removed == tc.on {
				t.Errorf("removed from the core = %v", f.core.removeUsers)
			}
			// Either the other node has to stop the client, or the reporting one to serve it again.
			if owed := map[bool]int{true: f.nodeID, false: f.siblingNodeID}[tc.on]; !f.nodeDirty(t, owed) {
				t.Errorf("node %d was not told", owed)
			}
		})
	}
}

// The client list of a snapshot can be unreadable while its counters are fine. The verdict still counts,
// and the client record may not stay on next to a shared row that is off.
func TestNodeCutOffWithoutClientListSwitchesRecordOff(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	f.merge(t, "", xray.ClientTraffic{Email: f.email, Up: renewalQuota, Total: renewalQuota, ExpiryTime: f.ended, Reset: renewalPeriodDays, ResetMax: 1})
	if readTraffic(t, f.db, f.email).Enable || f.recordEnabled(t) || f.localClient(t).Enable {
		t.Errorf("client_traffics enable %v, record %v, local settings %v; want all off",
			readTraffic(t, f.db, f.email).Enable, f.recordEnabled(t), f.localClient(t).Enable)
	}
}

// A snapshot taken before a node renewed carries the verdict and the counters of the closed period, which
// a renewal elsewhere has ended. Only the node that renewed has counters of the new one.
func TestLateSnapshotOfClosedPeriodKeepsRenewal(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	late := f.onSibling(t)
	late.report(t, xray.ClientTraffic{ExpiryTime: f.ended})
	late.reportCutOff(t, xray.ClientTraffic{Up: renewalQuota, ExpiryTime: f.ended})
	f.cleanNodes(t)
	f.renewOnNode(t)
	// Counters restarted on the node itself are no renewal.
	for _, used := range []int64{renewalQuota, 0} {
		late.reportCutOff(t, xray.ClientTraffic{Up: used, ExpiryTime: f.ended})
	}
	f.assertRenewedOnce(t)
	if got := f.owedResets(t); len(got) != 1 || got[0] != f.siblingNodeID {
		t.Fatalf("nodes owing a counter reset = %v, want only %d", got, f.siblingNodeID)
	}
	// The node may be about to renew by itself.
	if got := late.deliverResets(t); len(got) != 0 {
		t.Fatalf("resets sent = %v while the node is in the closed period, want none", got)
	}

	// The new deadline reached the node before the reset did.
	late.reportCutOff(t, xray.ClientTraffic{ExpiryTime: f.renewed})
	f.assertRenewedOnce(t)
	if got := late.deliverResets(t); len(got) != 1 || got[0] != f.email {
		t.Fatalf("resets sent = %v, want the client's", got)
	}
	late.report(t, xray.ClientTraffic{Up: 3, ExpiryTime: f.renewed, ResetCount: 1})
	if got := f.owedResets(t); len(got) != 0 {
		t.Errorf("nodes owing a counter reset = %v after the delivery, want none", got)
	}
	if got := readTraffic(t, f.db, f.email); !got.Enable || got.ExpiryTime != f.renewed {
		t.Errorf("client_traffics enable %v, expiry %d; want true, %d", got.Enable, got.ExpiryTime, f.renewed)
	}
}

// resetRecorder is a node that accepts every counter reset.
type resetRecorder struct {
	fakeNodeRuntime
	emails []string
}

func (r *resetRecorder) ResetClientTraffic(_ context.Context, _ *model.Inbound, email string) error {
	r.emails = append(r.emails, email)
	return nil
}

// deliverResets sends the node what it owes, as the sync job does ahead of every snapshot.
func (f renewalFixture) deliverResets(t *testing.T) []string {
	t.Helper()
	node := &resetRecorder{}
	if err := f.svc.DeliverNodeResets(t.Context(), f.nodeID, node); err != nil {
		t.Fatal(err)
	}
	return node.emails
}

// A node out of the master's reach renews by itself and goes on serving. Once it is back, a reset for the
// closed period would wipe what the client used of the new one and give it a second quota.
func TestNodeThatRenewedItselfKeepsItsUsage(t *testing.T) {
	const closed = int64(1000)
	for name, tc := range map[string]struct {
		before       func(f, away renewalFixture, t *testing.T)
		used         []int64
		count        int
		laterEnd     time.Duration
		masterRenews bool
		counted      int64
	}{
		"master renewed":                      {used: []int64{40, 40}, count: 1, masterRenews: true, counted: 40},
		"another node renewed":                {used: []int64{40, 40}, count: 1, counted: 40},
		"more used than in the closed period": {used: []int64{5000, 5000}, count: 1, counted: 5000},
		"old node without a renewal count":    {used: []int64{0, 40}, counted: 40},
		"its time zone ends the period later": {used: []int64{40, 40}, count: 1, laterEnd: time.Hour, counted: 40},
		"it never reported before": {before: func(f, away renewalFixture, t *testing.T) {
			if err := f.db.Where("node_id = ?", away.nodeID).Delete(&model.NodeClientTraffic{}).Error; err != nil {
				t.Fatal(err)
			}
		}, used: []int64{40, 60}, count: 1, counted: 20},
		"it renewed while its settings were pending": {before: func(f, away renewalFixture, t *testing.T) {
			if err := (&NodeService{}).MarkNodeDirty(away.nodeID); err != nil {
				t.Fatal(err)
			}
			away.report(t, xray.ClientTraffic{Up: 40, ExpiryTime: f.renewed})
		}, used: []int64{40, 60}, counted: 20},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRenewalFixture(t, initTrafficTestDB(t))
			away := f.onSibling(t)
			away.report(t, xray.ClientTraffic{Up: closed, ExpiryTime: f.ended})
			if tc.before != nil {
				tc.before(f, away, t)
			}
			if tc.masterRenews {
				f.maintain(t)
			} else {
				f.renewOnNode(t)
			}
			f.cleanNodes(t)
			start := readTraffic(t, f.db, f.email)

			sent := away.deliverResets(t)
			for _, used := range tc.used {
				away.report(t, xray.ClientTraffic{Up: used, ExpiryTime: start.ExpiryTime + tc.laterEnd.Milliseconds(), ResetCount: tc.count})
				sent = append(sent, away.deliverResets(t)...)
			}
			if len(sent) != 0 {
				t.Errorf("resets sent = %v, want none", sent)
			}
			if got := f.owedResets(t); slices.Contains(got, away.nodeID) {
				t.Errorf("nodes owing a counter reset = %v, want %d not among them", got, away.nodeID)
			}
			got := readTraffic(t, f.db, f.email)
			if got.Up != start.Up+tc.counted || got.ExpiryTime != start.ExpiryTime || got.ResetCount != 1 || !got.Enable {
				t.Errorf("client_traffics up %d, expiry %d, renewals %d, enable %v; want %d, %d, 1, true",
					got.Up, got.ExpiryTime, got.ResetCount, got.Enable, start.Up+tc.counted, start.ExpiryTime)
			}
		})
	}
}

// The panel sends its renewal count to the nodes. One that took it over with the new deadline, but still
// counts the closed period, has not renewed: its counters must be reset.
func TestNodeThatTookOverTheCountIsStillReset(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	away := f.onSibling(t)
	away.report(t, xray.ClientTraffic{Up: 1000, ExpiryTime: f.ended, CounterEpoch: 1})
	f.maintain(t)
	f.cleanNodes(t)
	start := readTraffic(t, f.db, f.email)
	away.report(t, xray.ClientTraffic{Up: 1000, ExpiryTime: start.ExpiryTime, ResetCount: 1, CounterEpoch: 1})
	if got := away.deliverResets(t); len(got) != 1 || got[0] != f.email {
		t.Errorf("resets sent = %v, want the client's", got)
	}
	if got := readTraffic(t, f.db, f.email); got.Up != start.Up {
		t.Errorf("the closed period's usage was charged to the new one: up %d, want %d", got.Up, start.Up)
	}
}

// An operator's reset is owed whatever the node does, also on top of one that waits for its renewal.
func TestOperatorResetDoesNotWaitForNodeRenewal(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	away := f.onSibling(t)
	away.report(t, xray.ClientTraffic{Up: 5, ExpiryTime: f.ended})
	f.renewOnNode(t)
	if _, err := (&ClientService{}).ResetTrafficByEmail(f.svc, f.email); err != nil {
		t.Fatal(err)
	}
	if got := away.deliverResets(t); len(got) != 1 || got[0] != f.email {
		t.Errorf("resets sent = %v, want the client's", got)
	}
}

// Another client that its quota cut off says nothing about the one that is reset.
func TestResetKeepsHandDisabledClientOffNextToDepletedOne(t *testing.T) {
	db := initTrafficTestDB(t)
	byHand, depleted := newRenewalFixture(t, db), newRenewalFixture(t, db)
	for f, used := range map[*renewalFixture]int64{&byHand: 1, &depleted: renewalQuota} {
		if err := errors.Join(
			db.Model(&model.Inbound{}).Where("id IN ?", []int{f.local, f.sibling}).Update("settings", f.settings(f.ended, false)).Error,
			db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumns(map[string]any{"enable": false, "up": used}).Error,
			db.Model(&model.ClientRecord{}).Where("email = ?", f.email).UpdateColumn("enable", false).Error); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (&ClientService{}).ResetTrafficByEmail(byHand.svc, byHand.email); err != nil {
		t.Fatal(err)
	}
	if byHand.recordEnabled(t) || byHand.localClient(t).Enable {
		t.Errorf("client record enable %v, local settings %v; want both off", byHand.recordEnabled(t), byHand.localClient(t).Enable)
	}
}

func (f renewalFixture) owedResets(t *testing.T) []int {
	t.Helper()
	var nodes []int
	if err := f.db.Model(&model.NodePendingReset{}).Where("email = ?", f.email).Order("node_id").Pluck("node_id", &nodes).Error; err != nil {
		t.Fatal(err)
	}
	return nodes
}

// The push of the new deadline can overtake the node's own renewal, which then never happens: its counters
// are still those of the closed period and cut the client off again. Whoever renewed owes it a reset.
func TestDeadlinePushedBeforeNodeRenewsKeepsRenewal(t *testing.T) {
	for name, tc := range map[string]struct {
		renew   func(f, sibling renewalFixture, t *testing.T)
		earlier int
	}{
		"master renews": {renew: func(f, _ renewalFixture, t *testing.T) { f.maintain(t) }},
		"master renews a client the node renewed in earlier periods": {func(f, _ renewalFixture, t *testing.T) { f.maintain(t) }, 2},
		"master renews a client the node never reported": {renew: func(f, _ renewalFixture, t *testing.T) {
			if err := f.db.Where("node_id = ?", f.nodeID).Delete(&model.NodeClientTraffic{}).Error; err != nil {
				t.Fatal(err)
			}
			f.maintain(t)
		}},
		"another node renews while this one is dirty": {renew: func(f, sibling renewalFixture, t *testing.T) {
			if err := (&NodeService{}).MarkNodeDirty(f.nodeID); err != nil {
				t.Fatal(err)
			}
			sibling.renewOnNode(t)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRenewalFixture(t, initTrafficTestDB(t))
			sibling := f.onSibling(t)
			sibling.report(t, xray.ClientTraffic{ExpiryTime: f.ended})
			f.reportCutOff(t, xray.ClientTraffic{Up: renewalQuota, Down: 100, ExpiryTime: f.ended, ResetCount: tc.earlier})
			f.cleanNodes(t)
			tc.renew(f, sibling, t)
			f.cleanNodes(t)
			period := readTraffic(t, f.db, f.email).ExpiryTime
			if period <= f.ended {
				t.Fatalf("expiry = %d, want a renewal after %d", period, f.ended)
			}

			f.reportCutOff(t, xray.ClientTraffic{Up: renewalQuota, Down: 100, ExpiryTime: period, ResetCount: tc.earlier})
			if !readTraffic(t, f.db, f.email).Enable || !f.localClient(t).Enable || !f.recordEnabled(t) {
				t.Errorf("client_traffics enable %v, local settings %v, record %v; want all on",
					readTraffic(t, f.db, f.email).Enable, f.localClient(t).Enable, f.recordEnabled(t))
			}
			if got := f.deliverResets(t); len(got) != 1 || got[0] != f.email {
				t.Errorf("resets sent = %v, want the client's", got)
			}
		})
	}
}

// A node cuts a client off on its own counters, which the master can undercount (#4917). The renewal that
// brings the client back is whichever comes first, or a traffic reset, and all must know it was the quota.
func TestClientCutOffByNodeUsageComesBack(t *testing.T) {
	testClientCutOffByNodeUsageComesBack(t, initTrafficTestDB)
}

func TestClientCutOffByNodeUsageComesBackPostgres(t *testing.T) {
	testClientCutOffByNodeUsageComesBack(t, durablePostgresDB)
}

func testClientCutOffByNodeUsageComesBack(t *testing.T, open func(*testing.T) *gorm.DB) {
	t.Helper()
	for name, tc := range map[string]struct {
		restore     func(f, sibling renewalFixture, t *testing.T)
		wantRenewed int
	}{
		"master renews first":       {func(f, _ renewalFixture, t *testing.T) { f.maintain(t) }, 1},
		"another node renews first": {func(_, sibling renewalFixture, t *testing.T) { sibling.renewOnNode(t) }, 1},
		// It was told that the client is off, and on its own usage it cannot see the quota spent.
		"another node renews first and keeps it off": {func(f, sibling renewalFixture, t *testing.T) {
			sibling.reportCutOff(t, xray.ClientTraffic{Up: 5, Down: 5, ExpiryTime: f.renewed, ResetCount: 1})
			if !f.nodeDirty(t, sibling.nodeID) {
				t.Error("the renewing node is not told to switch the client back on")
			}
		}, 1},
		"the client's own reset cycle": {func(f, _ renewalFixture, t *testing.T) {
			if err := f.db.Model(&model.ClientRecord{}).Where("email = ?", f.email).UpdateColumn("traffic_reset", "daily").Error; err != nil {
				t.Fatal(err)
			}
			cycles, err := (&ClientService{}).GetClientsByTrafficReset("daily")
			if err != nil || len(cycles) != 1 || !cycles[0].Depleted() {
				t.Fatalf("clients on the cycle = %+v, err %v; want the one its quota cut off", cycles, err)
			}
			if _, err := (&ClientService{}).ResetTrafficByEmail(f.svc, f.email); err != nil {
				t.Fatal(err)
			}
		}, 0},
		"operator resets the traffic": {func(f, _ renewalFixture, t *testing.T) {
			if _, err := (&ClientService{}).ResetTrafficByEmail(f.svc, f.email); err != nil {
				t.Fatal(err)
			}
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRenewalFixture(t, open(t))
			sibling := f.onSibling(t)
			sibling.report(t, xray.ClientTraffic{ExpiryTime: f.ended})
			f.reportCutOff(t, xray.ClientTraffic{Up: renewalQuota, Down: 100, ExpiryTime: f.ended})
			if err := f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumns(map[string]any{"up": 1, "down": 0}).Error; err != nil {
				t.Fatal(err)
			}
			// Switched off long before the deadline, so only the usage tells the quota from an operator.
			if err := f.db.Model(&model.ClientRecord{}).Where("email = ?", f.email).UpdateColumn("updated_at", f.ended-time.Hour.Milliseconds()).Error; err != nil {
				t.Fatal(err)
			}
			f.cleanNodes(t)
			tc.restore(f, sibling, t)
			if got := readTraffic(t, f.db, f.email); !got.Enable || got.ResetCount != tc.wantRenewed {
				t.Errorf("client_traffics enable %v, renewals %d; want true, %d", got.Enable, got.ResetCount, tc.wantRenewed)
			}
			if !f.localClient(t).Enable || !f.recordEnabled(t) {
				t.Errorf("local settings enable %v, record %v; want both on", f.localClient(t).Enable, f.recordEnabled(t))
			}
		})
	}
}

// Usage that a node has yet to reset, or that a node which no longer hosts the client counted, says
// nothing about who switched the client off.
func TestStaleNodeUsageDoesNotReviveHandDisabledClient(t *testing.T) {
	for name, makeStale := range map[string]func(f renewalFixture) error{
		"reset owed": func(f renewalFixture) error {
			_, err := queueNodeResets(f.db, []string{f.email}, ResetByHand)
			return err
		},
		"client detached": func(f renewalFixture) error {
			return f.db.Where("inbound_id IN (?)", f.db.Model(&model.Inbound{}).Select("id").Where("node_id = ?", f.nodeID)).
				Delete(&model.ClientInbound{}).Error
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRenewalFixture(t, initTrafficTestDB(t))
			f.report(t, xray.ClientTraffic{Up: renewalQuota, ExpiryTime: f.ended})
			if err := errors.Join(
				f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumns(map[string]any{"up": 1, "down": 0, "enable": false}).Error,
				f.db.Model(&model.Inbound{}).Where("1 = 1").Update("settings", f.settings(f.ended, false)).Error,
				f.db.Model(&model.ClientRecord{}).Where("email = ?", f.email).
					UpdateColumns(map[string]any{"enable": false, "updated_at": f.ended - time.Hour.Milliseconds()}).Error,
				makeStale(f)); err != nil {
				t.Fatal(err)
			}
			f.maintain(t)
			if got := readTraffic(t, f.db, f.email); got.Enable || got.ResetCount != 1 || f.localClient(t).Enable {
				t.Errorf("client_traffics enable %v, renewals %d, local settings %v; want false, 1, false", got.Enable, got.ResetCount, f.localClient(t).Enable)
			}
		})
	}
}

func (f renewalFixture) localClient(t *testing.T) model.Client {
	t.Helper()
	return f.clientIn(t, f.local)
}

func (f renewalFixture) clientIn(t *testing.T, id int) model.Client {
	t.Helper()
	var ib model.Inbound
	if err := f.db.First(&ib, id).Error; err != nil {
		t.Fatal(err)
	}
	clients, err := f.svc.GetClients(&ib)
	if err != nil || len(clients) != 1 {
		t.Fatalf("inbound %d clients = %v, err %v; want 1", id, clients, err)
	}
	return clients[0]
}

// A move compares a digest of the settings it reserved, so a renewal may not change them.
// moveLocalInbound reserves the fixture's local inbound for a move and tells what the move compares later.
func (f renewalFixture) moveLocalInbound(t *testing.T) (job model.InboundMoveJob, digest func() string) {
	t.Helper()
	destination := model.Node{Name: "destination", Address: "127.0.0.1", Port: 2097, Enable: true}
	if err := f.db.Create(&destination).Error; err != nil {
		t.Fatal(err)
	}
	digest = func() string {
		t.Helper()
		var row model.Inbound
		if err := f.db.Take(&row, f.local).Error; err != nil {
			t.Fatal(err)
		}
		clients, err := (&ClientService{}).ListForInbound(f.db, f.local)
		if err != nil {
			t.Fatal(err)
		}
		_, sum, err := encodeDisabledMoveStage(row, clients)
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	job, err := f.svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: f.local, DestinationNodeID: destination.Id, SnapshotDigest: digest(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return job, digest
}

// stickInboundMove lets the move hold its inbound for longer than one that goes well.
func stickInboundMove(t *testing.T, db *gorm.DB, job model.InboundMoveJob) {
	t.Helper()
	since := time.Now().Add(-heldInboundIsStuckAfter - time.Second).UnixMilli()
	if err := db.Model(&model.InboundMoveJob{}).Where("id = ?", job.Epoch).UpdateColumn("created_at", since).Error; err != nil {
		t.Fatal(err)
	}
}

// A move compares the clients it reserved with those it finds at each step. A renewal, a cut-off or a first use
// in between made it fail for good; they wait for it now, unless it is stuck.
func TestClientLifecycleWaitsForAnInboundMove(t *testing.T) {
	usage := func(f renewalFixture, values map[string]any) error {
		return f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).Updates(values).Error
	}
	unused := func(t *testing.T, f renewalFixture) error {
		duration := -renewalPeriodDays * 24 * time.Hour.Milliseconds()
		f.storeLocalSettings(t, f.settings(duration, true))
		return errors.Join(usage(f, map[string]any{"expiry_time": duration}),
			f.db.Model(&model.ClientRecord{}).Where("email = ?", f.email).UpdateColumn("expiry_time", duration).Error)
	}
	running := time.Now().Add(time.Hour).UnixMilli()
	for _, tc := range []struct {
		name string
		// prepare runs before the move, tick is one pass of the traffic job.
		prepare, tick func(t *testing.T, f renewalFixture) error
		want          func(t *testing.T, f renewalFixture)
	}{
		{"renewed here", nil, func(t *testing.T, f renewalFixture) error { f.maintain(t); return nil }, func(t *testing.T, f renewalFixture) {
			if local, row := f.localClient(t), readTraffic(t, f.db, f.email); local.ExpiryTime != row.ExpiryTime || row.ExpiryTime <= f.ended || row.ResetCount != 1 {
				t.Errorf("local expiry %d, row expiry %d, renewals %d; want the period after %d once", local.ExpiryTime, row.ExpiryTime, row.ResetCount, f.ended)
			}
		}},
		{"renewed on a node", nil, func(t *testing.T, f renewalFixture) error { f.renewOnNode(t); return nil }, func(t *testing.T, f renewalFixture) {
			f.assertRenewedOnce(t)
		}},
		{"cut off here", func(_ *testing.T, f renewalFixture) error {
			return usage(f, map[string]any{"up": renewalQuota, "expiry_time": running})
		}, func(t *testing.T, f renewalFixture) error { f.maintain(t); return nil }, func(t *testing.T, f renewalFixture) {
			if readTraffic(t, f.db, f.email).Enable || f.localClient(t).Enable || f.recordEnabled(t) {
				t.Error("the client is still on")
			}
		}},
		{"cut off on a node", func(t *testing.T, f renewalFixture) error {
			if err := usage(f, map[string]any{"expiry_time": running}); err != nil {
				return err
			}
			f.report(t, xray.ClientTraffic{Up: renewalQuota - 10, ExpiryTime: running})
			return usage(f, map[string]any{"up": 1, "down": 0})
		}, func(t *testing.T, f renewalFixture) error {
			f.reportCutOff(t, xray.ClientTraffic{Up: renewalQuota, ExpiryTime: running})
			return nil
		}, func(t *testing.T, f renewalFixture) {
			if readTraffic(t, f.db, f.email).Enable || f.localClient(t).Enable || f.recordEnabled(t) {
				t.Error("the client is still on")
			}
		}},
		{"first used here", unused, func(_ *testing.T, f renewalFixture) error {
			return f.svc.addClientTraffic(f.db, []*xray.ClientTraffic{{Email: f.email, Up: 1}})
		}, func(t *testing.T, f renewalFixture) {
			if local, row := f.localClient(t), readTraffic(t, f.db, f.email); local.ExpiryTime <= 0 || local.ExpiryTime != row.ExpiryTime {
				t.Errorf("local expiry %d, row expiry %d; want one deadline", local.ExpiryTime, row.ExpiryTime)
			}
		}},
		{"first used on a node", unused, func(t *testing.T, f renewalFixture) error {
			f.report(t, xray.ClientTraffic{Up: 101, Down: 100, ExpiryTime: running})
			return nil
		}, func(t *testing.T, f renewalFixture) {
			if local, row := f.localClient(t), readTraffic(t, f.db, f.email); local.ExpiryTime != running || row.ExpiryTime != running {
				t.Errorf("local expiry %d, row expiry %d; want the node's %d", local.ExpiryTime, row.ExpiryTime, running)
			}
		}},
	} {
		for _, over := range []string{"finished", "stuck"} {
			t.Run(tc.name+", move "+over, func(t *testing.T) {
				f := newRenewalFixture(t, initTrafficTestDB(t))
				if tc.prepare != nil {
					if err := tc.prepare(t, f); err != nil {
						t.Fatal(err)
					}
				}
				job, digest := f.moveLocalInbound(t)
				if err := tc.tick(t, f); err != nil {
					t.Fatal(err)
				}
				if digest() != job.SnapshotDigest {
					t.Fatal("the move no longer finds what it reserved")
				}
				if over == "finished" {
					if err := inboundmove.CancelBeforeExecution(t.Context(), f.db, job.OperationID, job.Epoch); err != nil {
						t.Fatal(err)
					}
				} else {
					stickInboundMove(t, f.db, job)
				}
				if err := tc.tick(t, f); err != nil {
					t.Fatal(err)
				}
				tc.want(t, f)
			})
		}
	}
}

func TestClientLifecycleWaitsForTheMoveOfAnotherPanel(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	var row model.Inbound
	if err := f.db.Take(&row, f.local).Error; err != nil {
		t.Fatal(err)
	}
	p := inboundmove.ParticipantRequest{
		OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), InboundID: 22, Epoch: 4, ExpectedLocalID: row.Id,
		Role: inboundmove.Source, Resource: "tag:" + row.Tag, SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
		Authority: model.InboundMoveAuthority{
			CoordinatorIncarnation: strings.Repeat("b", 64), ParticipantIncarnation: inboundmove.CurrentIncarnation(), CredentialDigest: strings.Repeat("c", 64),
		},
	}
	if err := inboundmove.EnrollPeer(t.Context(), f.db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := ReserveInboundMoveParticipant(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	f.maintain(t)
	if got := f.localClient(t).ExpiryTime; got != f.ended {
		t.Errorf("expiry during the move = %d, want it untouched at %d", got, f.ended)
	}
	if err := inboundmove.ReleaseHeldElsewhere(t.Context(), f.db, p.OperationID, p.Epoch); err != nil {
		t.Fatal(err)
	}
	f.maintain(t)
	if got := f.localClient(t).ExpiryTime; got <= f.ended {
		t.Errorf("expiry after the move = %d, want the next period", got)
	}
}

// Settings can still hold the older deadline: written by an earlier release, or skipped while a
// move held the inbound. Saving that inbound must not put it back on the shared row.
func TestSavingInboundKeepsTheRunningDeadline(t *testing.T) {
	t.Run("first use", func(t *testing.T) {
		f := newFirstUseFixture(t, initTrafficTestDB(t))
		deadline := f.driftAfterActivation(t)
		saveUntouchedInbound(t, f.svc, f.local)
		if got := readTraffic(t, f.db, f.activated).ExpiryTime; got != deadline {
			t.Errorf("client_traffics expiry = %d, want %d", got, deadline)
		}
		if got := f.settingsExpiry(t, f.local, f.activated); got != deadline {
			t.Errorf("saved settings expiry = %d, want %d", got, deadline)
		}
		if got := f.settingsExpiry(t, f.local, f.dormant); got != firstUseDuration {
			t.Errorf("unused client expiry = %d, want its duration %d", got, firstUseDuration)
		}
	})
	t.Run("renewal", func(t *testing.T) {
		f := newRenewalFixture(t, initTrafficTestDB(t))
		f.renewOnNode(t)
		f.storeLocalSettings(t, f.settings(f.ended, true))
		saveUntouchedInbound(t, f.svc, f.local)
		f.maintain(t)
		f.assertRenewedOnce(t)
	})
	// Before the renewal the quota had also switched the client off in that inbound.
	t.Run("renewal of a depleted client", func(t *testing.T) {
		f := newRenewalFixture(t, initTrafficTestDB(t))
		f.renewOnNode(t)
		f.storeLocalSettings(t, f.settings(f.ended, false))
		saveUntouchedInbound(t, f.svc, f.local)
		f.maintain(t)
		f.assertRenewedOnce(t)
		f.assertOneCoreAdd(t)
	})
	// A form opened before the client was attached posts a list the save replaces with the stored one.
	t.Run("renewal saved from an older form", func(t *testing.T) {
		f := newRenewalFixture(t, initTrafficTestDB(t))
		f.renewOnNode(t)
		f.storeLocalSettings(t, f.settings(f.ended, false))
		form, err := f.svc.GetInbound(f.local)
		if err != nil {
			t.Fatal(err)
		}
		form.Settings = `{"clients":[],"decryption":"none"}`
		epoch, _ := xrayState.currentBuildState()
		if _, _, err := f.svc.UpdateInbound(form); err != nil {
			t.Fatal(err)
		}
		if after, _ := xrayState.currentBuildState(); after == epoch {
			t.Error("a core starting during the save would keep a config without the restored client")
		}
		f.assertRenewedOnce(t)
		f.assertOneCoreAdd(t)
	})
}

// A master that sets a client back to "start after first use" pushes the duration to the node;
// the node's running deadline must give way to it.
func TestMasterPushRestartsFirstUseOnNode(t *testing.T) {
	f := newFirstUseFixture(t, initTrafficTestDB(t))
	f.driftAfterActivation(t)
	push, err := f.svc.GetInbound(f.local)
	if err != nil {
		t.Fatal(err)
	}
	push.Remark = "pushed"
	if _, _, err := (&InboundService{FromNodeSync: true}).UpdateInbound(push); err != nil {
		t.Fatal(err)
	}
	if got := readTraffic(t, f.db, f.activated).ExpiryTime; got != firstUseDuration {
		t.Errorf("client_traffics expiry = %d, want the pushed duration %d", got, firstUseDuration)
	}
}
