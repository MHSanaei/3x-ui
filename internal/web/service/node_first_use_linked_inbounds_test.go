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

const firstUseDuration = int64(-2592000000)

// firstUseFixture is one delayed-start client on a node inbound, a second node's inbound
// and a local inbound that also hosts a client nobody has connected yet.
type firstUseFixture struct {
	db                  *gorm.DB
	svc                 *InboundService
	nodeID              int
	nodeTag             string
	local, sibling      int
	activated, dormant  string
	activatedNodeConfig string
}

func newFirstUseFixture(t *testing.T, db *gorm.DB) firstUseFixture {
	t.Helper()
	tag := fmt.Sprintf("first-use-%d", time.Now().UnixNano())
	f := firstUseFixture{db: db, svc: &InboundService{}, nodeTag: tag + "-n1", activated: tag + "@x", dormant: tag + "-dormant@x"}
	entry := func(email string) string {
		return fmt.Sprintf(`{"id":"5f3a2c1e-7b44-4d0e-9a55-%012x","email":%q,"enable":true,"expiryTime":%d}`, len(email), email, firstUseDuration)
	}
	f.activatedNodeConfig = `{"clients":[` + entry(f.activated) + `],"decryption":"none"}`
	attach := func(inboundTag string, port int, nodeID *int, settings string) int {
		t.Helper()
		ib := &model.Inbound{
			UserId: 1, Tag: inboundTag, Enable: true, Port: port, Protocol: model.VLESS,
			NodeID: nodeID, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`,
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
	nodeInbound := attach(f.nodeTag, 42541, &nodeIDs[0], f.activatedNodeConfig)
	f.sibling = attach(tag+"-n2", 42542, &nodeIDs[1], f.activatedNodeConfig)
	f.local = attach(tag+"-local", 42543, nil, `{"clients":[`+entry(f.activated)+`,`+entry(f.dormant)+`],"decryption":"none"}`)
	for email, inboundID := range map[string]int{f.activated: nodeInbound, f.dormant: f.local} {
		if err := db.Create(&xray.ClientTraffic{InboundId: inboundID, Email: email, ExpiryTime: firstUseDuration, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f firstUseFixture) activateOnNode(t *testing.T) int64 {
	t.Helper()
	deadline := time.Now().Add(10 * 24 * time.Hour).UnixMilli()
	syncNodeWithSettings(t, f.svc, f.nodeID, f.nodeTag, f.activatedNodeConfig,
		xray.ClientTraffic{Email: f.activated, Up: 1, ExpiryTime: deadline, Enable: true})
	return deadline
}

// driftAfterActivation leaves what releases before the fix stored: the deadline is running
// on the shared rows while every linked inbound still holds the duration.
func (f firstUseFixture) driftAfterActivation(t *testing.T) int64 {
	t.Helper()
	deadline := time.Now().Add(10 * 24 * time.Hour).UnixMilli()
	for _, row := range []any{&xray.ClientTraffic{}, &model.ClientRecord{}} {
		if err := f.db.Model(row).Where("email = ?", f.activated).UpdateColumn("expiry_time", deadline).Error; err != nil {
			t.Fatal(err)
		}
	}
	return deadline
}

// repair runs one window of the maintenance job, starting at the activated client.
func (f firstUseFixture) repair(t *testing.T) {
	t.Helper()
	var record model.ClientRecord
	if err := f.db.Where("email = ?", f.activated).First(&record).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := (&ClientService{}).RepairClientActivationExpiries(record.Id - 1); err != nil {
		t.Fatal(err)
	}
}

func (f firstUseFixture) settingsExpiry(t *testing.T, inboundID int, email string) int64 {
	t.Helper()
	var ib model.Inbound
	if err := f.db.First(&ib, inboundID).Error; err != nil {
		t.Fatal(err)
	}
	clients, err := f.svc.GetClients(&ib)
	if err != nil {
		t.Fatal(err)
	}
	for i := range clients {
		if clients[i].Email == email {
			return clients[i].ExpiryTime
		}
	}
	t.Fatalf("inbound %d lost client %q", inboundID, email)
	return 0
}

func (f firstUseFixture) assertDeadline(t *testing.T, want int64) {
	t.Helper()
	for name, id := range map[string]int{"local": f.local, "second node": f.sibling} {
		if got := f.settingsExpiry(t, id, f.activated); got != want {
			t.Errorf("%s inbound settings expiry = %d, want %d", name, got, want)
		}
	}
	if got := readTraffic(t, f.db, f.activated).ExpiryTime; got != want {
		t.Errorf("client_traffics expiry = %d, want %d", got, want)
	}
	var record model.ClientRecord
	if err := f.db.Where("email = ?", f.activated).First(&record).Error; err != nil {
		t.Fatal(err)
	}
	if record.ExpiryTime != want {
		t.Errorf("client record expiry = %d, want %d", record.ExpiryTime, want)
	}
}

func TestNodeFirstUseReachesLinkedInbounds(t *testing.T) {
	testNodeFirstUseReachesLinkedInbounds(t, initTrafficTestDB(t))
}

func TestNodeFirstUseReachesLinkedInboundsPostgres(t *testing.T) {
	testNodeFirstUseReachesLinkedInbounds(t, durablePostgresDB(t))
}

func testNodeFirstUseReachesLinkedInbounds(t *testing.T, db *gorm.DB) {
	t.Helper()
	f := newFirstUseFixture(t, db)
	deadline := f.activateOnNode(t)
	f.assertDeadline(t, deadline)
	if got := f.settingsExpiry(t, f.local, f.dormant); got != firstUseDuration {
		t.Errorf("unused client expiry = %d, want its duration %d", got, firstUseDuration)
	}
}

// Saving an untouched local inbound and then using it is what granted the second period (#7714).
func TestNodeFirstUseIsNotRestartedByLocalInbound(t *testing.T) {
	f := newFirstUseFixture(t, initTrafficTestDB(t))
	deadline := f.activateOnNode(t)

	form, err := f.svc.GetInbound(f.local)
	if err != nil {
		t.Fatal(err)
	}
	form.Remark = "renamed"
	if _, _, err := f.svc.UpdateInbound(form); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		return f.svc.addClientTraffic(tx, []*xray.ClientTraffic{{Email: f.activated, Up: 5, Down: 5}})
	}); err != nil {
		t.Fatal(err)
	}
	f.assertDeadline(t, deadline)
}

func TestRepairClientActivationExpiriesLiftsInboundSettings(t *testing.T) {
	testRepairClientActivationExpiriesLiftsInboundSettings(t, initTrafficTestDB(t))
}

func TestRepairClientActivationExpiriesLiftsInboundSettingsPostgres(t *testing.T) {
	testRepairClientActivationExpiriesLiftsInboundSettings(t, durablePostgresDB(t))
}

func testRepairClientActivationExpiriesLiftsInboundSettings(t *testing.T, db *gorm.DB) {
	t.Helper()
	f := newFirstUseFixture(t, db)
	deadline := f.driftAfterActivation(t)
	f.repair(t)
	f.assertDeadline(t, deadline)
	if got := f.settingsExpiry(t, f.local, f.dormant); got != firstUseDuration {
		t.Errorf("unused client expiry = %d, want its duration %d", got, firstUseDuration)
	}
}

// A client nobody has used yet keeps matching the drift filter, so an idle pass must not
// read whole inbounds while it holds the serialized writer.
func TestRepairClientActivationExpiriesReadsSettingsOffTheWriter(t *testing.T) {
	db := initTrafficTestDB(t)
	f := newFirstUseFixture(t, db)
	const name = "test:inbound_reads_in_tx"
	reads := 0
	if err := db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); inTx && tx.Statement.Table == "inbounds" {
			reads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })

	f.repair(t)
	if reads != 0 {
		t.Errorf("idle repair read inbounds %d times inside the writer transaction, want 0", reads)
	}
	deadline := f.driftAfterActivation(t)
	f.repair(t)
	f.assertDeadline(t, deadline)
}

// A disabled-inbound move digests the settings it reserved, so they may not change under it.
func TestFirstUseLiftWaitsForInboundMove(t *testing.T) {
	for name, trigger := range map[string]func(firstUseFixture, *testing.T) int64{
		"node activation": firstUseFixture.activateOnNode,
		"repair job": func(f firstUseFixture, t *testing.T) int64 {
			deadline := f.driftAfterActivation(t)
			f.repair(t)
			return deadline
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFirstUseFixture(t, initTrafficTestDB(t))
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
			deadline := trigger(f, t)
			if got := f.settingsExpiry(t, f.local, f.activated); got != firstUseDuration {
				t.Errorf("reserved inbound expiry = %d, want it untouched at %d", got, firstUseDuration)
			}
			if got := f.settingsExpiry(t, f.sibling, f.activated); got != deadline {
				t.Errorf("unreserved inbound expiry = %d, want %d", got, deadline)
			}
			if err := inboundmove.CancelBeforeExecution(t.Context(), f.db, job.OperationID, job.Epoch); err != nil {
				t.Fatal(err)
			}
			f.repair(t)
			f.assertDeadline(t, deadline)
		})
	}
}
