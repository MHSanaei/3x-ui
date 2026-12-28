package service

import (
	"cmp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// Every panel calls its first node n1. So the tag a node gives an inbound of its own node is also the tag
// this panel gives the node's inbound on the same port, once the plain tag is taken here.
func TestPanelTellsANodesInboundFromOneBelowIt(t *testing.T) {
	const ownTag, belowTag = "in-443-tcp", "n1-in-443-tcp"
	firstNode := 1
	own := identityInbound(ownTag, 443, "own", oursUUID, 700)
	below := identityInbound(belowTag, 443, "below", heldUUID, 50)
	below.NodeID, below.OriginNodeGuid = &firstNode, "below-guid"
	// Both serve one client, so nothing but the server tells them apart.
	below.Settings = own.Settings
	rename := func(ib *model.Inbound) { ib.Remark += "2" }
	drop := func(n *syncedNode, id int) {
		n.remote.mu.Lock()
		defer n.remote.mu.Unlock()
		delete(n.remote.rows, id)
	}
	const untouched = "1:in-443-tcp:443:own:700 2:n1-in-443-tcp:443:below:50"
	for _, tc := range []struct {
		name string
		// belowFirst lists the inbound from below the node before the node's own.
		belowFirst bool
		do         func(*syncedNode)
		wantNode   string
		wantPanel  string
	}{
		{name: "both are imported", wantNode: untouched, wantPanel: "own:700 below:50"},
		{
			name: "both are imported in the other order", belowFirst: true,
			wantNode: "1:n1-in-443-tcp:443:below:50 2:in-443-tcp:443:own:700", wantPanel: "below:50 own:700",
		},
		{
			name: "an edit of the node's own", do: func(n *syncedNode) { n.edit("own", rename) },
			wantNode: "1:in-443-tcp:443:own2:700 2:n1-in-443-tcp:443:below:50", wantPanel: "own2:700 below:50",
		},
		{
			name: "an edit of the one below", do: func(n *syncedNode) { n.edit("below", rename) },
			wantNode: "1:in-443-tcp:443:own:700 2:n1-in-443-tcp:443:below2:50", wantPanel: "own:700 below2:50",
		},
		{
			name: "edits of both while the node is away",
			do: func(n *syncedNode) {
				n.setStatus("offline")
				n.edit("own", rename)
				n.edit("below", rename)
				n.setStatus("online")
			},
			wantNode: "1:in-443-tcp:443:own2:700 2:n1-in-443-tcp:443:below2:50", wantPanel: "own2:700 below2:50",
		},
		{
			name: "the node's own is deleted here", do: func(n *syncedNode) { n.remove("own") },
			wantNode: "2:n1-in-443-tcp:443:below:50", wantPanel: "below:50",
		},
		{
			name: "the node's own is deleted here while the node is away",
			do: func(n *syncedNode) {
				n.setStatus("offline")
				n.remove("own")
				n.setStatus("online")
			},
			wantNode: "2:n1-in-443-tcp:443:below:50", wantPanel: "below:50",
		},
		{
			name: "the node's own is deleted here just after the node dropped it",
			do: func(n *syncedNode) {
				drop(n, 1)
				n.remove("own")
			},
			wantNode: "2:n1-in-443-tcp:443:below:50", wantPanel: "below:50",
		},
		{
			name: "the one below is deleted here", do: func(n *syncedNode) { n.remove("below") },
			wantNode: "1:in-443-tcp:443:own:700", wantPanel: "own:700",
		},
		{
			name: "the node drops its own", do: func(n *syncedNode) { drop(n, 1) },
			wantNode: "2:n1-in-443-tcp:443:below:50", wantPanel: "below:50",
		},
		{
			name: "the one below is gone", do: func(n *syncedNode) { drop(n, 2) },
			wantNode: "1:in-443-tcp:443:own:700", wantPanel: "own:700",
		},
		{
			name: "the node's own is edited here just after the node dropped it",
			do: func(n *syncedNode) {
				drop(n, 1)
				n.edit("own", rename)
			},
			wantNode: "2:n1-in-443-tcp:443:below:50 3:in-443-tcp:443:own2:0", wantPanel: "own2:0 below:50",
		},
		{
			name: "the one below is edited here just after it is gone",
			do: func(n *syncedNode) {
				drop(n, 2)
				n.edit("below", rename)
			},
			wantNode: "1:in-443-tcp:443:own:700", wantPanel: "own:700",
		},
		{
			name: "the one below goes while the node is away and an edit of it waits",
			do: func(n *syncedNode) {
				n.setStatus("offline")
				n.edit("below", rename)
				drop(n, 2)
				n.setStatus("online")
			},
			wantNode: "1:in-443-tcp:443:own:700", wantPanel: "own:700",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil)
			local := identityInbound(ownTag, 443, "local", privateUUID, 0)
			local.UserId = 1
			if err := database.GetDB().Create(&local).Error; err != nil {
				t.Fatal(err)
			}
			rows := []model.Inbound{own, below}
			if tc.belowFirst {
				rows = []model.Inbound{below, own}
			}
			n.remote.restore(3, rows...)
			n.sync()
			if tc.do != nil {
				tc.do(n)
				n.sync()
				n.sync()
			}
			if got := n.remote.state(); got != tc.wantNode {
				t.Errorf("node holds  %q\nwant        %q", got, tc.wantNode)
			}
			want := "443:local:0"
			for entry := range strings.FieldsSeq(tc.wantPanel) {
				want += " 443:" + entry
			}
			if got := n.panel(); got != want {
				t.Errorf("panel holds %q\nwant        %q", got, want)
			}
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node still waits for config")
			}
		})
	}
}

