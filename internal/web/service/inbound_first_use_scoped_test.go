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

func TestAdjustTrafficsMovePhaseAndStalePositive(t *testing.T) {
	testAdjustTrafficsMovePhaseAndStalePositive(t, initTrafficTestDB(t))
}

func TestAdjustTrafficsMovePhaseAndStalePositivePostgres(t *testing.T) {
	testAdjustTrafficsMovePhaseAndStalePositive(t, durablePostgresDB(t))
}

// Local first-use activation converges canonical and linked settings (including stale
// positive copies) atomically and lets the capture and stage of a stuck move fail closed.
func testAdjustTrafficsMovePhaseAndStalePositive(t *testing.T, db *gorm.DB) {
	t.Helper()
	useTestRuntimeManager(t)
	svc := &InboundService{}
	tag := fmt.Sprintf("move-phase-%d", time.Now().UnixNano())
	const duration = int64(-2592000000)
	stalePast := time.Now().Add(-24 * time.Hour).UnixMilli()

	destNode := model.Node{Name: tag + "-dest", Address: "127.0.0.1", Port: 2097, Enable: true, Guid: uuid.NewString()}
	if err := db.Create(&destNode).Error; err != nil {
		t.Fatal(err)
	}
	loadSnapshot := func(inboundID int) (inboundMoveSnapshot, string) {
		t.Helper()
		var ib model.Inbound
		if err := db.First(&ib, inboundID).Error; err != nil {
			t.Fatal(err)
		}
		var links []model.ClientInbound
		if err := db.Where("inbound_id = ?", inboundID).Order("client_id").Find(&links).Error; err != nil {
			t.Fatal(err)
		}
		ids := make([]int, len(links))
		for i, l := range links {
			ids[i] = l.ClientId
		}
		var recs []model.ClientRecord
		if err := db.Where("id IN ?", ids).Order("id").Find(&recs).Error; err != nil {
			t.Fatal(err)
		}
		snap := inboundMoveSnapshot{Inbound: ib, Clients: recs, Memberships: links}
		_, digest, err := encodeDisabledMoveSnapshot(&snap)
		if err != nil {
			t.Fatal(err)
		}
		return snap, digest
	}
	repairAt := func(email string) {
		t.Helper()
		var rec model.ClientRecord
		if err := db.Where("email = ?", email).First(&rec).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := (&ClientService{}).RepairClientActivationExpiries(rec.Id - 1); err != nil {
			t.Fatalf("RepairClientActivationExpiries: %v", err)
		}
	}

	// Phase A: reserved inbound + canonical row hold stale positive expiry after scoped edit;
	// activation happens before CaptureSource, which must fail closed with ErrIdentityMismatch.
	emailA := tag + "-a@x"
	uidA := uuid.NewString()
	ibReservedA := &model.Inbound{
		UserId: 1, Tag: tag + "-res-a", Enable: false, Port: 46701, Protocol: model.VLESS,
		Settings:       clientsSettings(t, []model.Client{{ID: uidA, Email: emailA, Enable: true, ExpiryTime: stalePast}}),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	ibActiveA := &model.Inbound{
		UserId: 1, Tag: tag + "-act-a", Enable: true, Port: 46702, Protocol: model.VLESS,
		Settings:       clientsSettings(t, []model.Client{{ID: uidA, Email: emailA, Enable: true, ExpiryTime: duration}}),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	for _, ib := range []*model.Inbound{ibReservedA, ibActiveA} {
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
	}
	// Restore stale positive canonical expiry (simulating scoped edit) while traffic is armed negative.
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", emailA).UpdateColumn("expiry_time", stalePast).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ibActiveA.Id, Email: emailA, Enable: true, ExpiryTime: duration}).Error; err != nil {
		t.Fatal(err)
	}

	_, beforeDigestA := loadSnapshot(ibReservedA.Id)
	jobA, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: ibReservedA.Id, DestinationNodeID: destNode.Id,
		KeepDisabled: true, SnapshotDigest: beforeDigestA,
	})
	if err != nil {
		t.Fatal(err)
	}

	stickInboundMove(t, db, jobA)
	batchA := "batch-" + tag + "-a"
	if _, _, err := svc.AddXrayTrafficBatch(batchA, nil, []*xray.ClientTraffic{{Email: emailA, Up: 10, Down: 20}}); err != nil {
		t.Fatalf("AddXrayTrafficBatch(A): %v", err)
	}
	// Replay duplicate receipt to verify counters and deadline stay exactly once.
	if _, _, err := svc.AddXrayTrafficBatch(batchA, nil, []*xray.ClientTraffic{{Email: emailA, Up: 10, Down: 20}}); err != nil {
		t.Fatalf("duplicate AddXrayTrafficBatch(A): %v", err)
	}
	repairAt(emailA)

	ctA := readTraffic(t, db, emailA)
	deadlineA := ctA.ExpiryTime
	if deadlineA <= time.Now().UnixMilli() || ctA.Up != 10 || ctA.Down != 20 {
		t.Fatalf("A traffic = exp:%d up:%d down:%d, want future and (10,20)", ctA.ExpiryTime, ctA.Up, ctA.Down)
	}

	// CaptureSource must reject the mutated snapshot fail-closed with ErrIdentityMismatch.
	snapAfterA, afterDigestA := loadSnapshot(ibReservedA.Id)
	if afterDigestA == beforeDigestA {
		t.Fatalf("move digest did not change after atomic activation; stale positive copy remained")
	}
	driver := disabledInboundMoveDriver{db: db}
	if _, err := driver.ExecuteMoveStep(t.Context(), jobA, inboundmove.CaptureSource, &snapAfterA); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("CaptureSource err = %v, want ErrIdentityMismatch", err)
	}

	if err := inboundmove.CancelBeforeExecution(t.Context(), db, jobA.OperationID, jobA.Epoch); err != nil {
		t.Fatal(err)
	}
	repairAt(emailA)

	var recA model.ClientRecord
	if err := db.Where("email = ?", emailA).First(&recA).Error; err != nil {
		t.Fatal(err)
	}
	if recA.ExpiryTime != deadlineA {
		t.Errorf("A canonical clients.expiry_time = %d, want winning %d", recA.ExpiryTime, deadlineA)
	}
	for _, id := range []int{ibReservedA.Id, ibActiveA.Id} {
		if c, ok := settingsClient(t, id, emailA); !ok || c.ExpiryTime != deadlineA {
			t.Errorf("A inbound %d settings expiry = %d (ok=%v), want winning %d", id, c.ExpiryTime, ok, deadlineA)
		}
	}

	// Genuine newer renewal/reset after release must never be overwritten by repair or polls.
	newerDeadline := deadlineA + 7*24*time.Hour.Milliseconds()
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", emailA).UpdateColumn("expiry_time", newerDeadline).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", emailA).UpdateColumn("expiry_time", newerDeadline).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{ibReservedA.Id, ibActiveA.Id} {
		var ib model.Inbound
		if err := db.First(&ib, id).Error; err != nil {
			t.Fatal(err)
		}
		res, err := patchSettingsClientsByEmail(id, ib.Settings, []string{emailA}, func(_ string, fields map[string]json.RawMessage) (bool, error) {
			fields["expiryTime"] = json.RawMessage(fmt.Sprint(newerDeadline))
			return true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", id).Update("settings", res.settings).Error; err != nil {
			t.Fatal(err)
		}
	}
	repairAt(emailA)
	if _, _, err := svc.AddXrayTrafficBatch("batch-"+tag+"-a2", nil, []*xray.ClientTraffic{{Email: emailA, Up: 5, Down: 5}}); err != nil {
		t.Fatalf("post-renewal AddXrayTrafficBatch: %v", err)
	}
	if got := readTraffic(t, db, emailA).ExpiryTime; got != newerDeadline {
		t.Errorf("newer renewal traffic expiry overwritten: got %d, want %d", got, newerDeadline)
	}
	if err := db.Where("email = ?", emailA).First(&recA).Error; err != nil || recA.ExpiryTime != newerDeadline {
		t.Errorf("newer renewal canonical expiry overwritten: got %d (%v), want %d", recA.ExpiryTime, err, newerDeadline)
	}
	for _, id := range []int{ibReservedA.Id, ibActiveA.Id} {
		if c, ok := settingsClient(t, id, emailA); !ok || c.ExpiryTime != newerDeadline {
			t.Errorf("newer renewal inbound %d expiry overwritten: got %d (ok=%v), want %d", id, c.ExpiryTime, ok, newerDeadline)
		}
	}

	// Phase B: activation occurring AFTER CaptureSource must cause StageDestination to fail closed.
	emailB := tag + "-b@x"
	uidB := uuid.NewString()
	ibReservedB := &model.Inbound{
		UserId: 1, Tag: tag + "-res-b", Enable: false, Port: 46703, Protocol: model.VLESS,
		Settings:       clientsSettings(t, []model.Client{{ID: uidB, Email: emailB, Enable: true, ExpiryTime: duration}}),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	ibActiveB := &model.Inbound{
		UserId: 1, Tag: tag + "-act-b", Enable: true, Port: 46704, Protocol: model.VLESS,
		Settings:       clientsSettings(t, []model.Client{{ID: uidB, Email: emailB, Enable: true, ExpiryTime: duration}}),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	for _, ib := range []*model.Inbound{ibReservedB, ibActiveB} {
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
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ibActiveB.Id, Email: emailB, Enable: true, ExpiryTime: duration}).Error; err != nil {
		t.Fatal(err)
	}
	snapBeforeB, digestB := loadSnapshot(ibReservedB.Id)
	jobB, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: ibReservedB.Id, DestinationNodeID: destNode.Id,
		KeepDisabled: true, SnapshotDigest: digestB,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Verify CaptureSource accepts the unmodified snapshot before activation.
	if _, err := driver.ExecuteMoveStep(t.Context(), jobB, inboundmove.CaptureSource, &snapBeforeB); err != nil {
		t.Fatalf("CaptureSource before activation: %v", err)
	}
	stickInboundMove(t, db, jobB)
	if _, _, err := svc.AddXrayTrafficBatch("batch-"+tag+"-b", nil, []*xray.ClientTraffic{{Email: emailB, Up: 15, Down: 25}}); err != nil {
		t.Fatalf("AddXrayTrafficBatch(B): %v", err)
	}
	snapAfterB, _ := loadSnapshot(ibReservedB.Id)
	if _, err := driver.ExecuteMoveStep(t.Context(), jobB, inboundmove.StageDestination, &snapAfterB); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("StageDestination after post-capture activation err = %v, want ErrIdentityMismatch", err)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, jobB.OperationID, jobB.Epoch); err != nil {
		t.Fatal(err)
	}
	deadlineB := readTraffic(t, db, emailB).ExpiryTime
	for _, id := range []int{ibReservedB.Id, ibActiveB.Id} {
		if c, ok := settingsClient(t, id, emailB); !ok || c.ExpiryTime != deadlineB {
			t.Errorf("B inbound %d settings expiry = %d (ok=%v), want %d", id, c.ExpiryTime, ok, deadlineB)
		}
	}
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

// parseJSONInt64 and patchSettingsClientsByEmail must reject non-integral/overflowing
// numbers and malformed settings while keeping non-client configs and fallback parity.
func TestPatchSettingsClientsValidationAndInt64(t *testing.T) {
	intCases := []struct {
		raw    string
		want   int64
		wantOK bool
	}{
		{"-604800000", -604800000, true},
		{"0", 0, true},
		{"9007199254740993", 9007199254740993, true},
		{"9223372036854775807", 9223372036854775807, true},
		{"-9223372036854775808", -9223372036854775808, true},
		{"1.7e12", 1700000000000, true},
		{"9007199254740993.0", 9007199254740993, true},
		{"1700000000000.5", 0, false},
		{"1e20", 0, false},
		{"9223372036854775808", 0, false},
		{"-9223372036854775809", 0, false},
		{"null", 0, false},
		{`"123"`, 0, false},
		{"1/2", 0, false},
		{"", 0, false},
	}
	for _, tc := range intCases {
		got, ok := parseJSONInt64(json.RawMessage(tc.raw))
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("parseJSONInt64(%s) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}

	// Legitimately non-client settings return hasClients=false; empty/missing client arrays report hasClients=true, matched=0.
	for _, tc := range []struct {
		raw        string
		hasClients bool
	}{
		{"", false},
		{`{"network":"tcp"}`, false},
		{`{"clients":null}`, false},
		{`{"clients":[]}`, true},
		{`{"clients":[{"email":"other@x"}]}`, true},
	} {
		res, err := patchSettingsClientsByEmail(1, tc.raw, []string{"a@x"}, func(_ string, _ map[string]json.RawMessage) (bool, error) {
			t.Fatalf("callback must not run for %q", tc.raw)
			return false, nil
		})
		if err != nil || res.changed || res.settings != tc.raw || res.hasClients != tc.hasClients || res.matched != 0 {
			t.Errorf("patch(%q) = (%+v, %v), want hasClients=%v matched=0 changed=false err=nil", tc.raw, res, err, tc.hasClients)
		}
	}

	// Malformed JSON or non-array clients must return errMalformedInboundSettings.
	for _, bad := range []string{`{"clients":[`, `{"clients":"not-array"}`, `{"clients":123}`, `not-json`, `null`} {
		if _, err := patchSettingsClientsByEmail(1, bad, []string{"a@x"}, func(_ string, _ map[string]json.RawMessage) (bool, error) {
			return false, nil
		}); !errors.Is(err, errMalformedInboundSettings) {
			t.Errorf("patchSettingsClientsByEmail(%q) err = %v, want errMalformedInboundSettings", bad, err)
		}
	}

	// Callback errors must propagate unwrapped (never misclassified as malformed settings).
	cbErr := errors.New("callback failure")
	if _, err := patchSettingsClientsByEmail(1, `{"clients":[{"email":"a@x"}]}`, []string{"a@x"}, func(_ string, _ map[string]json.RawMessage) (bool, error) {
		return false, cbErr
	}); !errors.Is(err, cbErr) || errors.Is(err, errMalformedInboundSettings) {
		t.Fatalf("callback err = %v, want unwrapped cbErr", err)
	}

	// Fallback path executes callback strictly once per matched entry and preserves semantics.
	calls := 0
	dupTop := `{"decryption":"none","decryption":"none","clients":[{"email":"a@x","expiryTime":-1000,"tgId":9007199254740993,"x":1},{"email":"b@x","y":2}]}`
	res, err := patchSettingsClientsByEmail(1, dupTop, []string{"a@x"}, func(email string, fields map[string]json.RawMessage) (bool, error) {
		calls++
		fields["expiryTime"] = json.RawMessage("1800000000000")
		return true, nil
	})
	if err != nil || !res.changed || !res.hasClients || res.matched != 1 || calls != 1 {
		t.Fatalf("fallback patch = (%+v, calls:%d, err:%v), want changed/hasClients/matched=1/calls=1", res, calls, err)
	}
	if !strings.Contains(res.settings, `"tgId":9007199254740993`) || !strings.Contains(res.settings, `"y":2`) {
		t.Fatalf("fallback patch lost semantic fields: %s", res.settings)
	}
}

func TestAdjustTrafficsMalformedSettingsDegradesSafelyAndPreservesLiveness(t *testing.T) {
	testAdjustTrafficsMalformedSettingsDegradesSafelyAndPreservesLiveness(t, initTrafficTestDB(t))
}

func TestAdjustTrafficsMalformedSettingsDegradesSafelyAndPreservesLivenessPostgres(t *testing.T) {
	testAdjustTrafficsMalformedSettingsDegradesSafelyAndPreservesLiveness(t, durablePostgresDB(t))
}

// Persisted malformed or non-array settings on one linked inbound must degrade cleanly
// without poisoning the batch receipt or stalling subsequent healthy accounting (#7802).
func testAdjustTrafficsMalformedSettingsDegradesSafelyAndPreservesLiveness(t *testing.T, db *gorm.DB) {
	t.Helper()
	svc := &InboundService{}
	tag := fmt.Sprintf("malformed-live-%d", time.Now().UnixNano())
	const (
		duration     = int64(-86400000)
		badJSONRaw   = `{"clients":[`
		badShapeRaw  = `{"clients":"not-array"}`
		nonClientRaw = `{"network":"tcp"}`
		bystanderExp = int64(1900000000000)
	)
	actEmail := tag + "-act@x"
	healthyEmail := tag + "-healthy@x"
	bystanderEmail := tag + "-by@x"
	actID := uuid.NewString()
	bystanderRaw := fmt.Sprintf(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","email":%q,"enable":false,"expiryTime":1700000000000}`, bystanderEmail)
	actRaw := fmt.Sprintf(`{"id":%q,"email":%q,"enable":true,"expiryTime":%d}`, actID, actEmail, duration)
	healthyRaw := fmt.Sprintf(`{"id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000002","email":%q,"enable":true,"expiryTime":0}`, healthyEmail)

	goodIb := &model.Inbound{
		UserId: 1, Tag: tag + "-good", Enable: true, Port: 46801, Protocol: model.VLESS,
		Settings: `{"clients":[` + actRaw + `,` + bystanderRaw + `,` + healthyRaw + `],"decryption":"none"}`,
	}
	badJSONIb := &model.Inbound{UserId: 1, Tag: tag + "-badjson", Enable: true, Port: 46802, Protocol: model.VLESS, Settings: badJSONRaw}
	badShapeIb := &model.Inbound{UserId: 1, Tag: tag + "-badshape", Enable: true, Port: 46803, Protocol: model.VLESS, Settings: badShapeRaw}
	nonClientIb := &model.Inbound{UserId: 1, Tag: tag + "-nonclient", Enable: true, Port: 46804, Protocol: model.Tunnel, Settings: nonClientRaw}
	for _, ib := range []*model.Inbound{goodIb, badJSONIb, badShapeIb, nonClientIb} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	cs, err := svc.GetClients(goodIb)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.clientService.SyncInbound(db, goodIb.Id, cs); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", bystanderEmail).UpdateColumns(map[string]any{
		"enable": true, "expiry_time": bystanderExp, "comment": "intact",
	}).Error; err != nil {
		t.Fatal(err)
	}
	var actRec, beforeBystander model.ClientRecord
	if err := db.Where("email = ?", actEmail).First(&actRec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("email = ?", bystanderEmail).First(&beforeBystander).Error; err != nil {
		t.Fatal(err)
	}
	for _, ibID := range []int{badJSONIb.Id, badShapeIb.Id, nonClientIb.Id} {
		if err := db.Create(&model.ClientInbound{ClientId: actRec.Id, InboundId: ibID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []xray.ClientTraffic{
		{InboundId: goodIb.Id, Email: actEmail, Enable: true, ExpiryTime: duration},
		{InboundId: goodIb.Id, Email: healthyEmail, Enable: true},
		{InboundId: goodIb.Id, Email: bystanderEmail, Enable: true, ExpiryTime: bystanderExp},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}

	var bystanderWrite atomic.Bool
	const cb = "test:malformed_bystander_guard"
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

	// Batch 1: mixed activating client (with malformed linked inbounds) + healthy client.
	batch1 := "batch-" + tag + "-1"
	if _, _, err := svc.AddXrayTrafficBatch(batch1, nil, []*xray.ClientTraffic{
		{Email: actEmail, Up: 10, Down: 20},
		{Email: healthyEmail, Up: 50, Down: 75},
	}); err != nil {
		t.Fatalf("AddXrayTrafficBatch(1) poisoned by malformed settings: %v", err)
	}
	// Duplicate receipt replay must be idempotent.
	if _, _, err := svc.AddXrayTrafficBatch(batch1, nil, []*xray.ClientTraffic{
		{Email: actEmail, Up: 10, Down: 20},
		{Email: healthyEmail, Up: 50, Down: 75},
	}); err != nil {
		t.Fatalf("duplicate AddXrayTrafficBatch(1): %v", err)
	}
	// Batch 2: subsequent healthy sample must progress cleanly.
	if _, _, err := svc.AddXrayTrafficBatch("batch-"+tag+"-2", nil, []*xray.ClientTraffic{
		{Email: actEmail, Up: 5, Down: 10},
		{Email: healthyEmail, Up: 30, Down: 40},
	}); err != nil {
		t.Fatalf("AddXrayTrafficBatch(2): %v", err)
	}

	if bystanderWrite.Load() {
		t.Fatal("bystander clients row was updated during degraded activation")
	}
	var afterBystander model.ClientRecord
	if err := db.Where("email = ?", bystanderEmail).First(&afterBystander).Error; err != nil {
		t.Fatal(err)
	}
	if afterBystander.SnapshotRevision != beforeBystander.SnapshotRevision || !afterBystander.Enable || afterBystander.ExpiryTime != bystanderExp {
		t.Fatalf("bystander mutated: %+v vs %+v", afterBystander, beforeBystander)
	}

	actTraffic := readTraffic(t, db, actEmail)
	deadline := actTraffic.ExpiryTime
	if deadline <= time.Now().UnixMilli() || actTraffic.Up != 15 || actTraffic.Down != 30 {
		t.Fatalf("activated traffic = exp:%d up:%d down:%d, want future and (15,30)", actTraffic.ExpiryTime, actTraffic.Up, actTraffic.Down)
	}
	healthyTraffic := readTraffic(t, db, healthyEmail)
	if healthyTraffic.Up != 80 || healthyTraffic.Down != 115 {
		t.Fatalf("healthy traffic = (%d,%d), want (80,115)", healthyTraffic.Up, healthyTraffic.Down)
	}
	if err := db.Where("email = ?", actEmail).First(&actRec).Error; err != nil || actRec.ExpiryTime != deadline {
		t.Fatalf("canonical clients.expiry_time = %d (%v), want %d", actRec.ExpiryTime, err, deadline)
	}
	if c, ok := settingsClient(t, goodIb.Id, actEmail); !ok || c.ExpiryTime != deadline {
		t.Fatalf("valid sibling settings expiry = %d (ok=%v), want %d", c.ExpiryTime, ok, deadline)
	}
	// Damaged and non-client inbound bytes must stay untouched.
	for _, want := range []struct {
		id  int
		raw string
	}{{badJSONIb.Id, badJSONRaw}, {badShapeIb.Id, badShapeRaw}, {nonClientIb.Id, nonClientRaw}} {
		var ib model.Inbound
		if err := db.First(&ib, want.id).Error; err != nil {
			t.Fatal(err)
		}
		if ib.Settings != want.raw {
			t.Errorf("inbound %d settings modified: got %q, want %q", want.id, ib.Settings, want.raw)
		}
	}

	// Restoring valid settings with negative expiry and running existing repair converges to deadline.
	restoredSettings := `{"clients":[` + actRaw + `],"decryption":"none"}`
	for _, id := range []int{badJSONIb.Id, badShapeIb.Id} {
		if err := db.Model(&model.Inbound{}).Where("id = ?", id).Update("settings", restoredSettings).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (&ClientService{}).RepairClientActivationExpiries(actRec.Id - 1); err != nil {
		t.Fatalf("RepairClientActivationExpiries: %v", err)
	}
	for _, id := range []int{goodIb.Id, badJSONIb.Id, badShapeIb.Id} {
		if c, ok := settingsClient(t, id, actEmail); !ok || c.ExpiryTime != deadline {
			t.Errorf("post-repair inbound %d expiry = %d (ok=%v), want original %d", id, c.ExpiryTime, ok, deadline)
		}
	}
	// A subsequent tick after repair must not restart the deadline.
	if _, _, err := svc.AddXrayTrafficBatch("batch-"+tag+"-3", nil, []*xray.ClientTraffic{{Email: actEmail, Up: 1, Down: 1}}); err != nil {
		t.Fatalf("AddXrayTrafficBatch(3): %v", err)
	}
	if got := readTraffic(t, db, actEmail).ExpiryTime; got != deadline {
		t.Fatalf("deadline restarted after repair: got %d, want %d", got, deadline)
	}
}

// Activation must pass only each inbound's actually linked activated emails, leaving
// stale unlinked roster copies on another inbound untouched.
func TestAdjustTrafficsScopesProjectionToPerInboundLinks(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	const duration = int64(-86400000)
	clientA := model.Client{ID: uuid.NewString(), Email: "disjoint-a@x", Enable: true, ExpiryTime: duration}
	clientB := model.Client{ID: uuid.NewString(), Email: "disjoint-b@x", Enable: true, ExpiryTime: duration}
	staleUnlinkedA := model.Client{ID: clientA.ID, Email: clientA.Email, Enable: true, ExpiryTime: duration}

	ib1 := mkInbound(t, 46901, model.VLESS, clientsSettings(t, []model.Client{clientA}))
	ib2 := mkInbound(t, 46902, model.VLESS, clientsSettings(t, []model.Client{clientB, staleUnlinkedA}))
	// Link ONLY A->ib1 and B->ib2 (ib2 holds a stale unlinked copy of A in its JSON).
	if err := svc.clientService.SyncInbound(db, ib1.Id, []model.Client{clientA}); err != nil {
		t.Fatal(err)
	}
	if err := svc.clientService.SyncInbound(db, ib2.Id, []model.Client{clientB}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []xray.ClientTraffic{
		{InboundId: ib1.Id, Email: clientA.Email, Enable: true, ExpiryTime: duration},
		{InboundId: ib2.Id, Email: clientB.Email, Enable: true, ExpiryTime: duration},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return svc.addClientTraffic(tx, []*xray.ClientTraffic{
			{Email: clientA.Email, Up: 10, Down: 20},
			{Email: clientB.Email, Up: 30, Down: 40},
		})
	}); err != nil {
		t.Fatalf("addClientTraffic: %v", err)
	}

	deadA := readTraffic(t, db, clientA.Email).ExpiryTime
	deadB := readTraffic(t, db, clientB.Email).ExpiryTime
	if c, ok := settingsClient(t, ib1.Id, clientA.Email); !ok || c.ExpiryTime != deadA {
		t.Errorf("ib1 linked A expiry = %d (ok=%v), want %d", c.ExpiryTime, ok, deadA)
	}
	if c, ok := settingsClient(t, ib2.Id, clientB.Email); !ok || c.ExpiryTime != deadB {
		t.Errorf("ib2 linked B expiry = %d (ok=%v), want %d", c.ExpiryTime, ok, deadB)
	}
	if c, ok := settingsClient(t, ib2.Id, clientA.Email); !ok || c.ExpiryTime != duration {
		t.Errorf("ib2 stale unlinked A expiry = %d (ok=%v), want untouched %d", c.ExpiryTime, ok, duration)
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
