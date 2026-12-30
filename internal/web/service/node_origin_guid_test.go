package service

import (
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func assertStringSet(t *testing.T, label string, got, want []string) {
	t.Helper()
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	slices.Sort(g)
	slices.Sort(w)
	if !slices.Equal(g, w) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

// #4983: a synced inbound's OriginNodeGuid must point at the panel that
// physically hosts it. A node's own local inbound (empty origin in its
// snapshot) is attributed to the node's own GUID; an inbound the node forwards
// from its own sub-node (non-empty origin) keeps that deeper GUID across the
// hop — so a chained Node1->Node2->Node3 attributes Node3's inbounds to Node3.
func TestSetRemoteTraffic_AttributesOriginNodeGuid(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()

	const nodeID = 1
	if err := db.Create(&model.Node{
		Id:       nodeID,
		Name:     "node2",
		Address:  "10.0.0.2",
		Port:     2053,
		ApiToken: "t",
		Guid:     "node2-guid",
	}).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	snap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{
			{ // node2's own local inbound — reports no origin
				Tag:      "in-443-tcp",
				Enable:   true,
				Port:     443,
				Protocol: model.VLESS,
				Settings: `{"clients":[]}`,
			},
			{ // forwarded from node2's sub-node (node3) — carries node3's guid
				Tag:            "in-8443-tcp",
				Enable:         true,
				Port:           8443,
				Protocol:       model.VLESS,
				Settings:       `{"clients":[]}`,
				OriginNodeGuid: "node3-guid",
			},
		},
	}

	svc := InboundService{}
	if _, err := svc.setRemoteTrafficLocked(nodeID, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	origin := func(tag string) string {
		var ib model.Inbound
		if err := db.Where("tag = ?", tag).First(&ib).Error; err != nil {
			t.Fatalf("load inbound %q: %v", tag, err)
		}
		return ib.OriginNodeGuid
	}

	if og := origin("in-443-tcp"); og != "node2-guid" {
		t.Fatalf("local inbound origin = %q, want node2-guid (the node's own GUID)", og)
	}
	if og := origin("in-8443-tcp"); og != "node3-guid" {
		t.Fatalf("forwarded inbound origin = %q, want node3-guid (kept across the hop)", og)
	}
}

// A cloned node reports its OWN inbound with its own (duplicated) panelGuid as
// the origin. That must be remapped to the node-unique key, not stored verbatim
// — otherwise origin_node_guid keeps the shared GUID while online is keyed by
// the node-unique key, and the inbound page reads an empty bucket (shows
// offline). A genuinely forwarded sub-node GUID is still kept across the hop.
func TestSetRemoteTraffic_RemapsClonedNodeOwnGuidOrigin(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()

	// Two nodes share one panelGuid (cloned servers).
	for _, n := range []*model.Node{
		{Id: 1, Name: "a", Address: "10.0.0.1", Port: 2053, ApiToken: "t", Guid: "dup"},
		{Id: 2, Name: "b", Address: "10.0.0.2", Port: 2053, ApiToken: "t", Guid: "dup"},
	} {
		if err := db.Create(n).Error; err != nil {
			t.Fatalf("create node %s: %v", n.Name, err)
		}
	}

	snap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{
			{ // node 1's OWN inbound, reporting its own (shared) panelGuid as origin
				Tag:            "own-443-tcp",
				Enable:         true,
				Port:           443,
				Protocol:       model.VLESS,
				Settings:       `{"clients":[]}`,
				OriginNodeGuid: "dup",
			},
			{ // forwarded from a sub-node with a distinct guid — kept across the hop
				Tag:            "fwd-8443-tcp",
				Enable:         true,
				Port:           8443,
				Protocol:       model.VLESS,
				Settings:       `{"clients":[]}`,
				OriginNodeGuid: "child-guid",
			},
		},
	}

	svc := InboundService{}
	if _, err := svc.setRemoteTrafficLocked(1, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	origin := func(tag string) string {
		var ib model.Inbound
		if err := db.Where("tag = ?", tag).First(&ib).Error; err != nil {
			t.Fatalf("load inbound %q: %v", tag, err)
		}
		return ib.OriginNodeGuid
	}

	if og := origin("own-443-tcp"); og != "node:1" {
		t.Fatalf("cloned node's own inbound origin = %q, want node:1 (remapped from shared GUID)", og)
	}
	if og := origin("fwd-8443-tcp"); og != "child-guid" {
		t.Fatalf("forwarded inbound origin = %q, want child-guid (kept across the hop)", og)
	}
}

func TestSetRemoteTraffic_RemapsActiveInboundTreeAndCentralTags(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("online_remap")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupConflictDB(t)
	db := database.GetDB()

	previousProcess, previousResult := xrayState.snapshot()
	process := xray.NewTestProcess(nil, "")
	xrayState.replace(process)
	t.Cleanup(func() {
		xrayState.mu.Lock()
		xrayState.process = previousProcess
		xrayState.result = previousResult
		xrayState.mu.Unlock()
	})

	// Force the remote inbound to be adopted with an n1- prefix on the master:
	// the active-inbound tree still arrives with the node-local tag.
	if err := db.Create(&model.Inbound{
		Tag: "shared-tag", Enable: true, Port: 1000, Protocol: model.VLESS, Settings: `{"clients":[]}`,
	}).Error; err != nil {
		t.Fatalf("create local conflicting inbound: %v", err)
	}

	// Two cloned nodes share the same panelGuid, so the node's own active tags
	// must be keyed by node:1 instead of the duplicated GUID.
	for _, n := range []*model.Node{
		{Id: 1, Name: "a", Address: "10.0.0.1", Port: 2053, ApiToken: "t", Guid: "dup"},
		{Id: 2, Name: "b", Address: "10.0.0.2", Port: 2053, ApiToken: "t", Guid: "dup"},
	} {
		if err := db.Create(n).Error; err != nil {
			t.Fatalf("create node %s: %v", n.Name, err)
		}
	}

	reporter := xray.NewTestProcess(nil, "")
	reporter.RefreshLocalOnline([]string{"online@example.test"}, []string{"shared-tag"}, 1_000, 20_000)
	_, tags := reporter.LocalOnlineSnapshot(1_000, 20_000)
	// Older relays discard empty active tags when normalizing and forwarding a subtree.
	tags = slices.DeleteFunc(tags, func(tag string) bool { return tag == "" })

	snap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{{
			Tag:      "shared-tag",
			Enable:   true,
			Port:     8443,
			Protocol: model.VLESS,
			Settings: `{"clients":[]}`,
		}},
		ActiveInboundTree: map[string][]string{
			"dup": tags,
		},
	}

	svc := InboundService{}
	if _, err := svc.setRemoteTrafficLocked(1, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	merged := process.GetMergedActiveInboundTrees()
	assertStringSet(t, "active node:1", merged["node:1"], []string{"n1-shared-tag", xray.PartialInboundActivityTag})
	if _, ok := merged["dup"]; ok {
		t.Fatalf("cloned active-inbound subtree must not stay under shared GUID: %v", merged)
	}
}

func TestSetRemoteTraffic_NormalizesForwardedActiveInboundSubtreeTags(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()

	previousProcess, previousResult := xrayState.snapshot()
	process := xray.NewTestProcess(nil, "")
	xrayState.replace(process)
	t.Cleanup(func() {
		xrayState.mu.Lock()
		xrayState.process = previousProcess
		xrayState.result = previousResult
		xrayState.mu.Unlock()
	})

	for _, tag := range []string{"own-tag", "child-tag"} {
		if err := db.Create(&model.Inbound{
			Tag: tag, Enable: true, Port: 1000, Protocol: model.VLESS, Settings: `{"clients":[]}`,
		}).Error; err != nil {
			t.Fatalf("create local conflicting inbound %q: %v", tag, err)
		}
	}
	if err := db.Create(&model.Node{
		Id: 1, Name: "node2", Address: "10.0.0.2", Port: 2053, ApiToken: "t", Guid: "node2-guid",
	}).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	snap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{
			{
				Tag:      "own-tag",
				Enable:   true,
				Port:     8443,
				Protocol: model.VLESS,
				Settings: `{"clients":[]}`,
			},
			{
				Tag:            "child-tag",
				Enable:         true,
				Port:           9443,
				Protocol:       model.VLESS,
				Settings:       `{"clients":[]}`,
				OriginNodeGuid: "child-guid",
			},
		},
		ActiveInboundTree: map[string][]string{
			"node2-guid": {"own-tag"},
			"child-guid": {"child-tag"},
		},
	}

	svc := InboundService{}
	if _, err := svc.setRemoteTrafficLocked(1, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	merged := process.GetMergedActiveInboundTrees()
	assertStringSet(t, "direct node active tags", merged["node2-guid"], []string{"n1-own-tag"})
	assertStringSet(t, "forwarded child active tags", merged["child-guid"], []string{"n1-child-tag"})
}

func TestSetRemoteTraffic_DropsForeignActiveInboundGuid(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()

	previousProcess, previousResult := xrayState.snapshot()
	process := xray.NewTestProcess(nil, "")
	xrayState.replace(process)
	t.Cleanup(func() {
		xrayState.mu.Lock()
		xrayState.process = previousProcess
		xrayState.result = previousResult
		xrayState.mu.Unlock()
	})

	for _, n := range []*model.Node{
		{Id: 1, Name: "node-a", Address: "10.0.0.1", Port: 2053, ApiToken: "t", Guid: "node-a-guid"},
		{Id: 2, Name: "node-b", Address: "10.0.0.2", Port: 2053, ApiToken: "t", Guid: "node-b-guid"},
	} {
		if err := db.Create(n).Error; err != nil {
			t.Fatalf("create node %s: %v", n.Name, err)
		}
	}

	snap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{{
			Tag:      "own-tag",
			Enable:   true,
			Port:     8443,
			Protocol: model.VLESS,
			Settings: `{"clients":[]}`,
		}},
		ActiveInboundTree: map[string][]string{
			"node-a-guid": {"own-tag"},
			"node-b-guid": {"foreign-tag"},
		},
	}

	svc := InboundService{}
	if _, err := svc.setRemoteTrafficLocked(1, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	merged := process.GetMergedActiveInboundTrees()
	assertStringSet(t, "own active tags", merged["node-a-guid"], []string{"own-tag"})
	if _, ok := merged["node-b-guid"]; ok {
		t.Fatalf("foreign active-inbound subtree should be ignored: %v", merged)
	}
}

// A node mid-restart can return an empty inbound list with success=true. The
// sync must NOT treat that as "delete all my inbounds" — otherwise a blip wipes
// the node's central inbounds and every client on them (what happened to the
// Germany node: 0 clients but still online).
func TestSetRemoteTraffic_EmptySnapshotKeepsCentralInbounds(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()

	const nodeID = 1
	if err := db.Create(&model.Node{
		Id: nodeID, Name: "n", Address: "10.0.0.1", Port: 2053, ApiToken: "t", Guid: "g",
	}).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	nidPtr := nodeID
	if err := db.Create(&model.Inbound{
		UserId: 1, NodeID: &nidPtr, Tag: "remote-in", Enable: true,
		Port: 443, Protocol: model.VLESS, Settings: `{"clients":[]}`,
	}).Error; err != nil {
		t.Fatalf("create central inbound: %v", err)
	}

	// Empty snapshot — the node reported no inbounds this cycle.
	svc := InboundService{}
	if _, err := svc.setRemoteTrafficLocked(nodeID, &runtime.TrafficSnapshot{}, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	var count int64
	if err := db.Model(&model.Inbound{}).Where("tag = ?", "remote-in").Count(&count).Error; err != nil {
		t.Fatalf("count inbounds: %v", err)
	}
	if count != 1 {
		t.Fatalf("empty snapshot must not delete the central inbound; got count = %d", count)
	}
}

func TestSetRemoteTraffic_PreservesLocalShareAddressStrategy(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()

	const nodeID = 1
	if err := db.Create(&model.Node{
		Id:       nodeID,
		Name:     "node2",
		Address:  "10.0.0.2",
		Port:     2053,
		ApiToken: "t",
		Guid:     "node2-guid",
	}).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	nodeIDPtr := nodeID
	if err := db.Create(&model.Inbound{
		UserId:            1,
		NodeID:            &nodeIDPtr,
		Tag:               "remote-in",
		Enable:            true,
		Port:              443,
		Protocol:          model.VLESS,
		Settings:          `{"clients":[]}`,
		ShareAddrStrategy: "custom",
		ShareAddr:         "edge.example.com",
	}).Error; err != nil {
		t.Fatalf("create central inbound: %v", err)
	}

	snap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{{
			Tag:      "remote-in",
			Enable:   true,
			Port:     8443,
			Protocol: model.VLESS,
			Settings: `{"clients":[]}`,
		}},
	}

	svc := InboundService{}
	if _, err := svc.setRemoteTrafficLocked(nodeID, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	var ib model.Inbound
	if err := db.Where("tag = ?", "remote-in").First(&ib).Error; err != nil {
		t.Fatalf("load inbound: %v", err)
	}
	if ib.ShareAddrStrategy != "custom" || ib.ShareAddr != "edge.example.com" {
		t.Fatalf("share address fields were overwritten: strategy=%q addr=%q", ib.ShareAddrStrategy, ib.ShareAddr)
	}
	if ib.Port != 8443 {
		t.Fatalf("sync should still update regular remote fields; port = %d, want 8443", ib.Port)
	}
}

// The links of an inbound have to name the address its admin chose, on whichever panel that was.
func TestShareAddressOfANodeInbound(t *testing.T) {
	type address struct{ strategy, addr string }
	for _, tc := range []struct {
		name string
		// panel is what this panel has for an inbound it knows already; reported is what the node says.
		panel    *address
		reported address
		want     address
	}{
		{"new with one of its own", nil, address{"custom", " Remote.example.com "}, address{"custom", "Remote.example.com"}},
		{"new with its listener's", nil, address{"listen", ""}, address{"listen", ""}},
		{"new without one", nil, address{"", ""}, address{"node", ""}},
		{"new with one no link can carry", nil, address{"custom", "https://remote.example.com/x"}, address{"node", ""}},
		{"set on the node later", &address{"node", ""}, address{"custom", "remote.example.com"}, address{"custom", "remote.example.com"}},
		{"set here on a node that never took it", &address{"custom", "here.example.com"}, address{"node", ""}, address{"custom", "here.example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			db := database.GetDB()
			node := &model.Node{Id: 1, Name: "node2", Address: "10.0.0.2", Port: 2053, ApiToken: "t", Guid: "node2-guid"}
			if err := db.Create(node).Error; err != nil {
				t.Fatalf("create node: %v", err)
			}
			inbound := model.Inbound{Tag: "remote-in", Enable: true, Port: 8443, Protocol: model.VLESS, Settings: `{"clients":[]}`, TrafficReset: "never", TrafficResetDay: 1}
			if tc.panel != nil {
				known := inbound
				known.UserId, known.NodeID, known.OriginNodeGuid = 1, &node.Id, node.Guid
				known.ShareAddrStrategy, known.ShareAddr = tc.panel.strategy, tc.panel.addr
				if err := db.Create(&known).Error; err != nil {
					t.Fatal(err)
				}
			}
			inbound.ShareAddrStrategy, inbound.ShareAddr = tc.reported.strategy, tc.reported.addr
			if _, err := (&InboundService{}).setRemoteTrafficLocked(node.Id, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&inbound}}, false, false); err != nil {
				t.Fatalf("setRemoteTrafficLocked: %v", err)
			}
			var stored model.Inbound
			if err := db.Where("tag = ?", "remote-in").First(&stored).Error; err != nil {
				t.Fatalf("load inbound: %v", err)
			}
			if got := (address{stored.ShareAddrStrategy, stored.ShareAddr}); got != tc.want {
				t.Fatalf("share address = %q, want %q", got, tc.want)
			}
		})
	}
}

// An origin GUID is copied into the inbound row and its index; one a node forwards over
// the GUID bound is attributed to the reporting node instead of being stored.
func TestSetRemoteTraffic_RefusesAnOversizedForwardedOrigin(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	if err := db.Create(&model.Node{Id: 1, Name: "node2", Address: "10.0.0.2", Port: 2053, ApiToken: "t", Guid: "node2-guid"}).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{
		Tag: "in-443-tcp", Enable: true, Port: 443, Protocol: model.VLESS, Settings: `{"clients":[]}`,
		OriginNodeGuid: strings.Repeat("g", maxPanelGuidLen+1),
	}}}
	if _, err := (&InboundService{}).setRemoteTrafficLocked(1, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}
	var ib model.Inbound
	if err := db.Where("tag = ?", "in-443-tcp").First(&ib).Error; err != nil || ib.OriginNodeGuid != "node2-guid" {
		t.Fatalf("origin = %d bytes (%v), want the reporting node's GUID", len(ib.OriginNodeGuid), err)
	}
}

