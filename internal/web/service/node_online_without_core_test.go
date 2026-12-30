package service

import (
	"slices"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Nodes serve their clients whether or not the panel's own core has ever started.
func TestNodeClientsAreOnlineWithoutALocalCore(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	t.Cleanup(SetXrayProcessForTest(nil))
	node := &model.Node{Name: "n", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: "node-guid", InboundSyncMode: "all"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	t.Cleanup(func() { invalidateNodeOnlinePolls(node.Id) })
	ib := identityInbound("in-443-tcp", 443, "a", oursUUID, 10)
	ib.Id = 7
	stamp := NodeMovePollStamp{nodeID: node.Id, generation: database.ConnectionGeneration()}
	report := func() {
		t.Helper()
		reported := ib
		snap := &runtime.TrafficSnapshot{
			Inbounds: []*model.Inbound{&reported}, OnlineEmails: []string{"a"}, OnlineTree: map[string][]string{"node-guid": {"a"}},
		}
		if _, err := svc.MergeOnlineNodeTraffic(t.Context(), node, snap, false, false, svc.BeginNodeOnlinePoll(node.Id), time.Now(), stamp); err != nil {
			t.Fatal(err)
		}
	}
	report()
	report()
	if online := svc.GetOnlineClients(); !slices.Equal(online, []string{"a"}) {
		t.Fatalf("online clients = %v, want the node's a", online)
	}
	if byGuid := svc.GetOnlineClientsByGuid(); !slices.Equal(byGuid["node-guid"], []string{"a"}) {
		t.Fatalf("online clients by node = %v, want a under node-guid", byGuid)
	}

	core := xray.NewTestProcess(nil, "")
	t.Cleanup(SetXrayProcessForTest(core))
	report()
	if online := core.GetOnlineClients(); !slices.Equal(online, []string{"a"}) {
		t.Fatalf("online clients on the core that has started = %v, want a", online)
	}
}
