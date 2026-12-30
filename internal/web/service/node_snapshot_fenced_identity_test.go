package service

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Builds before #7852 stamped created_at once per inbound, so a node entry can
// differ from the shared record while being exactly what the master row holds.
func TestFencedUsageCountsTheClientTheMasterInboundRowHolds(t *testing.T) {
	const (
		email       = "stamped@fixture"
		uuid        = "11111111-1111-4111-8111-111111111111"
		recordStamp = int64(1750000000000)
		nodeStamp   = int64(1750000000048)
	)
	set := func(key string, value any) func(map[string]any) {
		return func(c map[string]any) { c[key] = value }
	}
	client := func(change func(map[string]any)) map[string]any {
		c := map[string]any{"email": email, "id": uuid, "subId": "sub-stamped", "created_at": nodeStamp, "enable": true}
		if change != nil {
			change(c)
		}
		return c
	}
	settings := func(clients ...map[string]any) string {
		encoded, err := json.Marshal(map[string]any{"clients": clients})
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	for _, tc := range []struct {
		name      string
		masterRow string
		reported  func(map[string]any)
		wantUp    int64
		wantDown  int64
	}{
		{name: "the node reports the entry of the master row", wantUp: 100, wantDown: 55},
		{
			name:      "the master row lacks the client",
			masterRow: settings(client(set("email", "someone-else@fixture"))),
			wantUp:    40, wantDown: 20,
		},
		{
			name:      "the master row lists the client twice",
			masterRow: settings(client(nil), client(set("id", "22222222-2222-4222-8222-222222222222"))),
			wantUp:    40, wantDown: 20,
		},
		{
			name:      "the master row carries per-device keys",
			masterRow: settings(client(set("wireguardDevices", []any{map[string]any{"id": "d", "publicKey": "k"}}))),
			wantUp:    40, wantDown: 20,
		},
		{name: "another id", reported: set("id", "22222222-2222-4222-8222-222222222222"), wantUp: 40, wantDown: 20},
		{name: "another stamp", reported: set("created_at", nodeStamp+1), wantUp: 40, wantDown: 20},
		{name: "another subscription", reported: set("subId", "sub-other"), wantUp: 40, wantDown: 20},
		{name: "another password", reported: set("password", "node-only"), wantUp: 40, wantDown: 20},
		{name: "another auth", reported: set("auth", "node-only"), wantUp: 40, wantDown: 20},
		{name: "another secret", reported: set("secret", "node-only"), wantUp: 40, wantDown: 20},
		{name: "another public key", reported: set("publicKey", "node-only"), wantUp: 40, wantDown: 20},
		{name: "another pre-shared key", reported: set("preSharedKey", "node-only"), wantUp: 40, wantDown: 20},
		{name: "per-device keys", reported: set("wireguardDevices", []any{map[string]any{"id": "d", "publicKey": "k"}}), wantUp: 40, wantDown: 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "fenced.db"))
			node := &model.Node{Id: 1, Name: "peer", Guid: "peer-guid", Enable: true, Status: "online", ConfigDirty: true, ConfigDirtyAt: 7}
			seedNodeRow(t, db, node)
			masterRow := tc.masterRow
			if masterRow == "" {
				masterRow = settings(client(nil))
			}
			inbound := &model.Inbound{
				UserId: 1, NodeID: &node.Id, OriginNodeGuid: node.Guid, Tag: "stable", Port: 18443,
				Protocol: model.VLESS, Enable: true, Settings: masterRow,
			}
			// The record is shared by every inbound: its stamp is the earliest one and
			// its password belongs to an inbound of another protocol.
			record := &model.ClientRecord{
				Email: email, UUID: uuid, SubID: "sub-stamped", Password: "record-only", CreatedAt: recordStamp, Enable: true,
			}
			for _, row := range []any{inbound, record} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, row := range []any{
				&model.ClientInbound{InboundId: inbound.Id, ClientId: record.Id},
				&xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true, Up: 40, Down: 20},
				&model.NodeClientTraffic{NodeId: node.Id, Email: email, Up: 40, Down: 20},
			} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			fence := &NodeConfigFence{}
			authority, err := fence.Capture(t.Context(), node)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			svc := &InboundService{}
			snap := &runtime.TrafficSnapshot{StructuralRevision: "negotiated-revision", Inbounds: []*model.Inbound{{
				Id: 40, Tag: "stable", Port: 18443, Protocol: model.VLESS, Settings: settings(client(tc.reported)),
				ClientStats: []xray.ClientTraffic{{Email: email, Up: 100, Down: 55}},
			}}}
			if _, err := svc.MergeScheduledNodeTraffic(t.Context(), node, snap, svc.BeginNodeOnlinePoll(node.Id),
				time.Now(), move, authority, true, nil); err != nil {
				t.Fatal(err)
			}
			got := readTraffic(t, db, email)
			if got.Up != tc.wantUp || got.Down != tc.wantDown {
				t.Fatalf("usage on the pending node: up=%d down=%d, want %d/%d", got.Up, got.Down, tc.wantUp, tc.wantDown)
			}
		})
	}
}
