package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Both switches were taken from the node when its inbound was first seen and never again, so the panel's
// subscription went on listing an inbound, or naming a flow, that the node had switched off.
func TestPanelFollowsTheFlagsOfAnInbound(t *testing.T) {
	for _, flag := range []struct {
		name string
		of   func(*model.Inbound) *bool
	}{
		{"left out of the subscription", func(ib *model.Inbound) *bool { return &ib.ExcludeFromSub }},
		{"without a flow", func(ib *model.Inbound) *bool { return &ib.DisableFlow }},
	} {
		t.Run(flag.name, func(t *testing.T) {
			set := func(on bool) func(*model.Inbound) { return func(ib *model.Inbound) { *flag.of(ib) = on } }
			start := func(t *testing.T) *syncedNode {
				return newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "a", oursUUID, 700))
			}
			want := func(t *testing.T, n *syncedNode, when string, on bool) {
				t.Helper()
				n.sync()
				there := n.remote.inbounds()[0]
				if here := n.row("a"); *flag.of(here) != on || *flag.of(&there) != on {
					t.Errorf("%s: panel %v, node %v; want %v on both", when, *flag.of(here), *flag.of(&there), on)
				}
				if reloadNode(t, n.node.Id).ConfigDirty {
					t.Errorf("%s: the node is still owed something", when)
				}
			}
			t.Run("set on the node", func(t *testing.T) {
				n := start(t)
				n.remote.change(1, set(true))
				want(t, n, "switched on there", true)
				n.remote.change(1, set(false))
				want(t, n, "switched off there", false)
			})
			t.Run("set on the panel", func(t *testing.T) {
				n := start(t)
				n.edit("a", set(true))
				want(t, n, "switched on here", true)
				n.remote.change(1, set(false))
				want(t, n, "switched off there", false)
				n.edit("a", set(true))
				n.edit("a", set(false))
				want(t, n, "switched off here", false)
			})
			t.Run("set on the panel before the node knew it", func(t *testing.T) {
				n := start(t)
				n.remote.oldFlags = true
				n.edit("a", set(true))
				n.sync()
				if !*flag.of(n.row("a")) {
					t.Fatal("a build without the switch took it back")
				}
				n.remote.oldFlags = false
				n.sync()
				want(t, n, "node upgraded", true)
			})
		})
	}
}
