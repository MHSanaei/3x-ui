package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// #4983: a transitive sub-node learned from a direct node must surface as its
// own read-only entry nested under its parent, and per-GUID counts must split a
// direct node's own inbounds from its sub-nodes'.
func TestGetNodeTree_SurfacesTransitiveNodeNestedUnderParent(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()

	svc := NodeService{}
	selfGuid, _ := (&SettingService{}).GetPanelGuid()

	if err := db.Create(&model.Node{
		Id: 1, Name: "Node2", Address: "10.0.0.2", Port: 2053,
		ApiToken: "t", Guid: "node2-guid", Status: "online",
	}).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	// Node2's own inbound and a transitive inbound physically on Node3
	// (managed through Node2, so node_id = Node2 but origin = Node3).
	nid := 1
	if err := db.Create(&model.Inbound{Tag: "n1-own", Enable: true, Port: 443, Protocol: model.VLESS, Settings: `{"clients":[]}`, NodeID: &nid, OriginNodeGuid: "node2-guid"}).Error; err != nil {
		t.Fatalf("create own inbound: %v", err)
	}
	if err := db.Create(&model.Inbound{Tag: "n1-via", Enable: true, Port: 8443, Protocol: model.VLESS, Settings: `{"clients":[]}`, NodeID: &nid, OriginNodeGuid: "node3-guid"}).Error; err != nil {
		t.Fatalf("create transitive inbound: %v", err)
	}

	// The heartbeat learned that Node2 manages Node3.
	nodeDescendantsMu.Lock()
	nodeDescendantsCache[1] = []model.NodeSummary{{
		Guid: "node3-guid", ParentGuid: "node2-guid", Name: "Node3", Address: "10.0.0.3", Status: "online",
	}}
	nodeDescendantsMu.Unlock()
	t.Cleanup(func() {
		nodeDescendantsMu.Lock()
		nodeDescendantsCache = map[int][]model.NodeSummary{}
		nodeDescendantsMu.Unlock()
	})

	tree, err := svc.GetNodeTree()
	if err != nil {
		t.Fatalf("GetNodeTree: %v", err)
	}

	var node2, node3 *model.Node
	for _, n := range tree {
		switch n.Guid {
		case "node2-guid":
			node2 = n
		case "node3-guid":
			node3 = n
		}
	}
	if node2 == nil || node3 == nil {
		t.Fatalf("expected Node2 + transitive Node3, got %d nodes", len(tree))
		return
	}
	if node2.ParentGuid != selfGuid {
		t.Errorf("Node2 parent = %q, want this panel's GUID %q", node2.ParentGuid, selfGuid)
	}
	if !node3.Transitive || node3.ParentGuid != "node2-guid" {
		t.Errorf("Node3 should be transitive under node2-guid, got transitive=%v parent=%q", node3.Transitive, node3.ParentGuid)
	}
	if node3.Id != 0 {
		t.Errorf("transitive node must be a read-only projection (Id 0), got Id=%d", node3.Id)
	}
	if node2.InboundCount != 1 {
		t.Errorf("Node2 should host only its own inbound, got InboundCount=%d", node2.InboundCount)
	}
	if node3.InboundCount != 1 {
		t.Errorf("transitive Node3 should host its 1 inbound, got %d", node3.InboundCount)
	}
}

func TestNodeTreeViewReportsMasterRelativeHeartbeatAge(t *testing.T) {
	setupConflictDB(t)
	now := time.Now()
	for _, node := range []model.Node{
		{Name: "sampled", Address: "10.0.0.2", Port: 2053, LastHeartbeat: now.Add(-5 * time.Second).Unix()},
		{Name: "unprobed", Address: "10.0.0.3", Port: 2053},
	} {
		if err := database.GetDB().Create(&node).Error; err != nil {
			t.Fatalf("create node: %v", err)
		}
	}
	views, err := (&NodeService{}).GetNodeTreeView()
	if err != nil || len(views) != 2 {
		t.Fatalf("get node views: len=%d err=%v", len(views), err)
	}
	sampled, unprobed := views[0], views[1]
	minAge := now.UnixMilli() - sampled.LastHeartbeat*1000
	maxAge := time.Now().UnixMilli() - sampled.LastHeartbeat*1000
	if age := sampled.HeartbeatAgeMillis; age == nil || *age < minAge || *age > maxAge {
		t.Fatalf("sampled heartbeat age = %v, want a value in [%d, %d]", age, minAge, maxAge)
	}
	if unprobed.HeartbeatAgeMillis != nil {
		t.Fatal("unprobed node has a heartbeat age")
	}
}

