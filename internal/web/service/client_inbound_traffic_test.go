package service

import (
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestClientInboundTrafficKeepsHistoryAndCountsEachReceiptOnce(t *testing.T) {
	db := initTrafficTestDB(t)
	resetTrafficWriterForTest(t)
	const mib = 1 << 20
	client := model.ClientRecord{Email: "shared@example.com"}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	first := model.Inbound{Tag: "first", Remark: "First", Protocol: model.VLESS, Port: 10001}
	second := model.Inbound{Tag: "second", Remark: "Second", Protocol: model.VLESS, Port: 10002}
	for _, inbound := range []*model.Inbound{&first, &second} {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
			t.Fatal(err)
		}
	}
	stat := xray.ClientTraffic{Email: client.Email, InboundId: first.Id, Enable: true, Up: 900 * mib}
	if err := db.Create(&stat).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	rows, err := svc.ClientInboundTraffic(client.Id)
	if err != nil || len(rows) != 2 || rows[0].StartedAt != 0 || rows[1].StartedAt != 0 {
		t.Fatalf("existing attachments must start unmeasured, got %+v: %v", rows, err)
	}
	for range 2 {
		_, _, err = svc.AddXrayTrafficBatch("same-sample", nil, []*xray.ClientTraffic{
			{Email: client.Email, TrafficInboundID: first.Id, Up: 30 * mib},
			{Email: client.Email, TrafficInboundID: second.Id, Down: 50 * mib},
			{Email: client.Email, TrafficInboundID: first.Id, Down: 70 * mib},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err = svc.ClientInboundTraffic(client.Id)
	if err != nil || len(rows) != 2 {
		t.Fatalf("read breakdown: %+v: %v", rows, err)
	}
	if rows[0].Up+rows[0].Down != 100*mib || rows[1].Up+rows[1].Down != 50*mib || rows[0].StartedAt == 0 {
		t.Fatalf("unexpected measured breakdown: %+v", rows)
	}
	if err := db.First(&stat, stat.Id).Error; err != nil || stat.Up+stat.Down != 1050*mib {
		t.Fatalf("unexpected shared counter: %+v: %v", stat, err)
	}
	if err := db.Delete(&model.ClientInbound{}, "client_id = ? AND inbound_id = ?", client.Id, first.Id).Error; err != nil {
		t.Fatal(err)
	}
	rows, err = svc.ClientInboundTraffic(client.Id)
	if err != nil || len(rows) != 2 || rows[0].Attachment != "detached" || rows[0].Up+rows[0].Down != 100*mib {
		t.Fatalf("traffic of detached inbound must remain visible: %+v: %v", rows, err)
	}
	if err := svc.UpdateClientTrafficByEmail(client.Email, 44, 5); err != nil {
		t.Fatal(err)
	}
	rows, err = svc.ClientInboundTraffic(client.Id)
	if err != nil || len(rows) != 2 || rows[0].Up+rows[0].Down != 100*mib || rows[1].Down != 50*mib {
		t.Fatalf("manual adjustment overwrote measured bytes: %+v: %v", rows, err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return svc.deleteInboundRow(tx, first.Id) }); err != nil {
		t.Fatal(err)
	}
	rows, err = svc.ClientInboundTraffic(client.Id)
	if err != nil || len(rows) != 2 || rows[0].Attachment != "deleted" || rows[0].InboundName != "First" {
		t.Fatalf("deleted inbound must keep its measured row and name: %+v: %v", rows, err)
	}
	if _, err := (&ClientService{}).BulkResetTraffic(svc, []string{client.Email}); err != nil {
		t.Fatal(err)
	}
	rows, err = svc.ClientInboundTraffic(client.Id)
	if err != nil || len(rows) != 1 || rows[0].InboundID != second.Id || rows[0].Down != 0 || rows[0].StartedAt == 0 {
		t.Fatalf("client reset must retain only the active pair at a confirmed zero: %+v: %v", rows, err)
	}
	var deleted int64
	if err := db.Model(&model.ClientInboundTraffic{}).Where("inbound_id = ?", first.Id).Count(&deleted).Error; err != nil || deleted != 0 {
		t.Fatalf("reset kept deleted inbound rows: %d: %v", deleted, err)
	}
}

func TestClientInboundTrafficDoesNotFollowReusedClientID(t *testing.T) {
	db := initTrafficTestDB(t)
	resetTrafficWriterForTest(t)
	client := model.ClientRecord{Email: "deleted-usage-client"}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	previous := model.ClientInboundTraffic{ClientID: client.Id, InboundID: 901, Up: 100, StartedAt: 100, Period: 100}
	if err := db.Create(&previous).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	if _, err := (&ClientService{}).Delete(svc, client.Id, true); err != nil {
		t.Fatal(err)
	}
	newClient := model.ClientRecord{Id: client.Id, Email: "replacement-usage-client"}
	if err := db.Create(&newClient).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClientInboundTrafficByIdentity(t.Context(), client.Id, client.Email); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("reused ID matched the deleted identity: %v", err)
	}
	rows, err := svc.ClientInboundTrafficByIdentity(t.Context(), newClient.Id, newClient.Email)
	if err != nil || len(rows) != 0 {
		t.Fatalf("replacement client inherited the deleted client's breakdown: %+v: %v", rows, err)
	}
}

func TestNodeInboundUsageDiscardsStaleSamplesAcrossReset(t *testing.T) {
	var row model.ClientInboundTraffic
	baseline := runtime.NodeClientInboundTraffic{Period: 11, Up: 900, LifetimeUp: 900}
	if !applyRemoteInboundUsage(&row, baseline, 100, "epoch", false, false) || row.Up != 0 || row.StartedAt != 100 {
		t.Fatalf("first remote observation did not establish a baseline: %+v", row)
	}
	next := runtime.NodeClientInboundTraffic{Period: 11, Up: 1000, LifetimeUp: 1000}
	for range 2 {
		if !applyRemoteInboundUsage(&row, next, 200, "epoch", true, false) || row.Up != 100 || row.StartedAt != 100 {
			t.Fatalf("remote sample was not applied exactly once: %+v", row)
		}
	}
	row.Up, row.StartedAt, row.AwaitingReset = 0, 300, true
	if applyRemoteInboundUsage(&row, next, 400, "epoch", true, false) || !row.AwaitingReset || row.Synchronized != 200 {
		t.Fatalf("old period cleared the pending state: %+v", row)
	}
	newPeriod := runtime.NodeClientInboundTraffic{Period: 12, Up: 50, LifetimeUp: 1250}
	for range 2 {
		if !applyRemoteInboundUsage(&row, newPeriod, 500, "epoch", true, false) || row.Up != 50 || row.AwaitingReset || row.Synchronized != 500 {
			t.Fatalf("new period traffic was not applied exactly once: %+v", row)
		}
	}
	if applyRemoteInboundUsage(&row, next, 600, "epoch", true, false) || row.Up != 50 || row.Synchronized != 500 {
		t.Fatalf("a reordered snapshot rolled back the new period: %+v", row)
	}
}

func TestNodeInboundUsageRebaselinesAfterDatabaseRestore(t *testing.T) {
	row := model.ClientInboundTraffic{
		Up: 100, StartedAt: 100, Period: 100, SourceEpoch: "before", SourcePeriod: 11, SourceUp: 1000, AwaitingReset: true,
	}
	restored := runtime.NodeClientInboundTraffic{Period: 4, LifetimeUp: 40}
	if !applyRemoteInboundUsage(&row, restored, 200, "restored", false, false) || row.Up != 100 || row.AwaitingReset {
		t.Fatalf("restore did not replace the baseline while keeping measured usage: %+v", row)
	}
	restored.LifetimeUp += 25
	for range 2 {
		if !applyRemoteInboundUsage(&row, restored, 201, "restored", true, false) || row.Up != 125 || row.StartedAt != 100 {
			t.Fatalf("traffic after restore did not reach the existing breakdown exactly once: %+v", row)
		}
	}
}

func TestNodeInboundUsageMigratesBaselineWithoutRemoteID(t *testing.T) {
	row := model.ClientInboundTraffic{Up: 100, StartedAt: 100, SourceEpoch: "boot", SourcePeriod: 11, SourceUp: 1000}
	sample := runtime.NodeClientInboundTraffic{InboundID: 901, ClientID: 801, Period: 4, Up: 40, LifetimeUp: 40}
	if !applyRemoteInboundUsage(&row, sample, 200, "boot", true, false) ||
		row.SourceInboundID != 901 || row.SourceClientID != 801 || row.Up != 100 {
		t.Fatalf("legacy row did not establish a baseline without losing measured usage: %+v", row)
	}
	sample.Up, sample.LifetimeUp = 65, 65
	if !applyRemoteInboundUsage(&row, sample, 201, "boot", true, false) || row.Up != 125 {
		t.Fatalf("legacy row did not charge traffic from the next observation: %+v", row)
	}
	sample.ClientID, sample.Up, sample.LifetimeUp = 0, 70, 70
	if !applyRemoteInboundUsage(&row, sample, 202, "boot", true, false) || row.Up != 130 || row.SourceClientID != 801 {
		t.Fatalf("legacy snapshot lost the last known identity or new traffic: %+v", row)
	}
}

func TestNodeSnapshotPreservesSharedUsageWhenBreakdownFails(t *testing.T) {
	db := initTrafficTestDB(t)
	resetTrafficWriterForTest(t)
	const email = "node-shared@example.com"
	const tag = "remote-traffic"
	const nodeID = 1
	remoteInboundID := 901
	remoteClientID := 805
	createNodeInboundWithClient(t, db, nodeID, tag, 10001, email)
	var inbound model.Inbound
	if err := db.Where("tag = ?", tag).Take(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	record, err := (&ClientService{}).GetRecordByEmail(db, email)
	if err != nil {
		t.Fatal(err)
	}
	client := xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true, Up: 900}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	fetchedAt := time.Now().UnixNano()
	sync := func(raw, bytes int64, period int64, epoch string) {
		t.Helper()
		snap := &runtime.TrafficSnapshot{
			StructuralRevision: "test-node-structure", FetchedAt: fetchedAt, InboundTrafficEpoch: epoch,
			Inbounds: []*model.Inbound{{Id: remoteInboundID, Tag: tag, Settings: inbound.Settings,
				ClientStats: []xray.ClientTraffic{{Email: email, Enable: true, Up: raw}}}},
		}
		if period > 0 {
			snap.ClientInboundTraffic = []runtime.NodeClientInboundTraffic{{
				InboundID: remoteInboundID, ClientID: remoteClientID, Email: email,
				Period: period, Up: min(raw, bytes), LifetimeUp: bytes,
			}}
		}
		if _, err := svc.setRemoteTrafficLocked(nodeID, snap, false, false); err != nil {
			t.Fatal(err)
		}
		fetchedAt = time.Now().UnixNano()
	}
	assertUsage := func(shared, pair int64, started, awaiting bool) {
		t.Helper()
		if err := db.First(&client, client.Id).Error; err != nil || client.Up != shared {
			t.Fatalf("shared usage is %+v, want %d: %v", client, shared, err)
		}
		rows, err := svc.ClientInboundTraffic(record.Id)
		if err != nil || len(rows) != 1 || rows[0].Up != pair || (rows[0].StartedAt > 0) != started || rows[0].AwaitingReset != awaiting {
			t.Fatalf("pair usage is %+v, want bytes=%d started=%t awaiting=%t: %v", rows, pair, started, awaiting, err)
		}
	}
	sync(900, 0, 0, "")
	assertUsage(900, 0, false, false)
	// An empty capable snapshot proves that the pair had no measured bytes yet.
	sync(900, 0, 0, "boot")
	sync(1000, 100, 10, "boot")
	svc = &InboundService{}
	sync(1000, 100, 10, "boot")
	assertUsage(1000, 100, true, false)
	if _, err := (&ClientService{}).BulkResetTraffic(svc, []string{email}); err != nil {
		t.Fatal(err)
	}
	sync(1300, 400, 10, "boot")
	assertUsage(0, 0, true, true)
	sync(1305, 405, 10, "boot")
	assertUsage(5, 0, true, true)
	var pending []model.NodePendingReset
	if err := db.Where("email = ?", email).Find(&pending).Error; err != nil || len(pending) != 1 {
		t.Fatalf("pending node reset = %+v: %v", pending, err)
	}
	if err := settleNodeResets(db, pending); err != nil {
		t.Fatal(err)
	}
	// This request was initiated before the reset acknowledgement.
	sync(1310, 410, 10, "boot")
	assertUsage(5, 0, true, true)
	// A downgraded node still charges shared usage while the pair awaits a new period.
	sync(25, 0, 0, "")
	assertUsage(30, 0, true, true)
	for range 2 {
		sync(50, 460, 11, "boot")
		assertUsage(55, 50, true, false)
	}
	// The node reuses the tag between polls, but a new remote ID has its own counters.
	remoteInboundID++
	for range 2 {
		sync(70, 20, 1, "boot")
		assertUsage(75, 70, true, false)
	}
	sync(75, 25, 1, "boot")
	assertUsage(80, 75, true, false)
	// Recreating the client under the same email leaves the inbound ID unchanged.
	remoteClientID++
	for range 2 {
		sync(4, 4, 1, "boot")
		assertUsage(80, 79, true, false)
	}
	sync(10, 10, 1, "boot")
	assertUsage(86, 85, true, false)

	var writes int
	reject := false
	const hook = "test:pair-writes"
	err = db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "client_inbound_traffics" {
			writes++
			if reject {
				tx.AddError(errors.New("pair storage offline"))
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Create().Remove(hook) })
	sync(10, 10, 1, "boot")
	if writes != 0 {
		t.Fatalf("idle snapshot issued %d pair writes", writes)
	}
	reject = true
	sync(20, 20, 1, "boot")
	assertUsage(96, 85, true, false)
	rows, err := svc.ClientInboundTraffic(record.Id)
	if err != nil || len(rows) != 1 || !rows[0].Stale {
		t.Fatalf("failed pair merge: %+v, %v", rows, err)
	}
	reject = false
	sync(25, 25, 1, "boot")
	sync(25, 25, 1, "boot")
	assertUsage(101, 100, true, false)
	rows, err = svc.ClientInboundTraffic(record.Id)
	if err != nil || len(rows) != 1 || rows[0].Stale {
		t.Fatalf("recovered pair: %+v, %v", rows, err)
	}
	lastSeen := rows[0].SynchronizedAt
	oldFetch := fetchedAt
	fetchedAt++
	sync(25, 0, 0, "")
	fetchedAt = oldFetch
	sync(25, 25, 1, "boot")
	rows, err = svc.ClientInboundTraffic(record.Id)
	if err != nil || len(rows) != 1 || !rows[0].Stale {
		t.Fatalf("late data freshened a newer missing snapshot: %+v, %v", rows, err)
	}
	sync(25, 0, 0, "boot")
	sync(25, 0, 0, "boot")
	rows, err = svc.ClientInboundTraffic(record.Id)
	if err != nil || len(rows) != 1 || !rows[0].Stale || rows[0].SynchronizedAt != lastSeen {
		t.Fatalf("missing pair observation: %+v, %v", rows, err)
	}
}

func TestNodeSharedQuotaChargesAfterAwaitedAttachmentIsRemoved(t *testing.T) {
	db := initTrafficTestDB(t)
	resetTrafficWriterForTest(t)
	const email = "remote-quota@example.com"
	const nodeID = 1
	createNodeInboundWithClient(t, db, nodeID, "awaited", 10001, email)
	createNodeInboundWithClient(t, db, nodeID, "remaining", 10002, email)
	var inbounds []model.Inbound
	if err := db.Where("tag IN ?", []string{"awaited", "remaining"}).Order("port").Find(&inbounds).Error; err != nil || len(inbounds) != 2 {
		t.Fatalf("test inbounds = %+v: %v", inbounds, err)
	}
	client, err := (&ClientService{}).GetRecordByEmail(db, email)
	if err != nil {
		t.Fatal(err)
	}
	stat := xray.ClientTraffic{InboundId: inbounds[0].Id, Email: email, Enable: true, Up: 100}
	if err := db.Create(&stat).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInboundTraffic{
		ClientID: client.Id, InboundID: inbounds[0].Id, Up: 100, StartedAt: 1, Period: 1, SourcePeriod: 2, SourceUp: 100,
	}).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	if _, err := (&ClientService{}).BulkResetTraffic(svc, []string{email}); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&model.ClientInbound{}, "client_id = ? AND inbound_id = ?", client.Id, inbounds[0].Id).Error; err != nil {
		t.Fatal(err)
	}
	emptySettings := `{"clients":[]}`
	if err := db.Model(&inbounds[0]).Update("settings", emptySettings).Error; err != nil {
		t.Fatal(err)
	}
	var pending []model.NodePendingReset
	if err := db.Where("email = ?", email).Find(&pending).Error; err != nil || len(pending) != 1 {
		t.Fatalf("pending node reset = %+v: %v", pending, err)
	}
	if err := settleNodeResets(db, pending); err != nil {
		t.Fatal(err)
	}
	for _, bytes := range []int64{30, 50, 50} {
		snap := &runtime.TrafficSnapshot{
			FetchedAt: time.Now().UnixNano(), InboundTrafficEpoch: "unchanged-node",
			Inbounds: []*model.Inbound{
				{Id: 901, Port: 10001, Tag: "awaited", Settings: emptySettings},
				{Id: 902, Port: 10002, Tag: "remaining", Settings: inbounds[1].Settings,
					ClientStats: []xray.ClientTraffic{{Email: email, Up: bytes, Enable: true}}},
			},
			ClientInboundTraffic: []runtime.NodeClientInboundTraffic{{InboundID: 902, Email: email, Up: bytes, LifetimeUp: bytes, Period: 3}},
		}
		if _, err := svc.setRemoteTrafficLocked(nodeID, snap, false, false); err != nil {
			t.Fatal(err)
		}
		if err := db.First(&stat, stat.Id).Error; err != nil || stat.Up != bytes {
			t.Fatalf("remaining inbound charged %d, want %d: %v", stat.Up, bytes, err)
		}
	}
}
