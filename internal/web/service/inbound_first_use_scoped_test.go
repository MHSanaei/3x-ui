package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestAdjustTrafficsScopedBystanderIsolation(t *testing.T) {
	testAdjustTrafficsScopedBystanderIsolation(t, initTrafficTestDB(t))
}

func TestAdjustTrafficsScopedBystanderIsolationPostgres(t *testing.T) {
	testAdjustTrafficsScopedBystanderIsolation(t, durablePostgresDB(t))
}

// First-use activation must never touch bystander client rows, links, or JSON bytes,
// even when linked inbounds hold divergent bystander copies (#7802).
func testAdjustTrafficsScopedBystanderIsolation(t *testing.T, db *gorm.DB) {
	t.Helper()
	svc := &InboundService{}
	tag := fmt.Sprintf("scoped-act-%d", time.Now().UnixNano())
	const (
		fractionalDuration = int64(-90500)
		dormantDuration    = int64(-604800000)
		exactBigInt        = int64(9007199254740993)
		createdStamp       = int64(1700000000123)
	)

	activatedEmail := tag + "-act@x"
	divBystander := tag + "-div@x"
	sameBystander := tag + "-same@x"
	dormantBystander := tag + "-dormant@x"

	var nodeIDs []int
	for _, suffix := range []string{"-n1", "-n2"} {
		n := model.Node{Name: tag + suffix, Address: "127.0.0.1", Port: 2096, Enable: true}
		if err := db.Create(&n).Error; err != nil {
			t.Fatal(err)
		}
		nodeIDs = append(nodeIDs, n.Id)
	}

	divRawLocal := fmt.Sprintf(`{"id":"11111111-1111-4111-8111-000000000001","email":%q,"enable":true,"expiryTime":1800000000000,"tgId":%d,"bystanderExtra":{"k":"local"}}`, divBystander, exactBigInt)
	divRawNode1 := fmt.Sprintf(`{"id":"11111111-1111-4111-8111-000000000001","email":%q,"enable":false,"expiryTime":1750000000000,"tgId":%d,"bystanderExtra":{"k":"n1"}}`, divBystander, exactBigInt)
	divRawNode2 := fmt.Sprintf(`{"id":"11111111-1111-4111-8111-000000000001","email":%q,"enable":false,"expiryTime":1710000000000,"tgId":%d,"bystanderExtra":{"k":"n2"}}`, divBystander, exactBigInt)
	sameRaw := fmt.Sprintf(`{"id":"22222222-2222-4222-8222-000000000002","email":%q,"enable":true,"expiryTime":1850000000000}`, sameBystander)
	dormantRaw := fmt.Sprintf(`{"id":"33333333-3333-4333-8333-000000000003","email":%q,"enable":true,"expiryTime":%d}`, dormantBystander, dormantDuration)
	actRawLocal := fmt.Sprintf(`{"id":"44444444-4444-4444-8444-000000000004","email":%q,"enable":true,"expiryTime":%d,"tgId":%d,"created_at":%d,"customMeta":{"nested":[1,2]}}`, activatedEmail, fractionalDuration, exactBigInt, createdStamp)
	actRawNode1 := fmt.Sprintf(`{"id":"44444444-4444-4444-8444-000000000004","email":%q,"enable":false,"expiryTime":%d,"tgId":%d,"created_at":%d,"customMeta":{"nested":[3,4]}}`, activatedEmail, fractionalDuration, exactBigInt, createdStamp)
	actRawNode2 := fmt.Sprintf(`{"id":"44444444-4444-4444-8444-000000000004","email":%q,"enable":true,"expiryTime":%d,"tgId":%d,"created_at":%d}`, activatedEmail, fractionalDuration, exactBigInt, createdStamp)

	createLinked := func(ibTag string, port int, nodeID *int, settings string) *model.Inbound {
		t.Helper()
		ib := &model.Inbound{
			UserId: 1, Tag: ibTag, Enable: true, Port: port, Protocol: model.VLESS,
			NodeID: nodeID, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`,
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		cs, err := svc.GetClients(ib)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.clientService.SyncInbound(db, ib.Id, cs); err != nil {
			t.Fatal(err)
		}
		return ib
	}

	// Reversed client ordering across inbounds exercises order-independent patching.
	ibNode1 := createLinked(tag+"-n1", 46101, &nodeIDs[0], `{"clients":[`+divRawNode1+`,`+sameRaw+`,`+actRawNode1+`],"decryption":"none","topCustom":42}`)
	ibLocal := createLinked(tag+"-local", 46102, nil, `{"clients":[`+actRawLocal+`,`+divRawLocal+`,`+sameRaw+`,`+dormantRaw+`],"decryption":"none"}`)
	ibNode2 := createLinked(tag+"-n2", 46103, &nodeIDs[1], `{"clients":[`+sameRaw+`,`+actRawNode2+`,`+divRawNode2+`],"decryption":"none"}`)

	// Set canonical bystander record distinct from the last-synced inbound copy.
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", divBystander).UpdateColumns(map[string]any{
		"enable": true, "expiry_time": int64(1900000000000), "comment": "operator note", "updated_at": int64(555000),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientInbound{}).Where("inbound_id IN ?", []int{ibNode1.Id, ibLocal.Id, ibNode2.Id}).
		UpdateColumn("created_at", 1).Error; err != nil {
		t.Fatal(err)
	}
	// Seed activated client with a stale inbound_id to verify client_inbounds lookup.
	for _, row := range []xray.ClientTraffic{
		{InboundId: 99999, Email: activatedEmail, Enable: true, ExpiryTime: fractionalDuration},
		{InboundId: ibLocal.Id, Email: divBystander, Enable: true, ExpiryTime: 1900000000000, Total: 1000},
		{InboundId: ibLocal.Id, Email: sameBystander, Enable: true, ExpiryTime: 1850000000000},
		{InboundId: ibLocal.Id, Email: dormantBystander, Enable: true, ExpiryTime: dormantDuration},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}

	bystanderBefore := make(map[string]model.ClientRecord, 3)
	for _, email := range []string{divBystander, sameBystander, dormantBystander} {
		var rec model.ClientRecord
		if err := db.Where("email = ?", email).First(&rec).Error; err != nil {
			t.Fatal(err)
		}
		bystanderBefore[email] = rec
	}

	var clientUpdates, linkWrites, inboundUpdates atomic.Int64
	var nonActivatedClientWrite atomic.Bool
	const (
		uCB = "test:scoped_act_updates"
		cCB = "test:scoped_act_creates"
		dCB = "test:scoped_act_deletes"
	)
	if err := db.Callback().Update().After("gorm:update").Register(uCB, func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		switch tx.Statement.Table {
		case "clients":
			clientUpdates.Add(1)
			matchedAct := false
			for _, v := range tx.Statement.Vars {
				if s, ok := v.(string); ok && s == activatedEmail {
					matchedAct = true
					break
				}
			}
			if !matchedAct {
				nonActivatedClientWrite.Store(true)
			}
		case "client_inbounds":
			linkWrites.Add(1)
		case "inbounds":
			if strings.Contains(strings.ToLower(tx.Statement.SQL.String()), "settings") {
				inboundUpdates.Add(1)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(uCB) })
	if err := db.Callback().Create().After("gorm:create").Register(cCB, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "client_inbounds" {
			linkWrites.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Create().Remove(cCB) })
	if err := db.Callback().Delete().After("gorm:delete").Register(dCB, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "client_inbounds" {
			linkWrites.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Delete().Remove(dCB) })

	batchID := "batch-" + tag + "-1"
	before := time.Now().UnixMilli()
	if _, _, err := svc.AddXrayTrafficBatch(batchID, nil, []*xray.ClientTraffic{
		{Email: activatedEmail, Up: 120, Down: 340},
	}); err != nil {
		t.Fatalf("AddXrayTrafficBatch(first use): %v", err)
	}
	after := time.Now().UnixMilli()

	if nonActivatedClientWrite.Load() {
		t.Fatal("observed a clients table UPDATE targeting a non-activated row")
	}
	if got := clientUpdates.Load(); got != 1 {
		t.Fatalf("clients UPDATE count = %d, want exactly 1 (activated email only)", got)
	}
	if got := linkWrites.Load(); got != 0 {
		t.Fatalf("client_inbounds write count = %d, want 0", got)
	}
	if got := inboundUpdates.Load(); got != 3 {
		t.Fatalf("inbounds UPDATE count = %d, want 3 linked inbounds", got)
	}

	var ct xray.ClientTraffic
	if err := db.Where("email = ?", activatedEmail).First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	deadline := ct.ExpiryTime
	if deadline < before-fractionalDuration || deadline > after-fractionalDuration {
		t.Fatalf("activated deadline = %d, want in [%d, %d]", deadline, before-fractionalDuration, after-fractionalDuration)
	}
	if ct.Up != 120 || ct.Down != 340 {
		t.Fatalf("activated traffic = (%d,%d), want (120,340)", ct.Up, ct.Down)
	}

	var actRec model.ClientRecord
	if err := db.Where("email = ?", activatedEmail).First(&actRec).Error; err != nil {
		t.Fatal(err)
	}
	if actRec.ExpiryTime != deadline || !actRec.Enable || actRec.UpdatedAt < before {
		t.Fatalf("activated clients row = expiry:%d enable:%v updated:%d, want expiry:%d enable:true updated>=%d",
			actRec.ExpiryTime, actRec.Enable, actRec.UpdatedAt, deadline, before)
	}

	// Bystander rows must keep exact fields and snapshot_revision with zero writes.
	for email, want := range bystanderBefore {
		var got model.ClientRecord
		if err := db.Where("email = ?", email).First(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got.SnapshotRevision != want.SnapshotRevision || got.Enable != want.Enable ||
			got.ExpiryTime != want.ExpiryTime || got.Comment != want.Comment || got.UpdatedAt != want.UpdatedAt {
			t.Errorf("bystander %s mutated: got rev=%q enable=%v exp=%d comment=%q upd=%d; want rev=%q enable=%v exp=%d comment=%q upd=%d",
				email, got.SnapshotRevision, got.Enable, got.ExpiryTime, got.Comment, got.UpdatedAt,
				want.SnapshotRevision, want.Enable, want.ExpiryTime, want.Comment, want.UpdatedAt)
		}
	}

	// Bystander handDisabledEmails must remain empty because enable was never overwritten.
	keepOff, err := handDisabledEmails(db, []string{divBystander})
	if err != nil || len(keepOff) != 0 {
		t.Fatalf("handDisabledEmails(%s) = %v (%v), want empty", divBystander, keepOff, err)
	}

	// Every link row must keep its sentinel created_at.
	var links []model.ClientInbound
	if err := db.Where("inbound_id IN ?", []int{ibNode1.Id, ibLocal.Id, ibNode2.Id}).Find(&links).Error; err != nil {
		t.Fatal(err)
	}
	for _, link := range links {
		if link.CreatedAt != 1 {
			t.Fatalf("client_inbounds link (%d,%d) created_at = %d, want 1", link.InboundId, link.ClientId, link.CreatedAt)
		}
	}

	// Verify linked settings: activated entry preserves exact fields/overrides; bystanders stay byte-identical.
	expectInbound := []struct {
		id         int
		wantEnable bool
		wantSubs   []string
		wantMeta   bool
	}{
		{ibNode1.Id, false, []string{divRawNode1, sameRaw, `"topCustom":42`}, true},
		{ibLocal.Id, true, []string{divRawLocal, sameRaw, dormantRaw}, true},
		{ibNode2.Id, true, []string{sameRaw, divRawNode2}, false},
	}
	for _, tc := range expectInbound {
		var ib model.Inbound
		if err := db.First(&ib, tc.id).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(ib.Settings, "\n  ") {
			t.Errorf("inbound %d settings were re-indented by MarshalIndent", tc.id)
		}
		for _, rawSub := range tc.wantSubs {
			if !strings.Contains(ib.Settings, rawSub) {
				t.Errorf("inbound %d bystander/top-level bytes altered; missing %s", tc.id, rawSub)
			}
		}
		var doc struct {
			Clients []map[string]json.RawMessage `json:"clients"`
		}
		if err := json.Unmarshal([]byte(ib.Settings), &doc); err != nil {
			t.Fatalf("unmarshal inbound %d settings: %v", tc.id, err)
		}
		foundAct := false
		for _, entry := range doc.Clients {
			var em string
			_ = json.Unmarshal(entry["email"], &em)
			if em != activatedEmail {
				continue
			}
			foundAct = true
			if gotExp, ok := parseJSONInt64(entry["expiryTime"]); !ok || gotExp != deadline {
				t.Errorf("inbound %d activated expiryTime = %d (ok=%v), want %d", tc.id, gotExp, ok, deadline)
			}
			var gotEnable bool
			if err := json.Unmarshal(entry["enable"], &gotEnable); err != nil || gotEnable != tc.wantEnable {
				t.Errorf("inbound %d activated enable = %v (%v), want %v", tc.id, gotEnable, err, tc.wantEnable)
			}
			if gotTg, ok := parseJSONInt64(entry["tgId"]); !ok || gotTg != exactBigInt {
				t.Errorf("inbound %d activated tgId = %d (ok=%v), want exact %d", tc.id, gotTg, ok, exactBigInt)
			}
			if gotCreated, ok := parseJSONInt64(entry["created_at"]); !ok || gotCreated != createdStamp {
				t.Errorf("inbound %d activated created_at = %d (ok=%v), want %d", tc.id, gotCreated, ok, createdStamp)
			}
			if gotUpdated, ok := parseJSONInt64(entry["updated_at"]); !ok || gotUpdated < before {
				t.Errorf("inbound %d activated updated_at = %d (ok=%v), want >= %d", tc.id, gotUpdated, ok, before)
			}
			if tc.wantMeta && len(entry["customMeta"]) == 0 {
				t.Errorf("inbound %d lost unknown field customMeta on activated client", tc.id)
			}
		}
		if !foundAct {
			t.Errorf("inbound %d lost activated client %s", tc.id, activatedEmail)
		}
	}

	// Duplicate receipt replay must not double-count traffic or alter the winning deadline.
	clientUpdates.Store(0)
	inboundUpdates.Store(0)
	if _, _, err := svc.AddXrayTrafficBatch(batchID, nil, []*xray.ClientTraffic{
		{Email: activatedEmail, Up: 120, Down: 340},
	}); err != nil {
		t.Fatalf("duplicate receipt replay: %v", err)
	}
	if err := db.Where("email = ?", activatedEmail).First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 120 || ct.Down != 340 || ct.ExpiryTime != deadline {
		t.Fatalf("after duplicate replay: up=%d down=%d expiry=%d, want 120/340/%d", ct.Up, ct.Down, ct.ExpiryTime, deadline)
	}

	// A second traffic batch must accumulate bytes without restarting the positive deadline.
	if _, _, err := svc.AddXrayTrafficBatch("batch-"+tag+"-2", nil, []*xray.ClientTraffic{
		{Email: activatedEmail, Up: 50, Down: 60},
	}); err != nil {
		t.Fatalf("second traffic batch: %v", err)
	}
	if err := db.Where("email = ?", activatedEmail).First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 170 || ct.Down != 400 || ct.ExpiryTime != deadline {
		t.Fatalf("after second batch: up=%d down=%d expiry=%d, want 170/400/%d", ct.Up, ct.Down, ct.ExpiryTime, deadline)
	}
	if clientUpdates.Load() != 0 || inboundUpdates.Load() != 0 {
		t.Fatalf("post-activation ticks wrote clients=%d inbounds=%d, want 0/0", clientUpdates.Load(), inboundUpdates.Load())
	}

	// Subscription and Xray client views must reflect the activated deadline and intact bystanders.
	listed, err := svc.ListClientsForInbound(ibLocal.Id)
	if err != nil {
		t.Fatalf("ListClientsForInbound: %v", err)
	}
	byEmail := make(map[string]model.Client, len(listed))
	for _, c := range listed {
		byEmail[c.Email] = c
	}
	if byEmail[activatedEmail].ExpiryTime != deadline {
		t.Errorf("ListClientsForInbound activated expiry = %d, want %d", byEmail[activatedEmail].ExpiryTime, deadline)
	}
	if !byEmail[divBystander].Enable || byEmail[divBystander].ExpiryTime != 1900000000000 {
		t.Errorf("ListClientsForInbound bystander mutated: %+v", byEmail[divBystander])
	}
	if byEmail[dormantBystander].ExpiryTime != dormantDuration {
		t.Errorf("ListClientsForInbound dormant expiry = %d, want %d", byEmail[dormantBystander].ExpiryTime, dormantDuration)
	}
}

// Local first-use activation must keep a move-reserved inbound's full digest
// (both settings and attached client records) unchanged until the move ends.
func TestLocalFirstUseWaitsForInboundMove(t *testing.T) {
	f := newFirstUseFixture(t, initTrafficTestDB(t))
	destination := model.Node{Name: "move-dest", Address: "127.0.0.1", Port: 2097, Enable: true}
	if err := f.db.Create(&destination).Error; err != nil {
		t.Fatal(err)
	}
	moveDigest := func() string {
		t.Helper()
		var ib model.Inbound
		if err := f.db.First(&ib, f.local).Error; err != nil {
			t.Fatal(err)
		}
		var links []model.ClientInbound
		if err := f.db.Where("inbound_id = ?", f.local).Order("client_id").Find(&links).Error; err != nil {
			t.Fatal(err)
		}
		ids := make([]int, len(links))
		for i, l := range links {
			ids[i] = l.ClientId
		}
		var recs []model.ClientRecord
		if err := f.db.Where("id IN ?", ids).Order("id").Find(&recs).Error; err != nil {
			t.Fatal(err)
		}
		_, digest, err := encodeDisabledMoveSnapshot(&inboundMoveSnapshot{Inbound: ib, Clients: recs, Memberships: links})
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	beforeDigest := moveDigest()
	job, err := f.svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: f.local, DestinationNodeID: destination.Id,
		SnapshotDigest: beforeDigest,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := f.svc.AddXrayTrafficBatch("batch-local-move-fence", nil, []*xray.ClientTraffic{
		{Email: f.activated, Up: 10, Down: 20},
	}); err != nil {
		t.Fatalf("AddXrayTrafficBatch: %v", err)
	}
	deadline := readTraffic(t, f.db, f.activated).ExpiryTime
	if deadline <= 0 {
		t.Fatalf("client_traffics expiry = %d, want > 0", deadline)
	}
	if afterDigest := moveDigest(); afterDigest != beforeDigest {
		t.Fatalf("reserved inbound move digest drifted from %s to %s during first use", beforeDigest, afterDigest)
	}
	if got := f.settingsExpiry(t, f.local, f.activated); got != firstUseDuration {
		t.Errorf("reserved local inbound expiry = %d, want untouched %d", got, firstUseDuration)
	}
	var rec model.ClientRecord
	if err := f.db.Where("email = ?", f.activated).First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.ExpiryTime != firstUseDuration {
		t.Errorf("client record expiry while inbound reserved = %d, want untouched %d", rec.ExpiryTime, firstUseDuration)
	}
	if got := f.settingsExpiry(t, f.sibling, f.activated); got != deadline {
		t.Errorf("unreserved sibling inbound expiry = %d, want %d", got, deadline)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), f.db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	f.repair(t)
	f.assertDeadline(t, deadline)
}

// A detached client with no client_inbounds links must not start its delayed-start
// period on zero-byte polls, even when mixed with an attached client activating.
func TestAdjustTrafficsSkipsDetachedClientWithNoLinkedInbounds(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	const duration = int64(-604800000)

	attached := model.Client{Email: "attached@x", ID: uuid.NewString(), Enable: true, ExpiryTime: duration}
	ib := mkInbound(t, 46151, model.VLESS, clientsSettings(t, []model.Client{attached}))
	if err := svc.clientService.SyncInbound(db, ib.Id, []model.Client{attached}); err != nil {
		t.Fatal(err)
	}
	detachedRec := model.ClientRecord{Email: "detached@x", SubID: "sub-det", UUID: uuid.NewString(), Enable: true, ExpiryTime: duration}
	if err := db.Create(&detachedRec).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range []xray.ClientTraffic{
		{InboundId: ib.Id, Email: attached.Email, Enable: true, ExpiryTime: duration},
		{InboundId: ib.Id, Email: detachedRec.Email, Enable: true, ExpiryTime: duration},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}

	// Alone in a zero-byte batch: must stay negative.
	if _, _, err := svc.AddXrayTrafficBatch("batch-detached-only", nil, []*xray.ClientTraffic{
		{Email: detachedRec.Email},
	}); err != nil {
		t.Fatalf("AddXrayTrafficBatch(detached only): %v", err)
	}
	if got := readTraffic(t, db, detachedRec.Email).ExpiryTime; got != duration {
		t.Fatalf("detached client_traffics expiry = %d, want untouched %d", got, duration)
	}

	// Mixed with an attached activating client: attached converts, detached stays negative.
	if _, _, err := svc.AddXrayTrafficBatch("batch-detached-mixed", nil, []*xray.ClientTraffic{
		{Email: detachedRec.Email},
		{Email: attached.Email},
	}); err != nil {
		t.Fatalf("AddXrayTrafficBatch(mixed): %v", err)
	}
	if got := readTraffic(t, db, attached.Email).ExpiryTime; got <= 0 {
		t.Fatalf("attached client expiry = %d, want > 0", got)
	}
	if got := readTraffic(t, db, detachedRec.Email).ExpiryTime; got != duration {
		t.Fatalf("detached client_traffics expiry in mixed batch = %d, want untouched %d", got, duration)
	}
	var reloaded model.ClientRecord
	if err := db.Where("email = ?", detachedRec.Email).First(&reloaded).Error; err != nil {
		t.Fatal(err)
	}
	if reloaded.ExpiryTime != duration {
		t.Fatalf("detached clients.expiry_time = %d, want untouched %d", reloaded.ExpiryTime, duration)
	}
}

// Re-arming delayed start via a scoped inbound edit can leave an older positive
// expiry on a sibling inbound; activation must replace it with the new deadline.
func TestAdjustTrafficsReplacesStalePositiveExpiryOnSiblingInbound(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	const duration = int64(-86400000)
	stalePast := time.Now().Add(-24 * time.Hour).UnixMilli()
	email := "rearmed-mtproto@x"

	c1 := model.Client{Email: email, ID: uuid.NewString(), Enable: true, ExpiryTime: duration}
	c2 := model.Client{Email: email, ID: c1.ID, Enable: true, ExpiryTime: stalePast}
	ib1 := mkInbound(t, 46161, model.VLESS, clientsSettings(t, []model.Client{c1}))
	ib2 := mkInbound(t, 46162, model.VLESS, clientsSettings(t, []model.Client{c2}))
	if err := svc.clientService.SyncInbound(db, ib1.Id, []model.Client{c1}); err != nil {
		t.Fatal(err)
	}
	if err := svc.clientService.SyncInbound(db, ib2.Id, []model.Client{c2}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib1.Id, Email: email, Enable: true, ExpiryTime: duration}).Error; err != nil {
		t.Fatal(err)
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return svc.addClientTraffic(tx, []*xray.ClientTraffic{{Email: email, Up: 10, Down: 20}})
	}); err != nil {
		t.Fatalf("addClientTraffic: %v", err)
	}
	deadline := readTraffic(t, db, email).ExpiryTime
	if deadline <= time.Now().UnixMilli() {
		t.Fatalf("activated deadline = %d, want future", deadline)
	}
	for _, id := range []int{ib1.Id, ib2.Id} {
		if c, ok := settingsClient(t, id, email); !ok || c.ExpiryTime != deadline {
			t.Errorf("inbound %d settings expiry = %d (ok=%v), want %d", id, c.ExpiryTime, ok, deadline)
		}
	}
	var rec model.ClientRecord
	if err := db.Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.ExpiryTime != deadline {
		t.Errorf("clients.expiry_time = %d, want %d", rec.ExpiryTime, deadline)
	}
}

func TestAdjustTrafficsConcurrentActivationKeepsWinningDeadline(t *testing.T) {
	testAdjustTrafficsConcurrentActivationKeepsWinningDeadline(t, initTrafficTestDB(t))
}

func TestAdjustTrafficsConcurrentActivationKeepsWinningDeadlinePostgres(t *testing.T) {
	testAdjustTrafficsConcurrentActivationKeepsWinningDeadline(t, durablePostgresDB(t))
}

// When another writer wins the negative-to-positive transition first, adjustTraffics must
// project that winning deadline instead of overwriting it with its own losing candidate.
func testAdjustTrafficsConcurrentActivationKeepsWinningDeadline(t *testing.T, db *gorm.DB) {
	t.Helper()
	svc := &InboundService{}
	tag := fmt.Sprintf("race-act-%d", time.Now().UnixNano())
	email := tag + "@x"
	const duration = int64(-86400000)
	winningDeadline := time.Now().Add(48 * time.Hour).UnixMilli()

	client := model.Client{Email: email, ID: uuid.NewString(), Enable: true, ExpiryTime: duration}
	ib := &model.Inbound{
		UserId: 1, Tag: tag, Enable: true, Port: 46201, Protocol: model.VLESS,
		Settings: clientsSettings(t, []model.Client{client}),
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.clientService.SyncInbound(db, ib.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: email, Enable: true, ExpiryTime: duration}).Error; err != nil {
		t.Fatal(err)
	}

	// Simulate a winning concurrent writer committing before our conditional UPDATE runs.
	const cb = "test:simulate_concurrent_first_use_winner"
	var injected atomic.Bool
	if err := db.Callback().Raw().Before("gorm:raw").Register(cb, func(tx *gorm.DB) {
		if tx.Statement == nil || injected.Load() {
			return
		}
		sqlLower := strings.ToLower(tx.Statement.SQL.String())
		if strings.Contains(sqlLower, "update client_traffics set expiry_time") && injected.CompareAndSwap(false, true) {
			sameTx := tx.Session(&gorm.Session{NewDB: true})
			_ = sameTx.Exec(`UPDATE client_traffics SET expiry_time = ? WHERE email = ?`, winningDeadline, email).Error
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Raw().Remove(cb) })

	if err := db.Transaction(func(tx *gorm.DB) error {
		return svc.addClientTraffic(tx, []*xray.ClientTraffic{{Email: email, Up: 10, Down: 20}})
	}); err != nil {
		t.Fatalf("addClientTraffic: %v", err)
	}
	if !injected.Load() {
		t.Fatal("test hook did not intercept conditional expiry UPDATE")
	}

	if got := readTraffic(t, db, email).ExpiryTime; got != winningDeadline {
		t.Fatalf("client_traffics expiry = %d, want winning %d", got, winningDeadline)
	}
	var rec model.ClientRecord
	if err := db.Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.ExpiryTime != winningDeadline {
		t.Fatalf("clients expiry = %d, want winning %d", rec.ExpiryTime, winningDeadline)
	}
	if c, ok := settingsClient(t, ib.Id, email); !ok || c.ExpiryTime != winningDeadline {
		t.Fatalf("settings expiry = %d (ok=%v), want winning %d", c.ExpiryTime, ok, winningDeadline)
	}
}

// A failed inbound settings write mid-activation must roll back the whole transaction cleanly.
func TestAdjustTrafficsInboundWriteFailureRollsBackAtomically(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	const duration = int64(-86400000)
	client := model.Client{Email: "rollback-act@x", ID: uuid.NewString(), Enable: true, ExpiryTime: duration}
	ib1 := mkInbound(t, 46301, model.VLESS, clientsSettings(t, []model.Client{client}))
	ib2 := mkInbound(t, 46302, model.VLESS, clientsSettings(t, []model.Client{client}))
	for _, ib := range []*model.Inbound{ib1, ib2} {
		if err := svc.clientService.SyncInbound(db, ib.Id, []model.Client{client}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib1.Id, Email: client.Email, Enable: true, ExpiryTime: duration}).Error; err != nil {
		t.Fatal(err)
	}

	const failCB = "test:fail_second_inbound_activation_update"
	var inboundWriteNum atomic.Int64
	if err := db.Callback().Update().Before("gorm:update").Register(failCB, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "inbounds" {
			return
		}
		if inboundWriteNum.Add(1) == 2 {
			_ = tx.AddError(errors.New("injected second inbound update failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(failCB) })

	if _, _, err := svc.AddXrayTrafficBatch("batch-rollback-ib2", nil, []*xray.ClientTraffic{
		{Email: client.Email, Up: 77, Down: 88},
	}); err == nil {
		t.Fatal("expected error from injected second inbound write failure")
	}
	_ = db.Callback().Update().Remove(failCB)

	var receipt model.XrayTrafficReceipt
	if err := db.Where("id = ?", 1).First(&receipt).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("receipt leaked across rollback: %+v (%v)", receipt, err)
	}
	ct := readTraffic(t, db, client.Email)
	if ct.ExpiryTime != duration || ct.Up != 0 || ct.Down != 0 {
		t.Fatalf("client_traffics leaked across rollback: exp=%d up=%d down=%d", ct.ExpiryTime, ct.Up, ct.Down)
	}
	var rec model.ClientRecord
	if err := db.Where("email = ?", client.Email).First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.ExpiryTime != duration {
		t.Fatalf("clients expiry leaked across rollback: %d", rec.ExpiryTime)
	}
	for _, id := range []int{ib1.Id, ib2.Id} {
		if c, ok := settingsClient(t, id, client.Email); !ok || c.ExpiryTime != duration {
			t.Fatalf("inbound %d settings expiry leaked across rollback: %d (ok=%v)", id, c.ExpiryTime, ok)
		}
	}

	if _, _, err := svc.AddXrayTrafficBatch("batch-rollback-ib2", nil, []*xray.ClientTraffic{
		{Email: client.Email, Up: 77, Down: 88},
	}); err != nil {
		t.Fatalf("retry after clearing failure: %v", err)
	}
	ct = readTraffic(t, db, client.Email)
	if ct.ExpiryTime <= 0 || ct.Up != 77 || ct.Down != 88 {
		t.Fatalf("post-retry client_traffics = exp:%d up:%d down:%d", ct.ExpiryTime, ct.Up, ct.Down)
	}
	for _, id := range []int{ib1.Id, ib2.Id} {
		if c, ok := settingsClient(t, id, client.Email); !ok || c.ExpiryTime != ct.ExpiryTime {
			t.Fatalf("post-retry inbound %d settings expiry = %d (ok=%v), want %d", id, c.ExpiryTime, ok, ct.ExpiryTime)
		}
	}
}

// Fallback settings patching must preserve unknown fields, exact 64-bit ints, and bystanders.
func TestAdjustTrafficsFallbackSettingsPatchPreservesUnknownAndBystanders(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	const duration = int64(-120500)
	const exactBigInt = int64(9007199254740993)

	// Duplicate top-level key forces parseFastSettingsIndex to fall back to splitSettingsClients.
	bystanderRaw := fmt.Sprintf(`{"id":"55555555-5555-4555-8555-000000000005","email":"fallback-b@x","enable":false,"expiryTime":1800000000000,"tgId":%d,"keep":"yes"}`, exactBigInt)
	actRaw := fmt.Sprintf(`{"id":"66666666-6666-4666-8666-000000000006","email":"fallback-a@x","enable":true,"expiryTime":%d,"tgId":%d,"unknownObj":{"a":1}}`, duration, exactBigInt)
	rawSettings := `{"decryption":"none","decryption":"none","clients":[` + actRaw + `,` + bystanderRaw + `]}`

	ib := mkInbound(t, 46401, model.VLESS, rawSettings)
	cs, err := svc.GetClients(ib)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.clientService.SyncInbound(db, ib.Id, cs); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: "fallback-a@x", Enable: true, ExpiryTime: duration}).Error; err != nil {
		t.Fatal(err)
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return svc.addClientTraffic(tx, []*xray.ClientTraffic{{Email: "fallback-a@x", Up: 1, Down: 2}})
	}); err != nil {
		t.Fatalf("addClientTraffic: %v", err)
	}

	var stored model.Inbound
	if err := db.First(&stored, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored.Settings, bystanderRaw) {
		t.Fatalf("fallback path altered bystander entry in settings: %s", stored.Settings)
	}
	if !strings.Contains(stored.Settings, `"unknownObj":{"a":1}`) || !strings.Contains(stored.Settings, fmt.Sprintf(`"tgId":%d`, exactBigInt)) {
		t.Fatalf("fallback path lost unknown field or exact int64: %s", stored.Settings)
	}
	if c, ok := settingsClient(t, ib.Id, "fallback-a@x"); !ok || c.ExpiryTime <= 0 {
		t.Fatalf("fallback path did not convert expiryTime: %+v (ok=%v)", c, ok)
	}
}

func TestAutoRenewClientsScopedBystanderIsolation(t *testing.T) {
	testAutoRenewClientsScopedBystanderIsolation(t, initTrafficTestDB(t))
}

func TestAutoRenewClientsScopedBystanderIsolationPostgres(t *testing.T) {
	testAutoRenewClientsScopedBystanderIsolation(t, durablePostgresDB(t))
}

// Auto-renewal must scope settings and clients writes strictly to renewed emails,
// leaving divergent bystanders untouched (#7802).
func testAutoRenewClientsScopedBystanderIsolation(t *testing.T, db *gorm.DB) {
	t.Helper()
	svc := &InboundService{}
	tag := fmt.Sprintf("scoped-renew-%d", time.Now().UnixNano())
	past := time.Now().Add(-48 * time.Hour).UnixMilli()
	const exactBigInt = int64(9007199254740993)

	renewEmail := tag + "-renew@x"
	opDisabledEmail := tag + "-opoff@x"
	bystanderEmail := tag + "-bystander@x"

	node := model.Node{Name: tag + "-n1", Address: "127.0.0.1", Port: 2096, Enable: true}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}

	renewRaw := fmt.Sprintf(`{"id":"77777777-7777-4777-8777-000000000007","email":%q,"enable":false,"expiryTime":%d,"reset":30,"tgId":%d,"customTag":"keep"}`, renewEmail, past, exactBigInt)
	opOffRaw := fmt.Sprintf(`{"id":"88888888-8888-4888-8888-000000000008","email":%q,"enable":false,"expiryTime":%d,"reset":30}`, opDisabledEmail, past)
	bystanderLocalRaw := fmt.Sprintf(`{"id":"99999999-9999-4999-8999-000000000009","email":%q,"enable":true,"expiryTime":1800000000000,"tgId":%d}`, bystanderEmail, exactBigInt)
	bystanderRemoteRaw := fmt.Sprintf(`{"id":"99999999-9999-4999-8999-000000000009","email":%q,"enable":false,"expiryTime":1700000000000,"tgId":%d}`, bystanderEmail, exactBigInt)

	createLinked := func(ibTag string, port int, nodeID *int, settings string) *model.Inbound {
		t.Helper()
		ib := &model.Inbound{
			UserId: 1, Tag: ibTag, Enable: true, Port: port, Protocol: model.VLESS,
			NodeID: nodeID, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`,
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		cs, err := svc.GetClients(ib)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.clientService.SyncInbound(db, ib.Id, cs); err != nil {
			t.Fatal(err)
		}
		return ib
	}

	ibLocal := createLinked(tag+"-local", 46501, nil, `{"clients":[`+renewRaw+`,`+opOffRaw+`,`+bystanderLocalRaw+`],"decryption":"none"}`)
	ibRemote := createLinked(tag+"-remote", 46502, &node.Id, `{"clients":[`+bystanderRemoteRaw+`,`+renewRaw+`],"decryption":"none"}`)

	if err := db.Model(&model.ClientRecord{}).Where("email = ?", bystanderEmail).UpdateColumns(map[string]any{
		"enable": true, "expiry_time": int64(1900000000000), "comment": "keep me", "updated_at": int64(444000),
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Mark opDisabledEmail disabled before expiry so lifecycleDisabledEmails excludes it.
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", opDisabledEmail).UpdateColumns(map[string]any{
		"enable": false, "updated_at": past - 10_000,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", renewEmail).UpdateColumns(map[string]any{
		"enable": false, "updated_at": past + 10_000,
	}).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range []xray.ClientTraffic{
		{InboundId: ibLocal.Id, Email: renewEmail, Enable: false, Up: 100, Down: 200, Reset: 30, ExpiryTime: past},
		{InboundId: ibLocal.Id, Email: opDisabledEmail, Enable: false, Up: 50, Down: 60, Reset: 30, ExpiryTime: past},
		{InboundId: ibLocal.Id, Email: bystanderEmail, Enable: true, ExpiryTime: 1900000000000},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}

	var beforeBystander model.ClientRecord
	if err := db.Where("email = ?", bystanderEmail).First(&beforeBystander).Error; err != nil {
		t.Fatal(err)
	}

	var bystanderWrite atomic.Bool
	const cb = "test:renew_bystander_guard"
	if err := db.Callback().Update().After("gorm:update").Register(cb, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "clients" {
			return
		}
		for _, v := range tx.Statement.Vars {
			if s, ok := v.(string); ok && s == bystanderEmail {
				bystanderWrite.Store(true)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cb) })

	batch := newTrafficMutationBatch()
	if _, count, err := svc.autoRenewClients(db, batch); err != nil {
		t.Fatalf("autoRenewClients: %v", err)
	} else if count != 2 {
		t.Fatalf("renewed count = %d, want 2", count)
	}
	if bystanderWrite.Load() {
		t.Fatal("autoRenewClients updated bystander row in clients table")
	}

	var afterBystander model.ClientRecord
	if err := db.Where("email = ?", bystanderEmail).First(&afterBystander).Error; err != nil {
		t.Fatal(err)
	}
	if afterBystander.SnapshotRevision != beforeBystander.SnapshotRevision || !afterBystander.Enable ||
		afterBystander.ExpiryTime != beforeBystander.ExpiryTime || afterBystander.Comment != "keep me" {
		t.Fatalf("bystander mutated during renew: %+v vs %+v", afterBystander, beforeBystander)
	}

	var renewRec, opOffRec model.ClientRecord
	if err := db.Where("email = ?", renewEmail).First(&renewRec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("email = ?", opDisabledEmail).First(&opOffRec).Error; err != nil {
		t.Fatal(err)
	}
	if !renewRec.Enable || renewRec.ExpiryTime <= time.Now().UnixMilli() {
		t.Fatalf("renewed client record not restored: enable=%v expiry=%d", renewRec.Enable, renewRec.ExpiryTime)
	}
	if opOffRec.Enable || opOffRec.ExpiryTime <= time.Now().UnixMilli() {
		t.Fatalf("operator-disabled client record wrong: enable=%v expiry=%d", opOffRec.Enable, opOffRec.ExpiryTime)
	}

	// Verify local/remote settings kept bystander bytes verbatim.
	var gotLocal, gotRemote model.Inbound
	if err := db.First(&gotLocal, ibLocal.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&gotRemote, ibRemote.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotLocal.Settings, bystanderLocalRaw) || !strings.Contains(gotLocal.Settings, `"customTag":"keep"`) {
		t.Fatalf("local settings altered bystander or unknown field: %s", gotLocal.Settings)
	}
	if !strings.Contains(gotRemote.Settings, bystanderRemoteRaw) {
		t.Fatalf("remote settings altered bystander: %s", gotRemote.Settings)
	}
	if _, dirty := batch.nodeIDs[node.Id]; !dirty {
		t.Errorf("remote node %d not marked dirty for restored renewed client", node.Id)
	}
	if len(batch.localPlans) != 1 || batch.localPlans[0].inbound.Id != ibLocal.Id {
		t.Errorf("localPlans = %d (want 1 for local inbound)", len(batch.localPlans))
	}
}

// Auto-renewal must renew clients attached to move-reserved inbounds rather than
// skipping them and letting disableInvalidClients cut them off in the same tick.
func TestAutoRenewClientsRenewsWithReservedInbounds(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	past := time.Now().Add(-48 * time.Hour).UnixMilli()

	destNode := model.Node{Name: "renew-move-dest", Address: "127.0.0.1", Port: 2097, Enable: true}
	if err := db.Create(&destNode).Error; err != nil {
		t.Fatal(err)
	}
	onlyReserved := model.Client{Email: "only-reserved@x", ID: uuid.NewString(), Enable: true, ExpiryTime: past, Reset: 30}
	shared := model.Client{Email: "shared-reserved@x", ID: uuid.NewString(), Enable: false, ExpiryTime: past, Reset: 30}

	ibReserved := mkInbound(t, 46601, model.VLESS, clientsSettings(t, []model.Client{onlyReserved, shared}))
	ibUnreserved := mkInbound(t, 46602, model.VLESS, clientsSettings(t, []model.Client{shared}))
	if err := svc.clientService.SyncInbound(db, ibReserved.Id, []model.Client{onlyReserved, shared}); err != nil {
		t.Fatal(err)
	}
	if err := svc.clientService.SyncInbound(db, ibUnreserved.Id, []model.Client{shared}); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", shared.Email).UpdateColumns(map[string]any{
		"enable": false, "updated_at": past + 10_000,
	}).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range []xray.ClientTraffic{
		{InboundId: ibReserved.Id, Email: onlyReserved.Email, Enable: true, Up: 10, Down: 20, Reset: 30, ExpiryTime: past},
		{InboundId: ibReserved.Id, Email: shared.Email, Enable: false, Up: 10, Down: 20, Reset: 30, ExpiryTime: past},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: ibReserved.Id, DestinationNodeID: destNode.Id,
		SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}); err != nil {
		t.Fatal(err)
	}

	if _, disabled, _, renewed, err := svc.maintainTrafficLockedContext(t.Context()); err != nil {
		t.Fatalf("maintainTrafficLockedContext: %v", err)
	} else if disabled || len(renewed) != 2 {
		t.Fatalf("disabled=%v renewed=%v, want false and 2 renewed clients", disabled, renewed)
	}
	now := time.Now().UnixMilli()
	for _, email := range []string{onlyReserved.Email, shared.Email} {
		ct := readTraffic(t, db, email)
		if !ct.Enable || ct.ExpiryTime <= now {
			t.Errorf("%s traffic not renewed: enable=%v expiry=%d", email, ct.Enable, ct.ExpiryTime)
		}
		if c, ok := settingsClient(t, ibReserved.Id, email); !ok || !c.Enable || c.ExpiryTime != ct.ExpiryTime {
			t.Errorf("%s on reserved inbound = enable:%v expiry:%d (ok=%v), want true/%d", email, c.Enable, c.ExpiryTime, ok, ct.ExpiryTime)
		}
	}
	if c, ok := settingsClient(t, ibUnreserved.Id, shared.Email); !ok || !c.Enable || c.ExpiryTime <= now {
		t.Errorf("%s on unreserved inbound = enable:%v expiry:%d (ok=%v)", shared.Email, c.Enable, c.ExpiryTime, ok)
	}
}

