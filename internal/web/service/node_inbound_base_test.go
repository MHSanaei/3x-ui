package service

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func (n *syncedNode) editClient(email string, change func(*model.Client)) {
	n.t.Helper()
	rec := rosterRecord(n.t, email)
	client := rec.ToClient()
	change(client)
	if _, err := (&ClientService{}).Update(n.svc, rec.Id, *client, rec.LimitHwid); err != nil {
		n.t.Fatalf("edit client %s: %v", email, err)
	}
}

// Another master can have changed the same inbound since, so a push may claim only what this panel changed.
func TestPushClaimsOnlyWhatThePanelChanged(t *testing.T) {
	a := identityInbound("in-443-tcp", 443, "a", oursUUID, 700)
	b := identityInbound("in-444-tcp", 444, "b", heldUUID, 5)
	limit := func(gb int64) func(*model.Client) { return func(c *model.Client) { c.TotalGB = gb << 30 } }
	total := func(bytes int64) func(*model.Inbound) { return func(ib *model.Inbound) { ib.Total = bytes } }
	away := func(n *syncedNode, change func()) {
		n.setStatus("offline")
		change()
		n.setStatus("online")
	}
	raiseOnNode := func(ib *model.Inbound) {
		ib.Settings = strings.Replace(ib.Settings, `"enable":true`, `"enable":true,"totalGB":5368709120`, 1)
		ib.StreamSettings = `{"network":"ws"}`
	}
	for _, tc := range []struct {
		name  string
		steps func(n *syncedNode)
		want  []string
	}{
		{"a field", func(n *syncedNode) { n.edit("a", total(1<<30)) }, []string{"total|"}},
		{"a client while the node is away", func(n *syncedNode) {
			away(n, func() { n.editClient("a", limit(3)) })
		}, []string{"|a"}},
		{"nothing of what another master changed before", func(n *syncedNode) {
			n.remote.change(1, raiseOnNode)
			n.sync()
			n.edit("a", total(1<<30))
		}, []string{"total|"}},
		{"a field put back after a push without an answer", func(n *syncedNode) {
			n.remote.lose = func(*model.Inbound) bool { n.remote.lose = nil; return true }
			n.edit("a", total(1<<30))
			n.sync()
			n.edit("a", total(0))
		}, []string{"total|", "total|"}},
		{"a client put back while the node is away", func(n *syncedNode) {
			n.editClient("a", limit(1))
			n.sync()
			n.editClient("a", limit(3))
			away(n, func() { n.editClient("a", limit(1)) })
		}, []string{"|a", "|a"}},
		{"everything on a node that went back to a backup", func(n *syncedNode) {
			n.edit("a", total(1<<30))
			n.sequence = 3
		}, []string{"everything", "everything"}},
		{"where it belongs and that it runs, after making room for another", func(n *syncedNode) {
			away(n, func() {
				n.edit("a", func(ib *model.Inbound) { ib.Port = 555 })
				n.edit("b", func(ib *model.Inbound) { ib.Port = 443 })
				n.edit("a", func(ib *model.Inbound) { ib.Port = 444 })
			})
		}, []string{"|", "|", "address,enable|", "address|", "address,enable|"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, a, b)
			n.claims = nil
			tc.steps(n)
			n.sync()
			n.sync()
			if !reflect.DeepEqual(n.claims, tc.want) {
				t.Errorf("claimed %q, want %q", n.claims, tc.want)
			}
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node is still owed something")
			}
		})
	}
}

// What another master did to the inbound meanwhile stays, and reaches this panel too.
func TestPanelTakesOverWhatItsPushLeftAlone(t *testing.T) {
	n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "a", oursUUID, 700))
	n.setStatus("offline")
	n.remote.change(1, func(ib *model.Inbound) {
		ib.Port, ib.Tag, ib.StreamSettings = 8443, "in-8443-tcp", `{"network":"ws"}`
		ib.Settings = strings.Replace(ib.Settings, `"enable":true`, `"enable":true,"totalGB":5368709120`, 1)
	})
	n.edit("a", func(ib *model.Inbound) { ib.Total = 1 << 30 })
	n.setStatus("online")
	n.sync()

	if got, want := n.remote.state(), "1:in-8443-tcp:8443:a:700"; got != want {
		t.Errorf("node holds %s, want %s", got, want)
	}
	row := n.row("a")
	if row.Port != 8443 || row.StreamSettings != `{"network":"ws"}` || row.Total != 1<<30 {
		t.Errorf("panel has port %d, stream %s, total %d", row.Port, row.StreamSettings, row.Total)
	}
	if limit := rosterRecord(t, "a").TotalGB; limit != 5<<30 {
		t.Errorf("client limit = %d, want the one set on the node", limit)
	}
}

func TestInboundDeletedOnTheNodeIsMadeAgainOnlyWithAnEdit(t *testing.T) {
	a := identityInbound("in-443-tcp", 443, "a", oursUUID, 700)
	b := identityInbound("in-444-tcp", 444, "b", heldUUID, 5)
	for _, tc := range []struct {
		name string
		edit string
		want string
	}{
		{"another inbound was edited", "b", "444:b:5"},
		{"the inbound itself was edited", "a", "443:a:0 444:b:5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, a, b)
			n.setStatus("offline")
			n.remote.mu.Lock()
			delete(n.remote.rows, 1)
			n.remote.mu.Unlock()
			n.edit(tc.edit, func(ib *model.Inbound) { ib.Total = 1 << 30 })
			n.setStatus("online")
			n.sync()
			if got := n.panel(); got != tc.want {
				t.Errorf("panel lists %s, want %s", got, tc.want)
			}
		})
	}
}