// A single-inbound read must carry the same read-time origin GUID as the list
// endpoints; without it the page loses online attribution after edit hydration.
func TestGetInboundDetail_AnnotatesLocalOriginGuid(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	selfGuid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		t.Fatalf("GetPanelGuid: %v", err)
	}
	local := &model.Inbound{
		Tag: "local", Enable: true, Port: 443, Protocol: model.VLESS, Settings: `{"clients":[]}`,
	}
	if err := db.Create(local).Error; err != nil {
		t.Fatalf("create local inbound: %v", err)
	}
	remote := &model.Inbound{
		Tag: "remote", Enable: true, Port: 8443, Protocol: model.VLESS, Settings: `{"clients":[]}`,
		OriginNodeGuid: "node2-guid",
	}
	if err := db.Create(remote).Error; err != nil {
		t.Fatalf("create remote inbound: %v", err)
	}
	svc := &InboundService{}
	for _, tc := range []struct {
		name string
		id   int
		want string
	}{
		{"local", local.Id, selfGuid},
		{"remote", remote.Id, "node2-guid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail, err := svc.GetInboundDetail(tc.id)
			if err != nil {
				t.Fatalf("GetInboundDetail: %v", err)
			}
			if detail.OriginNodeGuid != tc.want {
				t.Fatalf("OriginNodeGuid = %q, want %q", detail.OriginNodeGuid, tc.want)
			}
		})
	}
}