// Older builds stored the node's n<id>- tag as it was, which a push then stripped.
func TestPanelRenamesATagThatAnOlderBuildStored(t *testing.T) {
	firstNode := 1
	below := identityInbound("n1-in-443-tcp", 443, "other", heldUUID, 50)
	below.NodeID, below.OriginNodeGuid = &firstNode, "below-guid"
	for _, tc := range []struct {
		name  string
		other model.Inbound
		// pending is the inbound edited before the first sync of the new build; the node replaces a taken tag.
		pending  string
		wantNode string
	}{
		{"below the node", below, "", "1:in-443-tcp:443:own:700 2:n1-in-443-tcp:443:other2:50"},
		{"below the node, with an edit waiting", below, "other", "1:in-443-tcp:443:own:700 2:n1-in-443-tcp:443:other2:50"},
		{"of the node", identityInbound("n1-in-443-tcp", 8443, "other", heldUUID, 50), "", "1:in-443-tcp:443:own:700 2:n1-in-443-tcp:8443:other2:50"},
		{"of the node, with an edit waiting", identityInbound("n1-in-443-tcp", 8443, "other", heldUUID, 50), "other", "1:in-443-tcp:443:own:700 2:in-8443-tcp:8443:other2:50"},
		{"of the node, with an edit of the other waiting", identityInbound("n1-in-443-tcp", 8443, "other", heldUUID, 50), "own", "1:in-443-tcp:443:own2:700 2:in-8443-tcp:8443:other:50"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "own", oursUUID, 700), tc.other)
			row := n.row("other")
			for _, stored := range []any{&model.Inbound{}, &model.NodeInboundLink{}} {
				if err := database.GetDB().Model(stored).Where("tag = ?", row.Tag).Update("tag", "n1-in-443-tcp").Error; err != nil {
					t.Fatal(err)
				}
			}
			if tc.pending == "" {
				n.sync()
				if got := n.row("other"); got.Id != row.Id || got.Tag != "n1-n1-in-443-tcp" {
					t.Fatalf("inbound %d has the tag %q, want %d with n1-n1-in-443-tcp", got.Id, got.Tag, row.Id)
				}
			}
			n.edit(cmp.Or(tc.pending, "other"), func(ib *model.Inbound) { ib.Remark += "2" })
			n.sync()
			n.sync()
			if got := n.remote.state(); got != tc.wantNode {
				t.Errorf("node holds  %q\nwant        %q", got, tc.wantNode)
			}
		})
	}
}