// A node that lost every client gets all of them back, not only the ones changed here.
// The node's copy can come back under a new id with its old tag. An edit owed for it has to reach that copy.
func TestEditReachesACopyWithANewID(t *testing.T) {
	a := identityInbound("in-443-tcp", 443, "a", oursUUID, 700)
	b := identityInbound("in-444-tcp", 444, "b", heldUUID, 5)
	for _, tc := range []struct {
		name   string
		remake func(n *syncedNode)
	}{
		{"deleted and made again on the node", func(n *syncedNode) {
			n.remote.mu.Lock()
			defer n.remote.mu.Unlock()
			row := *n.remote.rows[1]
			delete(n.remote.rows, 1)
			row.Id = n.remote.nextID
			n.remote.rows[row.Id], n.remote.nextID = &row, row.Id+1
		}},
		{"deleted on the node, and the answer to making it again is lost", func(n *syncedNode) {
			n.remote.mu.Lock()
			defer n.remote.mu.Unlock()
			delete(n.remote.rows, 1)
			lost := false
			n.remote.lose = func(*model.Inbound) bool { first := !lost; lost = true; return first }
		}},
		{"imported on the node with other ids", func(n *syncedNode) {
			n.remote.restore(3, b, a)
			n.sequence, n.run = 3, "other/first/1"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, a, b)
			n.run = "data/first/10"
			n.sequence++
			n.sync()
			n.setStatus("offline")
			n.edit("a", func(ib *model.Inbound) { ib.Total = 777 })
			n.setStatus("online")
			tc.remake(n)
			for range 3 {
				n.sequence++
				n.sync()
			}
			var totals []string
			for _, ib := range n.remote.inbounds() {
				totals = append(totals, fmt.Sprintf("%s:%d", ib.Remark, ib.Total))
			}
			slices.Sort(totals)
			if got := strings.Join(totals, " "); got != "a:777 b:0" {
				t.Errorf("the node has totals %q, want %q", got, "a:777 b:0")
			}
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node stays pending")
			}
		})
	}
}

func TestNodeWithoutClientsIsSentAllOfThem(t *testing.T) {
	n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "a", oursUUID, 700))
	n.remote.change(1, func(ib *model.Inbound) { ib.Settings = `{"clients":[],"decryption":"none"}` })
	n.sync()
	n.sync()
	var held []model.Client
	for _, ib := range n.remote.inbounds() {
		held, _ = ParseInboundSettingsClients(ib.Settings)
	}
	if len(held) != 1 || held[0].Email != "a" {
		t.Fatalf("node has clients %v, want a", held)
	}
}

func TestBaseGoesWithItsInbound(t *testing.T) {
	n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "a", oursUUID, 700))
	n.remove("a")
	var left int64
	if err := database.GetDB().Model(&model.NodeInboundBase{}).Count(&left).Error; err != nil || left != 0 {
		t.Fatalf("%d bases left (%v)", left, err)
	}
}

// Its admin changes a client, this panel takes that over, and the admin changes it again while this panel edits
// something else. Whether the client was edited here must not depend on how the two clocks differ.
func TestPushLeavesAClientAloneWhateverTheClockOfTheNode(t *testing.T) {
	for _, ahead := range []time.Duration{-time.Minute, 10 * time.Minute} {
		t.Run(ahead.String(), func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "a", oursUUID, 700))
			limitThere := func(gb int64) {
				n.remote.change(1, func(ib *model.Inbound) {
					ib.Settings = fmt.Sprintf(`{"clients":[{"email":"a","id":"%s","enable":true,"subId":"s-a","totalGB":%d,"updated_at":%d}],"decryption":"none"}`,
						oursUUID, gb<<30, time.Now().Add(ahead).UnixMilli())
				})
			}
			limitThere(5)
			n.sync()
			n.claims = nil
			n.setStatus("offline")
			limitThere(8)
			n.edit("a", func(ib *model.Inbound) { ib.Total = 1 << 30 })
			n.setStatus("online")
			n.sync()
			if want := []string{"total|"}; !reflect.DeepEqual(n.claims, want) {
				t.Errorf("claimed %q, want %q", n.claims, want)
			}
			if limit := rosterRecord(t, "a").TotalGB; limit != 8<<30 {
				t.Errorf("client limit = %d GB, want the 8 set on the node", limit>>30)
			}

			n.claims = nil
			n.editClient("a", func(c *model.Client) { c.TotalGB = 3 << 30 })
			n.setStatus("offline")
			n.editClient("a", func(c *model.Client) { c.TotalGB = 8 << 30 })
			n.setStatus("online")
			n.sync()
			if want := []string{"|a"}; !reflect.DeepEqual(n.claims, want) {
				t.Errorf("a client put back is claimed as %q, want %q", n.claims, want)
			}
		})
	}
}
