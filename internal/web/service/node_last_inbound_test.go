package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A second master deletes them as well as the node's own admin. The inbound stayed here for good, and with it
// the node, which cannot be deleted while it has one.
func TestLastInboundDeletedOnTheNodeIsDeletedHere(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tellsOf bool
		want    string
	}{
		{"a node that tells what its list was read from", true, ""},
		{"an older node, whose empty list may be a failed read", false, "443:a:700"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "a", oursUUID, 700))
			n.run = "data/first/10"
			n.sync()
			n.remote.restore(2)
			n.sequence++
			if !tc.tellsOf {
				n.sequence, n.run = 0, ""
			}
			n.sync()
			if got := n.panel(); got != tc.want {
				t.Errorf("the panel holds %q, want %q", got, tc.want)
			}
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node stays pending")
			}
		})
	}
}

// An edit that is owed there does not bring it back either, unless the edit is to that inbound.
func TestLastInboundDeletedOnTheNodeIsNotMadeAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(n *syncedNode)
		node string
		want string
	}{
		{"owed for another reason", func(n *syncedNode) {
			if err := (&NodeService{}).MarkNodeDirty(n.node.Id); err != nil {
				t.Fatal(err)
			}
		}, "", ""},
		{"edited here since", func(n *syncedNode) {
			n.edit("a", func(ib *model.Inbound) { ib.Total = 5 })
		}, "2:in-443-tcp:443:a:0", "443:a:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "a", oursUUID, 0))
			n.run = "data/first/10"
			n.sync()
			tc.edit(n)
			n.remote.restore(2)
			n.sequence++
			n.sync()
			n.sync()
			if there, here := n.remote.state(), n.panel(); there != tc.node || here != tc.want {
				t.Errorf("the node holds %q and the panel %q, want %q and %q", there, here, tc.node, tc.want)
			}
		})
	}
}