// The inbound from below the node has the plain tag there, so a new one of the node needs another.
func TestNodeInboundGetsATagThatIsFreeOnTheNode(t *testing.T) {
	firstNode := 1
	below := identityInbound("in-443-tcp", 443, "below", heldUUID, 50)
	below.NodeID, below.OriginNodeGuid = &firstNode, "below-guid"
	n := newSyncedNode(t, "all", nil, below)
	n.add("own", 443, oursUUID)
	n.sync()
	// Under the tag the node would have to replace, only the reconcile could find the inbound again.
	if got := n.row("own").Tag; got != "n1-in-443-tcp-2" {
		t.Errorf("the panel calls it %q, want n1-in-443-tcp-2", got)
	}
	if got, want := n.remote.state(), "1:in-443-tcp:443:below:50 2:in-443-tcp-2:443:own:0"; got != want {
		t.Errorf("node holds  %q\nwant        %q", got, want)
	}
	if got, want := n.panel(), "443:below:50 443:own:0"; got != want {
		t.Errorf("panel holds %q\nwant        %q", got, want)
	}
	if reloadNode(t, n.node.Id).ConfigDirty {
		t.Error("the node still waits for config")
	}
}

// The node carries the inbound of a server below it; it neither lost one of its own nor runs this one.
func TestPanelLeavesInboundsBelowANodeToTheirServer(t *testing.T) {
	firstNode := 1
	own := identityInbound("in-443-tcp", 443, "own", oursUUID, 700)
	below := identityInbound("below-custom", 443, "below", heldUUID, 50)
	below.NodeID, below.OriginNodeGuid, below.Settings = &firstNode, "below-guid", own.Settings
	twin := below
	twin.Tag = "n1-in-443-tcp"
	lone := identityInbound("in-8443-tcp", 8443, "lone", heldUUID, 50)
	lone.NodeID, lone.OriginNodeGuid = &firstNode, "below-guid"
	away := func(change func(*syncedNode)) func(*syncedNode) {
		return func(n *syncedNode) {
			n.setStatus("offline")
			change(n)
			n.setStatus("online")
		}
	}
	gone := func(id int) func(*syncedNode) {
		return func(n *syncedNode) {
			n.remote.mu.Lock()
			defer n.remote.mu.Unlock()
			delete(n.remote.rows, id)
		}
	}
	rename := func(remark string) func(*syncedNode) {
		return func(n *syncedNode) { n.edit(remark, func(ib *model.Inbound) { ib.Remark += "2" }) }
	}
	reinstalled := func(rows ...model.Inbound) func(*syncedNode) {
		return func(n *syncedNode) {
			n.remote.restore(len(rows)+1, rows...)
			n.remote.guid = "reinstalled-guid"
			patch := HeartbeatPatch{Status: "online", LastHeartbeat: time.Now().Unix(), Guid: n.remote.guid}
			if updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(n.t.Context(), reloadNode(n.t, n.node.Id), patch); err != nil || !updated {
				n.t.Fatalf("heartbeat of the reinstalled node: updated=%t %v", updated, err)
			}
		}
	}
	for _, tc := range []struct {
		name                string
		mode                string
		rows                []model.Inbound
		do                  []func(*syncedNode)
		wantNode, wantPanel string
		oldCatalog          bool
		// replaced says that the panel's inbound of the node must not live on as the one below it.
		replaced bool
	}{
		{
			name: "one that is gone is not made on the node by an edit", mode: "all", rows: []model.Inbound{own, lone},
			do:       []func(*syncedNode){gone(2), rename("lone")},
			wantNode: "1:in-443-tcp:443:own:700", wantPanel: "443:own:700",
		},
		{
			name: "one that is gone is not made on the node by an edit that waited", mode: "all", rows: []model.Inbound{own, lone},
			do:       []func(*syncedNode){gone(2), away(rename("lone"))},
			wantNode: "1:in-443-tcp:443:own:700", wantPanel: "443:own:700",
		},
		{
			name: "one that was deleted while the node was away goes there too", mode: "all", rows: []model.Inbound{own, lone},
			do:       []func(*syncedNode){away(func(n *syncedNode) { n.remove("lone") })},
			wantNode: "1:in-443-tcp:443:own:700", wantPanel: "443:own:700",
		},
		{
			name: "one is not made on a node that was reinstalled", mode: "all", rows: []model.Inbound{own, lone},
			do:       []func(*syncedNode){reinstalled()},
			wantNode: "1:in-443-tcp:443:own:0", wantPanel: "443:own:0",
		},
		{
			name: "one is known again when a reinstalled node has its server back", mode: "all", rows: []model.Inbound{own, lone},
			do:       []func(*syncedNode){reinstalled(lone)},
			wantNode: "1:in-8443-tcp:8443:lone:50 2:in-443-tcp:443:own:0", wantPanel: "443:own:0 8443:lone:50",
		},
		{
			name: "deleted ones go from a node that moved to a new server", mode: "all", rows: []model.Inbound{own, lone},
			do: []func(*syncedNode){func(n *syncedNode) {
				n.setStatus("offline")
				n.remove("lone")
				n.remove("own")
			}, reinstalled(own, lone)},
			wantNode: "", wantPanel: "",
		},
		{
			name: "one with the same client is not taken for a deleted one", mode: "selected", rows: []model.Inbound{own, below},
			do:       []func(*syncedNode){gone(1), away(func(n *syncedNode) { n.remove("own") })},
			wantNode: "2:below-custom:443:below:50", wantPanel: "",
		},
		{
			name: "one with the same client on a node of an older build is not taken for a deleted one", mode: "selected",
			rows: []model.Inbound{own, below}, oldCatalog: true,
			do:       []func(*syncedNode){gone(1), away(func(n *syncedNode) { n.remove("own") })},
			wantNode: "2:below-custom:443:below:50", wantPanel: "",
		},
		{
			name: "one with the same client is not taken for one the node lost", mode: "selected", rows: []model.Inbound{own, below},
			do:       []func(*syncedNode){func(n *syncedNode) { n.remote.restore(2, below) }, away(rename("own"))},
			wantNode: "1:below-custom:443:below:50 2:in-443-tcp:443:own2:0", wantPanel: "443:own2:0",
		},
		{
			name: "one that comes later is imported too", mode: "all", rows: []model.Inbound{own},
			do:       []func(*syncedNode){func(n *syncedNode) { n.remote.restore(3, own, twin) }},
			wantNode: "1:in-443-tcp:443:own:700 2:n1-in-443-tcp:443:below:50", wantPanel: "443:own:700 443:below:50",
		},
		{
			name: "one that comes as the node's own goes is another inbound", mode: "all", rows: []model.Inbound{own},
			do:       []func(*syncedNode){func(n *syncedNode) { n.remote.restore(3, twin, twin) }, gone(1)},
			wantNode: "2:n1-in-443-tcp:443:below:50", wantPanel: "443:below:50", replaced: true,
		},
		{
			name: "one that has the id the node's own had is another inbound", mode: "all", rows: []model.Inbound{own},
			do:       []func(*syncedNode){func(n *syncedNode) { n.remote.restore(2, below) }},
			wantNode: "1:below-custom:443:below:50", wantPanel: "443:below:50", replaced: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, tc.mode, []string{"in-443-tcp"}, tc.rows...)
			was := n.row("own").Id
			n.remote.oldCatalog = tc.oldCatalog
			for _, do := range tc.do {
				do(n)
			}
			n.sync()
			n.sync()
			if got := n.remote.state(); got != tc.wantNode {
				t.Errorf("node holds  %q\nwant        %q", got, tc.wantNode)
			}
			if got := n.panel(); got != tc.wantPanel {
				t.Errorf("panel holds %q\nwant        %q", got, tc.wantPanel)
			}
			if tc.replaced && n.row("below").Id == was {
				t.Error("the inbound below the node took over the node's own")
			}
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node still waits for config")
			}
		})
	}
}