// Servers copied from one another have one GUID, and only the process behind it tells them apart. A copy was
// taken for the server it was made from and left out of the tree.
func TestNodeTreeShowsCopiesOfAServer(t *testing.T) {
	setupConflictDB(t)
	self, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range []model.Node{
		{Id: 1, Name: "direct", Address: "192.0.2.1", Port: 2053, ApiToken: "t", Guid: "direct-guid", Enable: true},
		{Id: 2, Name: "other", Address: "192.0.2.2", Port: 2053, ApiToken: "t", Guid: "other-guid", Enable: true},
	} {
		if err := database.GetDB().Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		nodeInstances.record(node.Id, fmt.Sprint("tree-", node.Id), time.Now())
		t.Cleanup(func() { nodeInstances.forget(node.Id) })
	}
	nodeDescendantsMu.Lock()
	nodeDescendantsCache[1] = []model.NodeSummary{
		{Guid: "sub", Instance: "sub-1", ParentGuid: "direct-guid", Name: "sub", Key: "node:7"},
		{Guid: "sub", Instance: "sub-2", ParentGuid: "direct-guid", Name: "copy of sub", Key: "node:8"},
		{Guid: "direct-guid", Instance: "copy-of-direct", ParentGuid: "direct-guid", Name: "copy of its parent", Address: "192.0.2.9", Port: 2053},
		{Guid: "other-guid", Instance: "tree-2", ParentGuid: "direct-guid", Name: "node 2 again"},
		{Guid: self, Instance: global.PanelInstance, ParentGuid: "direct-guid", Name: "this panel"},
		{Guid: self, Instance: "copy-of-self", ParentGuid: "direct-guid", Name: "copy of this panel"},
	}
	nodeDescendantsCache[2] = []model.NodeSummary{
		{Guid: "sub", Instance: "sub-1", ParentGuid: "other-guid", Name: "sub again"},
		{Guid: "sub", ParentGuid: "other-guid", Name: "sub from a build that does not name the process"},
	}
	nodeDescendantsMu.Unlock()
	t.Cleanup(func() { (&NodeService{}).PruneNodeDescendants(nil) })

	for i, origin := range []string{"direct-guid", "node:1/node:7", "node:1/node:7", "node:1/node:8"} {
		if err := database.GetDB().Create(&model.Inbound{
			Tag: fmt.Sprint("in-", i), Port: 1000 + i, Protocol: model.VLESS, Settings: `{"clients":[]}`, NodeID: new(1), OriginNodeGuid: origin,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	rows := func() []string {
		t.Helper()
		tree, err := (&NodeService{}).GetNodeTree()
		if err != nil {
			t.Fatal(err)
		}
		var rows []string
		keys := map[string]bool{}
		for _, node := range tree {
			if keys[node.Key] {
				t.Errorf("%s shares the key %q with another node", node.Name, node.Key)
			}
			keys[node.Key] = true
			rows = append(rows, fmt.Sprintf("%s/%s: %d", node.ParentKey, node.Name, node.InboundCount))
		}
		return rows
	}
	want := []string{
		"/direct: 1", "/other: 0", "direct-guid/sub: 2", "direct-guid/copy of sub: 1", "direct-guid/copy of its parent: 0",
		"direct-guid/copy of this panel: 0",
	}
	if got := rows(); !slices.Equal(got, want) {
		t.Fatalf("tree = %q, want %q", got, want)
	}

	// Nothing says which process answers below a node that is down, and its copies are copies all the same.
	(&NodeService{}).MarkDescendantsUnreachable(1)
	want = append([]string{}, want[:5]...)
	want[2] = "other-guid/sub again: 2"
	if got := rows(); !slices.Equal(got, want) {
		t.Fatalf("tree of a node that is down = %q, want %q", got, want)
	}
}

// A heartbeat that outlasts an edit of its node asked again at the address it had read before, and the panel
// went on using that one.
func TestLateHeartbeatKeepsTheNewAddress(t *testing.T) {
	setupConflictDB(t)
	manager := useEgressManager(t)
	former, formerHits := egressTarget(t)
	current, currentHits := egressTarget(t)
	node := egressNode(t, former, "")
	sampled := reloadNode(t, node.Id)
	parsed, err := url.Parse(current)
	if err != nil {
		t.Fatal(err)
	}
	node.Port, err = strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	if err := saveNode(node.Id, node); err != nil {
		t.Fatal(err)
	}
	(&NodeService{}).RefreshDescendants(t.Context(), sampled)
	before := formerHits.Load()
	rt, err := manager.RuntimeFor(&node.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.(*runtime.Remote).ListInboundOptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if formerHits.Load() != before || currentHits.Load() == 0 {
		t.Fatalf("after the edit the former address was asked %d times, the current one %d", formerHits.Load()-before, currentHits.Load())
	}
}

// The inbounds of copied nodes go up under keys this panel made up, so the panel above has to know whose they are.
func TestLocalDescendantsNameTheKeyOfACopy(t *testing.T) {
	setupConflictDB(t)
	for id, guid := range []string{"copied", "copied", "single"} {
		if err := database.GetDB().Create(&model.Node{Name: fmt.Sprint("n", id), Address: "192.0.2.1", Port: 2053 + id, ApiToken: "t", Guid: guid}).Error; err != nil {
			t.Fatal(err)
		}
	}
	got, err := (&NodeService{}).LocalDescendants()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, node := range got {
		keys = append(keys, node.Key)
	}
	if want := []string{"node:1", "node:2", ""}; !slices.Equal(keys, want) {
		t.Fatalf("keys = %q, want %q", keys, want)
	}
}

// A panel only asks its direct nodes, so a ring of three shows when each names the servers further down.
func TestLocalDescendantsNameTheServersFurtherDown(t *testing.T) {
	setupConflictDB(t)
	self, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		t.Fatal(err)
	}
	off := false
	below := []model.NodeSummary{
		{Guid: "third", Instance: "third-1", Below: []model.ServerRef{{Guid: "fourth"}, {Guid: "fifth"}, {Guid: self}, {Guid: self, Instance: "clone-1"}}},
		{Guid: "idle", Enabled: &off, Below: []model.ServerRef{{Guid: "under-idle"}}},
		{Guid: self, Below: []model.ServerRef{{Guid: "removed-long-ago"}}},
		{Guid: "fourth", Instance: "fourth-1", Below: []model.ServerRef{{Guid: "fifth", Instance: "fifth-1"}}},
	}
	nodeDescendantsMu.Lock()
	for id, enabled := range map[int]bool{1: true, 2: false} {
		nodeDescendantsCache[id] = below
		if err := database.GetDB().Create(&model.Node{Id: id, Name: fmt.Sprint("n", id), Address: "192.0.2.1", Port: 2053, ApiToken: "t", Guid: fmt.Sprint("guid-", id), Enable: enabled}).Error; err != nil {
			t.Fatal(err)
		}
	}
	nodeDescendantsMu.Unlock()
	nodeInstances.record(1, "node-1", time.Now())
	nodeInstances.record(2, "node-2", time.Now().Add(-nodeInstanceTTL))
	t.Cleanup(func() {
		(&NodeService{}).PruneNodeDescendants(nil)
		nodeInstances.forget(1)
		nodeInstances.forget(2)
	})
	if err := database.GetDB().Model(&model.Node{}).Where("id = 2").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	got, err := (&NodeService{}).LocalDescendants()
	if err != nil || len(got) != 2 {
		t.Fatalf("%d summaries, %v", len(got), err)
	}
	// A clone of this panel is a server of its own; an entry of unknown process with its GUID may be the panel.
	want := []model.ServerRef{{Guid: "third", Instance: "third-1"}, {Guid: "fourth", Instance: "fourth-1"}, {Guid: "fifth", Instance: "fifth-1"}, {Guid: self, Instance: "clone-1"}}
	if !slices.Equal(got[0].Below, want) || got[1].Below != nil {
		t.Fatalf("below the running node %v, below the one switched off %v; want %v and none", got[0].Below, got[1].Below, want)
	}
	if got[0].Instance != "node-1" || got[1].Instance != "" {
		t.Fatalf("processes of the nodes %q and %q, want node-1 and none", got[0].Instance, got[1].Instance)
	}
}

// Protobuf carries readings that JSON or the page cannot take, and one of them in a node of a node emptied the
// whole Nodes page.
func TestBrokenReadingOfANodeOfANodeIsLeftOut(t *testing.T) {
	setupConflictDB(t)
	useEgressManager(t)
	sound := func() *model.NodeTelemetry {
		return &model.NodeTelemetry{
			SampledAt: 5, SampleAgeMillis: new(int64(0)), CpuPct: new(12.5), PhysicalCores: new(2), LogicalCores: new(4),
			MemUsedBytes: new(uint64(1)), MemTotalBytes: new(uint64(4)), MemAvailableBytes: new(uint64(3)), TCPCount: new(7), UDPCount: new(8),
			Load1: new(0.5), Load5: new(0.25), Load15: new(0.0), UptimeSecs: new(uint64(9)), NetUp: new(uint64(10)), NetDown: new(uint64(11)),
		}
	}
	var sample *model.NodeTelemetry
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body, err := wirecodec.MarshalProtobuf(&nodepb.Envelope{Success: true, Obj: &nodepb.Envelope_Descendants{
			Descendants: runtime.NodeSummaryListToProto([]model.NodeSummary{{Guid: "below", Name: "below", Status: "online", Telemetry: sample}}),
		}})
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	id := egressNode(t, server.URL, "").Id
	if err := database.GetDB().Model(&model.Node{Id: id}).Update("status", "online").Error; err != nil {
		t.Fatal(err)
	}
	node := reloadNode(t, id)
	t.Cleanup(func() { (&NodeService{}).PruneNodeDescendants(nil) })
	shown := func(t *testing.T) map[string]any {
		t.Helper()
		(&NodeService{}).RefreshDescendants(t.Context(), node)
		tree, err := (&NodeService{}).GetNodeTreeView()
		if err != nil || len(tree) != 2 {
			t.Fatalf("%d nodes: %v", len(tree), err)
		}
		raw, err := json.Marshal(tree[1].Telemetry)
		if err != nil {
			t.Fatalf("the page gets nothing: %v", err)
		}
		var readings map[string]any
		if err := json.Unmarshal(raw, &readings); err != nil {
			t.Fatal(err)
		}
		delete(readings, "sampledAt")
		delete(readings, "sampleAgeMillis")
		return readings
	}

	sample = sound()
	whole := shown(t)
	if len(whole) != 14 {
		t.Fatalf("sound readings became %v", whole)
	}
	for _, tc := range []struct {
		dropped string
		spoil   func(*model.NodeTelemetry)
	}{
		{"cpuPct", func(n *model.NodeTelemetry) { *n.CpuPct = math.NaN() }},
		{"cpuPct", func(n *model.NodeTelemetry) { *n.CpuPct = math.Inf(-1) }},
		{"load1", func(n *model.NodeTelemetry) { *n.Load1 = math.Inf(1) }},
		{"load5", func(n *model.NodeTelemetry) { *n.Load5 = math.NaN() }},
		{"load15", func(n *model.NodeTelemetry) { *n.Load15 = -1 }},
		{"tcpCount", func(n *model.NodeTelemetry) { *n.TCPCount = -1 }},
		{"udpCount", func(n *model.NodeTelemetry) { *n.UDPCount = math.MinInt32 }},
		{"physicalCores", func(n *model.NodeTelemetry) { *n.PhysicalCores = -2 }},
		{"logicalCores", func(n *model.NodeTelemetry) { *n.LogicalCores = -2 }},
		{"netUp", func(n *model.NodeTelemetry) { *n.NetUp = math.MaxUint64 }},
	} {
		t.Run(tc.dropped, func(t *testing.T) {
			sample = sound()
			tc.spoil(sample)
			want := maps.Clone(whole)
			delete(want, tc.dropped)
			if got := shown(t); !maps.Equal(got, want) {
				t.Errorf("the page shows %v, want all but %s", got, tc.dropped)
			}
		})
	}
}