func BenchmarkAdjustTrafficsLinkedInbounds(b *testing.B) {
	setupBulkDB(b)
	db := database.GetDB()
	svc := &InboundService{}

	const (
		inboundCount   = 10
		clientsPerIB   = 1000
		firstUseWindow = int64(-2592000000)
	)
	baseClients := make([]model.Client, clientsPerIB)
	baseClients[0] = model.Client{
		ID: "00000000-0000-4000-8000-000000000000", Email: "bench-act@x", Enable: true, ExpiryTime: firstUseWindow,
	}
	for i := 1; i < clientsPerIB; i++ {
		baseClients[i] = model.Client{
			ID:         fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
			Email:      fmt.Sprintf("bench-by-%04d@x", i),
			Enable:     true,
			ExpiryTime: 1800000000000 + int64(i)*1000,
		}
	}

	ibIDs := make([]int, inboundCount)
	origSettings := make([]string, inboundCount)
	for k := range inboundCount {
		copyClients := make([]model.Client, len(baseClients))
		copy(copyClients, baseClients)
		// Divergent bystander copies across inbounds reproduce the real-world write amplification.
		for i := 1; i < len(copyClients); i += 2 {
			copyClients[i].ExpiryTime += int64(k+1) * 1000
			copyClients[i].Enable = (k+i)%2 == 0
		}
		raw := clientsSettings(b, copyClients)
		ib := &model.Inbound{
			UserId: 1, Tag: fmt.Sprintf("bench-ib-%d", k), Enable: true, Port: 47000 + k,
			Protocol: model.VLESS, Settings: raw, StreamSettings: `{"network":"tcp","security":"none"}`,
		}
		if err := db.Create(ib).Error; err != nil {
			b.Fatal(err)
		}
		if err := svc.clientService.SyncInbound(db, ib.Id, copyClients); err != nil {
			b.Fatal(err)
		}
		ibIDs[k] = ib.Id
		origSettings[k] = raw
	}
	if err := db.Create(&xray.ClientTraffic{
		InboundId: ibIDs[0], Email: "bench-act@x", Enable: true, ExpiryTime: firstUseWindow,
	}).Error; err != nil {
		b.Fatal(err)
	}

	traffics := []*xray.ClientTraffic{{Email: "bench-act@x", Up: 64, Down: 128}}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "bench-act@x").UpdateColumn("expiry_time", firstUseWindow).Error; err != nil {
			b.Fatal(err)
		}
		if err := db.Model(&model.ClientRecord{}).Where("email = ?", "bench-act@x").UpdateColumn("expiry_time", firstUseWindow).Error; err != nil {
			b.Fatal(err)
		}
		for k, id := range ibIDs {
			if err := db.Model(&model.Inbound{}).Where("id = ?", id).UpdateColumn("settings", origSettings[k]).Error; err != nil {
				b.Fatal(err)
			}
		}
		b.StartTimer()
		if err := db.Transaction(func(tx *gorm.DB) error {
			return svc.addClientTraffic(tx, traffics)
		}); err != nil {
			b.Fatal(err)
		}
	}
}