func TestPanelKeepsATagOfTheNodeThatLooksLikeItsOwn(t *testing.T) {
	n := newSyncedNode(t, "all", nil, identityInbound("n1-custom", 443, "own", oursUUID, 700))
	n.edit("own", func(ib *model.Inbound) { ib.Remark = "own2" })
	n.sync()
	if got, want := n.remote.state(), "1:n1-custom:443:own2:700"; got != want {
		t.Errorf("node holds  %q\nwant        %q", got, want)
	}
}

func TestPairFindsInboundsUnderTagsOfOlderBuilds(t *testing.T) {
	links := nodeInboundLinks{node: model.Node{Id: 1, Guid: "owner-guid"}, prefix: "n1-"}
	for _, tc := range []struct{ name, panel, node string }{
		{"the node kept the pushed form", "n1-in-443-tcp", "n1-in-443-tcp"},
		{"only the node has the form", "in-443-tcp", "n1-in-443-tcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			central := []model.Inbound{{Id: 4, Tag: tc.panel, OriginNodeGuid: "owner-guid"}}
			got := links.pair(central, []*model.Inbound{{Id: 9, Tag: tc.node, OriginNodeGuid: "owner-guid"}})[tc.node]
			if got != &central[0] {
				t.Fatalf("%q on the node is %+v, want the panel's %q", tc.node, got, tc.panel)
			}
		})
	}
}

