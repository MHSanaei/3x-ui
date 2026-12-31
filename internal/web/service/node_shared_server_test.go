package service

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A node got a server below it that this panel already reaches through another entry. What that server runs is
// here once; taken over a second time, every client there would be counted twice and cut off at half its quota.
func TestServerReachedThroughTwoEntriesIsTakenOverOnce(t *testing.T) {
	const (
		thirdUUID = "22222222-2222-4222-8222-222222222222"
		shared    = "shared-guid"
		process   = "process of the shared server"
	)
	for _, tc := range []struct {
		name string
		// entry is the node through which the panel has the server already, below what is under that node.
		entry model.Node
		below []model.NodeSummary
		// reported is the process the first node names; apart is since when the two entries named different ones.
		reported string
		apart    time.Duration
		before   bool
		want     string
	}{
		{"as a node of its own", model.Node{Guid: shared, Enable: true}, nil, process, 0, false, "9000:node:1 443:same:0"},
		{"as a node of its own, taken over twice before", model.Node{Guid: shared, Enable: true}, nil, process, 0, true, "9000:node:1 443:same:0 443:same:7"},
		{"below another node", model.Node{Guid: "middle", Enable: true}, []model.NodeSummary{{Guid: shared, Instance: process}}, process, 0, false, "9000:node:1 443:same:0"},
		{"by an entry that is off", model.Node{Guid: shared}, nil, process, 0, false, "9000:node:1 443:same:0 443:same:7 444:other:8"},
		{"not at all, as it is a clone", model.Node{Guid: shared, Enable: true}, nil, "another process", time.Hour, false, "9000:node:1 443:same:0 443:same:7 444:other:8"},
		{"while it restarts", model.Node{Guid: shared, Enable: true}, nil, "its process before", 0, false, "9000:node:1 443:same:0 444:other:8"},
		{"by a build that does not name its process", model.Node{Guid: shared, Enable: true}, nil, "", 0, false, "9000:node:1 443:same:0 444:other:8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, identityInbound("in-9000-tcp", 9000, "node", thirdUUID, 1))
			db := database.GetDB()
			entry := tc.entry
			entry.Name, entry.Address, entry.Port, entry.Status = "entry", "192.0.2.1", 2053, "online"
			if err := db.Create(&entry).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&entry).Update("enable", tc.entry.Enable).Error; err != nil {
				t.Fatal(err)
			}
			hosts := []int{entry.Id}
			if tc.before {
				hosts = append(hosts, n.node.Id)
			}
			for _, host := range hosts {
				row := identityInbound(model.NodeTagPrefix(host)+"in-443-tcp", 443, "same", oursUUID, 0)
				row.Id, row.NodeID, row.OriginNodeGuid = 0, &host, shared
				if err := db.Create(&row).Error; err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			nodeInstances.record(entry.Id, process, now)
			nodeDescendantsMu.Lock()
			nodeDescendantsCache[n.node.Id] = []model.NodeSummary{{Guid: shared, Instance: tc.reported}}
			nodeDescendantsCache[entry.Id] = tc.below
			nodeDescendantsMu.Unlock()
			if tc.apart != 0 {
				serversApart.since[serverPair{n.node.Id, entry.Id, shared}] = now.Add(-tc.apart)
			}
			t.Cleanup(func() {
				nodeInstances.forget(entry.Id)
				clear(serversApart.since)
				(&NodeService{}).PruneNodeDescendants(nil)
			})

			firstNode := 1
			n.remote.mu.Lock()
			for i, ib := range []model.Inbound{identityInbound("in-443-tcp", 443, "same", oursUUID, 7), identityInbound("in-444-tcp", 444, "other", heldUUID, 8)} {
				ib.Id, ib.NodeID, ib.OriginNodeGuid = 10+i, &firstNode, shared
				n.remote.rows[ib.Id] = &ib
			}
			n.remote.mu.Unlock()
			n.sync()
			n.sync()
			if got := n.panel(); got != tc.want {
				t.Fatalf("panel holds %q\nwant        %q", got, tc.want)
			}
		})
	}
}
