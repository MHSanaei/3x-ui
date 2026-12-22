package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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
		node := model.Node{Name: tag + suffix, Address: "127.0.0.1", Port: 2096, Enable: true}
		if err := db.Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		nodeIDs = append(nodeIDs, node.Id)
	}
	f.nodeID = nodeIDs[0]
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
	syncNodeWithSettings(t, f.svc, f.nodeID, f.nodeTag, f.settings(stats.ExpiryTime, true), stats)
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

// A node that spends the quota switches the shared row off and leaves the local settings on, so a core
// built since then lacks the client. The master can undercount that usage (#4917).
func TestNodeRenewalRestoresClientTheNodeCutOff(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	cutOff := xray.ClientTraffic{Email: f.email, Up: renewalQuota, Down: 100, Total: renewalQuota, ExpiryTime: f.ended, Reset: renewalPeriodDays, ResetMax: 1}
	syncNodeWithSettings(t, f.svc, f.nodeID, f.nodeTag, f.settings(f.ended, false), cutOff)
	if readTraffic(t, f.db, f.email).Enable || !f.localClient(t).Enable {
		t.Fatal("fixture must leave the shared row off and the local settings on")
	}
	if err := f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumn("up", 1).Error; err != nil {
		t.Fatal(err)
	}
	f.cleanNodes(t)
	f.renewOnNode(t)
	f.assertRenewedOnce(t)
	f.assertOneCoreAdd(t)
}

// Nodes before v3.12 switch a client back on whenever they renew it, one the operator disabled by
// hand included. That must not spread to the other inbounds.
func TestNodeRenewalKeepsHandDisabledClientOffElsewhere(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	for _, id := range []int{f.local, f.sibling} {
		if err := f.db.Model(&model.Inbound{}).Where("id = ?", id).Update("settings", f.settings(f.ended, false)).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.Model(&xray.ClientTraffic{}).Where("email = ?", f.email).UpdateColumn("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.ClientRecord{}).Where("email = ?", f.email).
		UpdateColumns(map[string]any{"enable": false, "updated_at": f.ended - time.Hour.Milliseconds()}).Error; err != nil {
		t.Fatal(err)
	}
	f.renewOnNode(t)

	for name, id := range map[string]int{"local": f.local, "second node": f.sibling} {
		if got := f.clientIn(t, id); got.Enable || got.ExpiryTime != f.renewed {
			t.Errorf("%s settings enable %v, expiry %d; want false, %d", name, got.Enable, got.ExpiryTime, f.renewed)
		}
	}
	if len(f.core.addUsers) != 0 {
		t.Errorf("the hand-disabled client was added to the core: %v", f.core.addUsers)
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
func TestNodeRenewalWaitsForInboundMove(t *testing.T) {
	f := newRenewalFixture(t, initTrafficTestDB(t))
	destination := model.Node{Name: "destination", Address: "127.0.0.1", Port: 2097, Enable: true}
	if err := f.db.Create(&destination).Error; err != nil {
		t.Fatal(err)
	}
	job, err := f.svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: f.local, DestinationNodeID: destination.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.renewOnNode(t)
	if got := f.localClient(t).ExpiryTime; got != f.ended {
		t.Errorf("reserved inbound expiry = %d, want it untouched at %d", got, f.ended)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), f.db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	saveUntouchedInbound(t, f.svc, f.local)
	f.assertRenewedOnce(t)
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
