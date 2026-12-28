package service

import (
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A "selected" node also lists the inbounds of its own nodes, under tags that can look like the panel's name
// for one of its own, and on the same ports.
func TestSelectionIsAboutTheNodesOwnTags(t *testing.T) {
	const thirdUUID = "22222222-2222-4222-8222-222222222222"
	below := func(tag, remark, uuid, server string, up int64) model.Inbound {
		ib := identityInbound(tag, 443, remark, uuid, up)
		ib.NodeID, ib.OriginNodeGuid = new(1), server
		return ib
	}
	own := identityInbound("in-443-tcp", 443, "own", oursUUID, 700)
	other := identityInbound("in-9000-tcp", 9000, "other", thirdUUID, 1)
	lower := below("n1-in-443-tcp", "lower", heldUUID, "below-a", 50)
	drop := func(id int) func(*syncedNode) {
		return func(n *syncedNode) {
			n.remote.mu.Lock()
			defer n.remote.mu.Unlock()
			delete(n.remote.rows, id)
		}
	}
	// An older build stored the tag as the node has it, or added its own prefix to it.
	store := func(n *syncedNode, remark, tag string) {
		id := n.row(remark).Id
		if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", id).Update("tag", tag).Error; err != nil {
			n.t.Fatal(err)
		}
		if err := database.GetDB().Model(&model.NodeInboundLink{}).Where("inbound_id = ?", id).Update("tag", tag).Error; err != nil {
			n.t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name     string
		selected []string
		rows     []model.Inbound
		do       func(*syncedNode)
		want     string
		wantTags []string
	}{
		{
			name: "the node's own", selected: []string{"in-443-tcp"}, rows: []model.Inbound{own, lower},
			want: "443:own:700", wantTags: []string{"in-443-tcp"},
		},
		{
			name: "one of a server below", selected: []string{"n1-in-443-tcp"}, rows: []model.Inbound{own, lower},
			want: "443:lower:50", wantTags: []string{"n1-in-443-tcp"},
		},
		{
			name: "one of a server below is deleted there", selected: []string{"n1-in-443-tcp", "in-9000-tcp"}, rows: []model.Inbound{lower, other},
			do: drop(1), want: "9000:other:1", wantTags: []string{"n1-in-443-tcp", "in-9000-tcp"},
		},
		{
			name: "the node's own moves to another port", selected: []string{"in-443-tcp"}, rows: []model.Inbound{own, lower},
			do: func(n *syncedNode) {
				n.remote.change(1, func(ib *model.Inbound) { ib.Port, ib.Tag = 8443, "in-8443-tcp" })
			},
			want: "8443:own:700", wantTags: []string{"in-443-tcp", "in-8443-tcp"},
		},
		{
			name: "one of a server below, stored raw by an older build, is deleted there", selected: []string{"n1-in-443-tcp", "in-9000-tcp"}, rows: []model.Inbound{lower, other},
			do: func(n *syncedNode) {
				store(n, "lower", "n1-in-443-tcp")
				drop(1)(n)
			},
			want: "9000:other:1", wantTags: []string{"n1-in-443-tcp", "in-9000-tcp"},
		},
		{
			name: "the node's own, called n1- here, moves to another port", selected: []string{"in-443-tcp"}, rows: []model.Inbound{own},
			do: func(n *syncedNode) {
				store(n, "own", "n1-in-443-tcp")
				n.remote.change(1, func(ib *model.Inbound) { ib.Port, ib.Tag = 8443, "in-8443-tcp" })
			},
			want: "8443:own:700", wantTags: []string{"in-443-tcp", "in-8443-tcp"},
		},
		{
			name: "one this panel adds under a tag of its own", selected: []string{"in-9000-tcp"}, rows: []model.Inbound{other, lower},
			do: func(n *syncedNode) {
				fresh := identityInbound("n1-edge", 445, "new", oursUUID, 0)
				fresh.NodeID, fresh.UserId = &n.node.Id, 1
				if _, _, err := n.svc.AddInbound(&fresh); err != nil {
					n.t.Fatal(err)
				}
			},
			want: "9000:other:1 445:new:0", wantTags: []string{"in-9000-tcp", "edge"},
		},
		{
			name: "the node's own is deleted while two servers below use its port", selected: []string{"in-443-tcp", "in-9000-tcp"},
			rows: []model.Inbound{own, other, below("n2-in-443-tcp", "a", heldUUID, "below-a", 50), below("n3-in-443-tcp", "b", privateUUID, "below-b", 60)},
			do:   drop(1), want: "9000:other:1", wantTags: []string{"in-443-tcp", "in-9000-tcp"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "selected", tc.selected, tc.rows...)
			var kept model.Inbound
			if err := database.GetDB().Order("id").Take(&kept).Error; err != nil {
				t.Fatal(err)
			}
			if tc.do != nil {
				tc.do(n)
				n.sync()
				n.sync()
			}
			if got := n.panel(); got != tc.want {
				t.Errorf("panel holds %q\nwant        %q", got, tc.want)
			}
			if tc.name == "the node's own moves to another port" && n.row("own").Id != kept.Id {
				t.Errorf("the inbound was imported again as %d, want %d with its hosts", n.row("own").Id, kept.Id)
			}
			if got := reloadNode(t, n.node.Id).InboundTags; !slices.Equal(got, tc.wantTags) {
				t.Errorf("selection = %q, want %q", got, tc.wantTags)
			}
		})
	}
}
