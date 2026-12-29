package service

import (
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
)

// A server installed from a copy of this panel has its GUID. When it is the node of a node, what it runs
// looks like this panel's own inbounds coming back, which must be left out.
func TestPanelTellsAServerClonedFromItFromItself(t *testing.T) {
	const thirdUUID = "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name string
		// server is what the node says about the one with this panel's GUID below it; an old build has no process.
		server model.NodeSummary
		up     time.Duration
		// before was imported by an older build; same is on this panel too, other only below the node.
		before, want string
	}{
		{"a clone", model.NodeSummary{Instance: "another process"}, time.Hour, "", "9000:node:1 443:local:0 443:same:7 444:other:8"},
		{"a clone, imported before", model.NodeSummary{Instance: "another process"}, time.Hour, "same", "9000:node:1 443:local:0 443:same:7 444:other:8"},
		{"this panel", model.NodeSummary{Instance: global.PanelInstance}, time.Hour, "", "9000:node:1 443:local:0"},
		{"this panel, imported before", model.NodeSummary{Instance: global.PanelInstance}, time.Hour, "same", "9000:node:1 443:local:0"},
		{"this panel, two levels down", model.NodeSummary{Guid: "middle", Below: []model.ServerRef{{Instance: global.PanelInstance}}}, time.Hour, "same", "9000:node:1 443:local:0"},
		{"cannot tell", model.NodeSummary{}, time.Hour, "", "9000:node:1 443:local:0 444:other:8"},
		{"cannot tell, imported before", model.NodeSummary{}, time.Hour, "same", "9000:node:1 443:local:0 443:same:0 444:other:8"},
		{"known by the process before a restart, imported before", model.NodeSummary{Instance: "another process"}, time.Second, "same", "9000:node:1 443:local:0 443:same:0 444:other:8"},
		{"cannot tell until the node is updated, imported before", model.NodeSummary{}, time.Hour, "same", "9000:node:1 443:local:0"},
		{"last known before the node went out of reach", model.NodeSummary{Instance: "another process"}, time.Hour, "", "9000:node:1 443:local:0 444:other:8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := global.PanelStarted
			t.Cleanup(func() { global.PanelStarted = started })
			global.PanelStarted = time.Now().Add(-tc.up)
			n := newSyncedNode(t, "all", nil, identityInbound("in-9000-tcp", 9000, "node", thirdUUID, 1))
			own, err := (&SettingService{}).GetPanelGuid()
			if err != nil {
				t.Fatal(err)
			}
			local := identityInbound("in-443-tcp", 443, "local", oursUUID, 0)
			local.Id = 0
			if err := database.GetDB().Create(&local).Error; err != nil {
				t.Fatal(err)
			}
			if tc.before != "" {
				row := identityInbound("n1-in-443-tcp", 443, tc.before, oursUUID, 0)
				row.Id, row.NodeID, row.OriginNodeGuid = 0, &n.node.Id, own
				if err := database.GetDB().Create(&row).Error; err != nil {
					t.Fatal(err)
				}
			}
			if tc.server.Guid == "" {
				tc.server.Guid = own
			}
			for i := range tc.server.Below {
				tc.server.Below[i].Guid = own
			}
			nodeDescendantsMu.Lock()
			nodeDescendantsCache[n.node.Id] = []model.NodeSummary{tc.server}
			nodeDescendantsMu.Unlock()
			t.Cleanup(func() { (&NodeService{}).PruneNodeDescendants(nil) })

			firstNode := 1
			n.remote.mu.Lock()
			for i, ib := range []model.Inbound{identityInbound("in-443-tcp", 443, "same", oursUUID, 7), identityInbound("in-444-tcp", 444, "other", heldUUID, 8)} {
				ib.Id, ib.NodeID, ib.OriginNodeGuid = 10+i, &firstNode, own
				n.remote.rows[ib.Id] = &ib
			}
			if strings.HasPrefix(tc.name, "cannot tell until") {
				delete(n.remote.rows, 11)
			}
			n.remote.mu.Unlock()
			if strings.HasPrefix(tc.name, "last known") {
				(&NodeService{}).MarkDescendantsUnreachable(n.node.Id)
			}
			n.sync()
			n.sync()
			if strings.HasPrefix(tc.name, "cannot tell until") {
				nodeDescendantsMu.Lock()
				nodeDescendantsCache[n.node.Id][0].Instance = global.PanelInstance
				nodeDescendantsMu.Unlock()
				n.sync()
			}
			if got := n.panel(); got != tc.want {
				t.Fatalf("panel holds %q\nwant        %q", got, tc.want)
			}
		})
	}
}