// A node learns late, or anew, which server runs an inbound; it can also move one to another server itself.
func TestPanelKeepsAnInboundWhoseServerChanges(t *testing.T) {
	firstNode := 1
	runsOn := func(guid string) func(*syncedNode) {
		return func(n *syncedNode) {
			n.remote.change(2, func(ib *model.Inbound) { ib.NodeID, ib.OriginNodeGuid = &firstNode, guid })
		}
	}
	away := func(steps ...func(*syncedNode)) []func(*syncedNode) {
		steps = append([]func(*syncedNode){func(n *syncedNode) { n.setStatus("offline") }}, steps...)
		return append(steps, func(n *syncedNode) { n.setStatus("online") })
	}
	edit := func(n *syncedNode) { n.edit("lone", func(ib *model.Inbound) { ib.Remark = "lone2" }) }
	for _, tc := range []struct {
		name, from string
		do         []func(*syncedNode)
		want       string
	}{
		{"it is told later", "", []func(*syncedNode){runsOn("below-guid")}, "lone"},
		{"it gets a new GUID", "below-guid", []func(*syncedNode){runsOn(""), (*syncedNode).sync, runsOn("below-new")}, "lone"},
		{"the node moves it there", "owner-guid", []func(*syncedNode){runsOn("below-guid")}, "lone"},
		{"an edit waits meanwhile", "", away(edit, runsOn("below-guid")), "lone2"},
		{"it is deleted meanwhile", "", away(func(n *syncedNode) { n.remove("lone") }, runsOn("below-guid")), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lone := identityInbound("in-8443-tcp", 8443, "lone", heldUUID, 50)
			lone.NodeID, lone.OriginNodeGuid = &firstNode, tc.from
			n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "own", oursUUID, 700), lone)
			was := n.row("lone").Id
			for _, do := range tc.do {
				do(n)
			}
			n.sync()
			n.sync()
			wantNode, wantPanel := "1:in-443-tcp:443:own:700", "443:own:700"
			if tc.want != "" {
				wantNode, wantPanel = wantNode+" 2:in-8443-tcp:8443:"+tc.want+":50", wantPanel+" 8443:"+tc.want+":50"
				if now := n.row(tc.want).Id; now != was {
					t.Errorf("the panel's inbound %d was replaced by %d, and its hosts are gone", was, now)
				}
			}
			if got := n.remote.state(); got != wantNode {
				t.Errorf("node holds  %q\nwant        %q", got, wantNode)
			}
			if got := n.panel(); got != wantPanel {
				t.Errorf("panel holds %q\nwant        %q", got, wantPanel)
			}
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node still waits for config")
			}
		})
	}
}

// A panel tells its own master where an inbound runs before the node it made it for has taken it: without a
// server it would pass for one of the panel's own, and its port for one in use there.
func TestPanelNamesTheServerOfAnInboundItsNodeHasNotTaken(t *testing.T) {
	n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "own", oursUUID, 700))
	n.setStatus("offline")
	n.add("late", 9443, heldUUID)
	if stored := n.row("late"); stored.KnownToNode() {
		t.Fatalf("the inbound is already the node's: %+v", stored)
	}
	late := n.row("late").Id
	first, err := n.svc.GetNodeTrafficSnapshotWithMode(t.Context(), 1, "", "0", false, runtime.SnapshotStructureModePartsV1)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		origin func() (string, error)
	}{
		{"snapshot", func() (string, error) {
			snap, err := n.svc.GetNodeTrafficSnapshotWithMode(t.Context(), 1, "", "", false, "")
			if err != nil {
				return "", err
			}
			at := slices.IndexFunc(snap.Structure.Inbounds, func(ib *model.Inbound) bool { return ib.Id == late })
			return snap.Structure.Inbounds[at].OriginNodeGuid, nil
		}},
		{"snapshot in parts", func() (string, error) {
			refs := first.Structure.InboundRefs
			at := slices.IndexFunc(refs, func(ref runtime.NodeSnapshotInboundRef) bool { return ref.ID == late })
			ib, err := n.svc.GetNodeTrafficSnapshotPart(t.Context(), 1, late, refs[at].Token)
			if err != nil {
				return "", err
			}
			return ib.OriginNodeGuid, nil
		}},
		{"list", func() (string, error) {
			inbounds, err := n.svc.GetInbounds(1)
			if err != nil {
				return "", err
			}
			at := slices.IndexFunc(inbounds, func(ib *model.Inbound) bool { return ib.Id == late })
			return inbounds[at].OriginNodeGuid, nil
		}},
		{"catalog", func() (string, error) {
			catalog, err := n.svc.GetInboundCatalog(1)
			if err != nil {
				return "", err
			}
			at := slices.IndexFunc(catalog, func(ib runtime.RemoteInboundOption) bool { return ib.Id == late })
			return catalog[at].OriginNodeGuid, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := tc.origin(); err != nil || got != "owner-guid" {
				t.Errorf("the inbound runs on %q (%v), want %q", got, err, "owner-guid")
			}
		})
	}
}

