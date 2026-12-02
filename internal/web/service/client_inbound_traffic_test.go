package service

import (
	"testing"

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
	if _, err := (&ClientService{}).BulkResetTraffic(svc, []string{client.Email}); err != nil {
		t.Fatal(err)
	}
	rows, err = svc.ClientInboundTraffic(client.Id)
	if err != nil || len(rows) != 1 || rows[0].InboundID != second.Id || rows[0].Down != 0 || rows[0].StartedAt == 0 {
		t.Fatalf("client reset must retain only the active pair at a confirmed zero: %+v: %v", rows, err)
	}
}

func TestNodeInboundUsageDiscardsStaleSamplesAcrossReset(t *testing.T) {
	var row model.ClientInboundTraffic
	baseline := runtime.NodeClientInboundTraffic{Period: 11, Up: 900, LifetimeUp: 900}
	if !applyRemoteInboundUsage(&row, baseline, 100, false) || row.Up != 0 || row.StartedAt != 100 {
		t.Fatalf("first remote observation did not establish a baseline: %+v", row)
	}
	next := runtime.NodeClientInboundTraffic{Period: 11, Up: 1000, LifetimeUp: 1000}
	for range 2 {
		if !applyRemoteInboundUsage(&row, next, 200, false) || row.Up != 100 || row.StartedAt != 100 {
			t.Fatalf("remote sample was not applied exactly once: %+v", row)
		}
	}
	row.Up, row.StartedAt, row.AwaitingReset = 0, 300, true
	if applyRemoteInboundUsage(&row, next, 400, false) || !row.AwaitingReset || row.Synchronized != 200 {
		t.Fatalf("old period cleared the pending state: %+v", row)
	}
	newPeriod := runtime.NodeClientInboundTraffic{Period: 12, Up: 50, LifetimeUp: 1250}
	for range 2 {
		if !applyRemoteInboundUsage(&row, newPeriod, 500, false) || row.Up != 50 || row.AwaitingReset || row.Synchronized != 500 {
			t.Fatalf("new period traffic was not applied exactly once: %+v", row)
		}
	}
	if applyRemoteInboundUsage(&row, next, 600, false) || row.Up != 50 || row.Synchronized != 500 {
		t.Fatalf("a reordered snapshot rolled back the new period: %+v", row)
	}
}

func TestNodeSnapshotMergesBreakdownAndSharedUsageInSameTransaction(t *testing.T) {
	db := initTrafficTestDB(t)
	resetTrafficWriterForTest(t)
	const email = "node-shared@example.com"
	const tag = "remote-traffic"
	const nodeID = 1
	const remoteInboundID = 901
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
	sync := func(raw, bytes int64, period int64) {
		t.Helper()
		snap := &runtime.TrafficSnapshot{
			Inbounds: []*model.Inbound{{Id: remoteInboundID, Tag: tag, Settings: inbound.Settings,
				ClientStats: []xray.ClientTraffic{{Email: email, Enable: true, Up: raw}}}},
		}
		if period > 0 {
			snap.ClientInboundTraffic = []runtime.NodeClientInboundTraffic{{
				InboundID: remoteInboundID, Email: email, Period: period, Up: raw, LifetimeUp: bytes,
			}}
		}
		if _, err := svc.setRemoteTrafficLocked(nodeID, snap, false, false); err != nil {
			t.Fatal(err)
		}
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
	sync(900, 0, 0)
	assertUsage(900, 0, false, false)
	sync(900, 900, 10)
	sync(1000, 1000, 10)
	svc = &InboundService{}
	sync(1000, 1000, 10)
	assertUsage(1000, 100, true, false)
	if _, err := (&ClientService{}).BulkResetTraffic(svc, []string{email}); err != nil {
		t.Fatal(err)
	}
	sync(1300, 1300, 10)
	assertUsage(0, 0, true, true)
	if err := db.Where("email = ?", email).Delete(&model.NodePendingReset{}).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		sync(50, 1350, 11)
		assertUsage(50, 50, true, false)
	}
}
