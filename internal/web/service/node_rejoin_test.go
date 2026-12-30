package service

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A node deleted here and added again still runs the clients this panel gave it. Refusing them left the
// inbound empty on the panel, and its next edit deleted every one of them from the node.
func TestFirstImportTakesBackClientsThePanelAlreadyKnows(t *testing.T) {
	const (
		aliceID = "11111111-1111-4111-8111-111111111111"
		bobID   = "22222222-2222-4222-8222-222222222222"
		otherID = "99999999-9999-4999-8999-999999999999"
	)
	report := `{"clients":[{"email":"alice","id":"` + aliceID + `","totalGB":1,"enable":false},{"email":"bob","id":"` + otherID + `","enable":true}],"decryption":"none"}`
	for _, tc := range []struct {
		name      string
		adoptedAt int64
		want      []string
	}{
		{"first import attaches the client whose credential matches", 0, []string{"alice"}},
		{"a later report cannot attach a client the panel hosts elsewhere", 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "rejoin.db"))
			node := &model.Node{Id: 1, Name: "back", Guid: "back-guid", Enable: true, Status: "online", InboundsAdoptedAt: tc.adoptedAt}
			seedNodeRow(t, db, node)
			home := &model.Inbound{
				UserId: 1, Tag: "home", Port: 40001, Protocol: model.VLESS, Enable: true,
				Settings: `{"clients":[{"email":"alice","id":"` + aliceID + `","totalGB":500,"enable":true},{"email":"bob","id":"` + bobID + `","enable":true}],"decryption":"none"}`,
			}
			if err := db.Create(home).Error; err != nil {
				t.Fatal(err)
			}
			svc := &InboundService{}
			clients, err := svc.GetClients(home)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&ClientService{}).SyncInbound(db, home.Id, clients); err != nil {
				t.Fatal(err)
			}
			for _, row := range []*xray.ClientTraffic{
				{InboundId: home.Id, Email: "alice", Enable: true, Total: 500, Up: 100, Down: 100},
				{InboundId: home.Id, Email: "bob", Enable: true},
			} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			if tc.adoptedAt != 0 {
				createNodeInbound(t, db, node.Id, "node-in", 41001)
			}

			snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{
				Id: 7, Tag: "node-in", Port: 41001, Protocol: model.VLESS, Enable: true, Settings: report,
				ClientStats: []xray.ClientTraffic{
					{InboundId: 7, Email: "alice", Enable: false, Total: 1, Up: 5000, Down: 5000},
					{InboundId: 7, Email: "bob", Enable: true},
				},
			}}}
			fence := &NodeConfigFence{}
			stamp, err := fence.Capture(t.Context(), node)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.MergeScheduledNodeTraffic(t.Context(), node, snap, svc.BeginNodeOnlinePoll(node.Id), time.Now(), move, stamp, true, nil); err != nil {
				t.Fatal(err)
			}

			attached, err := (&ClientService{}).ListForInbound(db, nodeInboundID(t, db, "node-in"))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range attached {
				got = append(got, c.Email)
			}
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("clients on the node inbound = %v, want %v", got, tc.want)
			}
			var row xray.ClientTraffic
			if err := db.Where("email = ?", "alice").Take(&row).Error; err != nil {
				t.Fatal(err)
			}
			if !row.Enable || row.Total != 500 || row.Up != 100 || row.Down != 100 {
				t.Fatalf("the node's old state reached the client: enable=%t total=%d up=%d down=%d", row.Enable, row.Total, row.Up, row.Down)
			}
			var stored model.Node
			if err := db.Take(&stored, node.Id).Error; err != nil {
				t.Fatal(err)
			}
			if wantDirty := len(tc.want) > 0; stored.ConfigDirty != wantDirty {
				t.Fatalf("config dirty = %t, want %t: the panel's own values must be pushed back", stored.ConfigDirty, wantDirty)
			}
		})
	}
}