// An exported inbound names the server it ran on. Imported, it is a new one that its node does not have yet.
func TestImportedInboundIsNewToItsNode(t *testing.T) {
	for _, tc := range []struct{ name, ranOn string }{
		{"exported from this panel", "this-panel"},
		{"exported from this node", "owner-guid"},
		{"exported from a server below a node", "below-guid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "own", oursUUID, 700))
			n.setStatus("offline")
			imported := identityInbound("", 9443, "imported", heldUUID, 0)
			imported.Enable, imported.NodeID, imported.OriginNodeGuid = true, &n.node.Id, tc.ranOn
			if _, _, err := n.svc.AddInbound(&imported); err != nil {
				t.Fatal(err)
			}
			n.setStatus("online")
			n.sync()
			n.sync()
			if got, want := n.remote.state(), "1:in-443-tcp:443:own:700 2:in-9443-tcp:9443:imported:0"; got != want {
				t.Errorf("node holds  %q\nwant        %q", got, want)
			}
			if got, want := n.panel(), "443:own:700 9443:imported:0"; got != want {
				t.Errorf("panel holds %q\nwant        %q", got, want)
			}
		})
	}
}

// A node without a GUID is node:<id> to its panel, so node 1 of our node 1 has the key we would give that
// node itself. Its inbounds use other ports than the node's, and older builds stored the key as it came.
func TestPanelTellsANodeFromTheNodeOfThatNumberBelowIt(t *testing.T) {
	firstNode := 1
	for _, tc := range []struct {
		name  string
		steps func(n *syncedNode)
	}{
		{"new", func(*syncedNode) {}},
		{"stored by an older build", func(n *syncedNode) {
			db := database.GetDB()
			if err := db.Model(&model.Inbound{}).Where("remark = ?", "below").UpdateColumn("origin_node_guid", "node:1").Error; err != nil {
				n.t.Fatal(err)
			}
			if err := db.Where("1 = 1").Delete(&model.NodeInboundLink{}).Error; err != nil {
				n.t.Fatal(err)
			}
			n.sync()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := identityInbound("in-443-tcp", 443, "own", oursUUID, 700)
			below := identityInbound("n1-in-443-tcp", 443, "below", heldUUID, 50)
			below.NodeID, below.OriginNodeGuid = &firstNode, "node:1"
			n := newSyncedNode(t, "all", nil, own, below)
			if n.node.Id != firstNode {
				t.Fatalf("the node is number %d here, want %d", n.node.Id, firstNode)
			}
			was := n.row("below").Id
			tc.steps(n)
			n.edit("own", func(ib *model.Inbound) { ib.Remark = "own2" })
			n.sync()
			if got, want := n.remote.state(), "1:in-443-tcp:443:own2:700 2:n1-in-443-tcp:443:below:50"; got != want {
				t.Errorf("node holds  %q\nwant        %q", got, want)
			}
			if got, want := n.panel(), "443:own2:700 443:below:50"; got != want {
				t.Errorf("panel holds %q\nwant        %q", got, want)
			}
			if now := n.row("below"); now.Id != was || now.OriginNodeGuid != "node:1/node:1" {
				t.Errorf("the lower inbound is row %d on %q, want row %d on the lower server", now.Id, now.OriginNodeGuid, was)
			}
		})
	}
}
