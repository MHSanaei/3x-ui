package service

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestScheduledSnapshotKeepsUsageWhenDirtyClearsDuringFetch(t *testing.T) {
	for _, revision := range []string{"negotiated-revision", ""} {
		name := "compact"
		if revision == "" {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "authority.db"))
			const email = "shared@fixture"
			const resetEmail = "reset@fixture"
			const settings = `{"clients":[{"email":"shared@fixture","id":"11111111-1111-4111-8111-111111111111"},{"email":"reset@fixture","id":"22222222-2222-4222-8222-222222222222"}]}`
			node := &model.Node{
				Id: 1, Name: "peer", Guid: "peer-guid", Enable: true,
				Status: "online", ConfigDirty: true, ConfigDirtyAt: 7,
			}
			seedNodeRow(t, db, node)
			inbound := &model.Inbound{
				UserId: 1, NodeID: &node.Id, Tag: "stable", Port: 18443,
				Protocol: model.VLESS, Enable: true, Settings: settings,
			}
			record := &model.ClientRecord{Email: email, UUID: "11111111-1111-4111-8111-111111111111", Enable: true}
			resetRecord := &model.ClientRecord{Email: resetEmail, UUID: "22222222-2222-4222-8222-222222222222", Enable: true}
			for _, row := range []any{inbound, record, resetRecord} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, row := range []any{
				&model.ClientInbound{InboundId: inbound.Id, ClientId: record.Id},
				&model.ClientInbound{InboundId: inbound.Id, ClientId: resetRecord.Id},
				&xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true, Total: 50, Up: 40, Down: 20},
				&xray.ClientTraffic{InboundId: inbound.Id, Email: resetEmail, Enable: true, Total: 50},
				&model.NodeClientTraffic{NodeId: node.Id, Email: email, Up: 40, Down: 20},
			} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			fence := &NodeConfigFence{}
			stamp, err := fence.Capture(t.Context(), node)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&NodeService{}).ClearNodeDirty(node.Id, 7); err != nil {
				t.Fatal(err)
			}
			svc := &InboundService{}
			snap := &runtime.TrafficSnapshot{StructuralRevision: revision, Inbounds: []*model.Inbound{
				{
					Id: 40, Tag: "stable", Port: 18443, Protocol: model.VLESS, Settings: settings,
					ClientStats: []xray.ClientTraffic{
						{Email: email, Up: 100, Down: 55, Total: 1},
						{Email: resetEmail, Up: 10, Down: 5, Total: 1},
					},
				},
				{Id: 41, Tag: "stale-inbound", Port: 18444, Protocol: model.VLESS, Settings: "{\"clients\":[]}"},
			}}
			for range 2 {
				changed, err := svc.MergeScheduledNodeTraffic(t.Context(), node, snap, svc.BeginNodeOnlinePoll(node.Id),
					time.Now(), move, stamp, true, func() { t.Error("published speed from an unauthoritative snapshot") })
				if changed || err != nil {
					t.Fatalf("usage-only merge: changed=%t err=%v", changed, err)
				}
			}
			traffic := readTraffic(t, db, email)
			if traffic.Up != 100 || traffic.Down != 55 || !traffic.Enable || traffic.Total != 50 {
				t.Fatalf("unexpected accounting or stale lifecycle applied: %+v", traffic)
			}
			var baseline model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", node.Id, email).Take(&baseline).Error; err != nil ||
				baseline.Up != 100 || baseline.Down != 55 {
				t.Fatalf("baseline=%+v err=%v", baseline, err)
			}
			afterReset := readTraffic(t, db, resetEmail)
			if afterReset.Up != 0 || afterReset.Down != 0 || !afterReset.Enable || afterReset.Total != 50 {
				t.Fatalf("the first post-reset sample changed counters or lifecycle: %+v", afterReset)
			}
			var resetBaseline model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", node.Id, resetEmail).Take(&resetBaseline).Error; err != nil ||
				resetBaseline.Up != 10 || resetBaseline.Down != 5 {
				t.Fatalf("post-reset baseline=%+v err=%v", resetBaseline, err)
			}
			var count int64
			if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Count(&count).Error; err != nil || count != 1 {
				t.Fatalf("a stale inbound was adopted: count=%d err=%v", count, err)
			}
			current, err := (&NodeService{}).GetById(node.Id)
			if err != nil || current.InboundsAdoptedAt != 0 {
				t.Fatalf("a stale observation marked adoption: node=%+v err=%v", current, err)
			}
		})
	}
}
