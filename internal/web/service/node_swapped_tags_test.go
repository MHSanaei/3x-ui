package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// The admin of the node swapped the tags of two inbounds there, so only their ids say which is which.
func TestInboundsWithSwappedTagsKeepTheirRows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(n *syncedNode) error
	}{
		{"after a push", func(n *syncedNode) error {
			_, err := (&ClientService{}).ResetTrafficByEmail(n.svc, "a")
			return err
		}},
		{"after a client changed between two polls of unchanged inbounds", func(n *syncedNode) error {
			return database.GetDB().Model(&xray.ClientTraffic{}).Where("1 = 1").Update("reset_count", 1).Error
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil)
			n.add("a", 443, oursUUID)
			n.add("b", 444, "6f1b7c1e-6a55-4d5c-9a53-0a4b1c5b7a77")
			n.tick()
			n.remote.change(1, func(ib *model.Inbound) { ib.Tag = "in-444-tcp" })
			n.remote.change(2, func(ib *model.Inbound) { ib.Tag = "in-443-tcp" })
			n.tick()
			n.tick()
			if got, want := n.panel(), "443:a:0 444:b:0"; got != want || n.svc.snapshotMerges[n.node.Id] == nil {
				t.Fatalf("after the swap the panel has %q, want %q remembered as unchanged", got, want)
			}
			if err := tc.change(n); err != nil {
				t.Fatal(err)
			}
			n.tick()
			if got, want := n.panel(), "443:a:0 444:b:0"; got != want {
				t.Fatalf("panel has %q, want %q", got, want)
			}
		})
	}
}
