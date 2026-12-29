package service

import (
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// provenNode is a node that would tell when its database went back, so its ids stay with their inbounds.
func provenNode(t *testing.T, rows ...model.Inbound) *syncedNode {
	t.Helper()
	n := newSyncedNode(t, "all", nil, rows...)
	n.run = "data/first/10"
	n.sequence++
	n.sync()
	return n
}

// changedBeyondRecognition is an inbound of the node that kept nothing but its id.
func changedBeyondRecognition(ib *model.Inbound) {
	ib.Tag, ib.Port = "in-555-tcp", 555
	ib.Settings = strings.ReplaceAll(ib.Settings, oursUUID, privateUUID)
}

// Nothing but its id says which inbound of the node is which once its tag, its port and its clients changed.
func TestInboundIsFollowedByItsIDAlone(t *testing.T) {
	a := identityInbound("in-443-tcp", 443, "a", oursUUID, 700)
	b := identityInbound("in-444-tcp", 444, "b", heldUUID, 5)

	t.Run("in a report", func(t *testing.T) {
		n := provenNode(t, a, b)
		row := n.row("a").Id
		n.remote.change(1, changedBeyondRecognition)
		n.sequence++
		n.tick()
		if got := n.row("a"); got.Id != row || got.Port != 555 {
			t.Fatalf("the panel has it as inbound %d on port %d, want %d on 555", got.Id, got.Port, row)
		}
	})

	t.Run("after its first report", func(t *testing.T) {
		n := provenNode(t, a)
		made := b
		made.Id = 2
		n.remote.mu.Lock()
		n.remote.rows[2], n.remote.nextID = &made, 3
		n.remote.mu.Unlock()
		n.sequence++
		n.tick()
		row := n.row("b").Id
		n.remote.change(2, func(ib *model.Inbound) {
			changedBeyondRecognition(ib)
			ib.Settings = strings.ReplaceAll(ib.Settings, heldUUID, privateUUID)
		})
		n.sequence++
		n.tick()
		if got := n.row("b"); got.Id != row || got.Port != 555 {
			t.Fatalf("the panel has it as inbound %d on port %d, want %d on 555", got.Id, got.Port, row)
		}
	})

	t.Run("after it was made there", func(t *testing.T) {
		n := provenNode(t, b)
		n.setStatus("offline")
		n.add("a", 445, oursUUID)
		n.movePort("a", 446)
		row := n.row("a").Id
		n.afterWrite = func() { n.remote.change(2, changedBeyondRecognition) }
		n.sequence++
		n.setStatus("online")
		n.sync()
		if got := n.row("a"); got.Id != row || got.Port != 555 {
			t.Fatalf("the panel has it as inbound %d on port %d, want %d on 555", got.Id, got.Port, row)
		}
		if got, want := n.remote.state(), "1:in-444-tcp:444:b:5 2:in-555-tcp:555:a:0"; got != want {
			t.Fatalf("node holds %s, want %s", got, want)
		}
	})

	t.Run("in a reconcile", func(t *testing.T) {
		n := provenNode(t, a, b)
		n.setStatus("offline")
		n.edit("a", func(ib *model.Inbound) { ib.Total = 1 << 30 })
		n.remote.change(1, changedBeyondRecognition)
		n.sequence++
		n.setStatus("online")
		n.sync()
		n.sync()
		if got, want := n.remote.state(), "1:in-555-tcp:555:a:700 2:in-444-tcp:444:b:5"; got != want {
			t.Fatalf("node holds %s, want %s", got, want)
		}
		if total := n.remote.inbounds()[0].Total; total != 1<<30 {
			t.Fatalf("the edit did not reach it: its limit is %d", total)
		}
	})

	t.Run("when it is deleted here", func(t *testing.T) {
		n := provenNode(t, a, b)
		n.setStatus("offline")
		n.remove("a")
		n.remote.change(1, changedBeyondRecognition)
		n.sequence++
		n.setStatus("online")
		n.sync()
		n.sync()
		if got, want := n.remote.state(), "2:in-444-tcp:444:b:5"; got != want {
			t.Fatalf("node holds %s, want %s", got, want)
		}
	})
}

// A node that went back to a backup gives its ids out again, so an id from before says nothing there.
func TestIDsFromBeforeARestoreProveNothing(t *testing.T) {
	a := identityInbound("in-443-tcp", 443, "a", oursUUID, 700)
	b := identityInbound("in-444-tcp", 444, "b", heldUUID, 5)
	own := identityInbound("in-555-tcp", 555, "private", privateUUID, 9)
	edited := func(n *syncedNode) { n.edit("a", func(ib *model.Inbound) { ib.Total = 1 << 30 }) }
	deleted := func(n *syncedNode) { n.remove("a") }
	for _, tc := range []struct {
		name        string
		before, now string
		sequence    int64
		change      func(*syncedNode)
	}{
		{"an inbound edited here", "data/first/10", "data/second/3", 4, edited},
		{"an inbound deleted here", "data/first/10", "data/second/3", 4, deleted},
		{"edited, on an older build whose count went past the one seen", "", "", 40, edited},
		{"deleted, on an older build whose count went past the one seen", "", "", 40, deleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, a, b)
			n.run = tc.before
			n.sequence++
			n.sync()
			n.setStatus("offline")
			tc.change(n)
			n.remote.restore(3, own, b)
			n.sequence, n.run = tc.sequence, tc.now
			n.setStatus("online")
			for range 3 {
				n.sync()
				n.sequence++
			}
			held := n.remote.inbounds()
			at := slices.IndexFunc(held, func(ib model.Inbound) bool { return ib.Remark == "private" })
			if at < 0 || held[at].Port != 555 || held[at].Total != 0 || !strings.Contains(held[at].Settings, privateUUID) {
				t.Fatalf("the node's own inbound did not stay as it was: %s", n.remote.state())
			}
		})
	}
}

// While apart, the node gave the port of an inbound it deleted to another one, whose only client was deleted here.
func TestInboundTakesThePortOfOneDeletedOnTheNode(t *testing.T) {
	t.Cleanup(func() { withdrawClientTombstones("a") })
	n := provenNode(t, identityInbound("in-443-tcp", 443, "a", oursUUID, 700), identityInbound("in-444-tcp", 444, "b", heldUUID, 5))
	a := n.row("a").Id
	if _, err := (&ClientService{}).AttachByEmail(n.svc, "a", []int{n.row("b").Id}); err != nil {
		t.Fatal(err)
	}
	n.sync()
	n.setStatus("offline")
	if _, err := (&ClientService{}).DeleteByEmail(n.svc, "a", false); err != nil {
		t.Fatal(err)
	}
	n.remote.mu.Lock()
	delete(n.remote.rows, 2)
	n.remote.mu.Unlock()
	n.remote.change(1, func(ib *model.Inbound) { ib.Port, ib.Tag = 444, "in-444-tcp" })
	n.sequence++
	n.setStatus("online")
	for range 4 {
		n.sync()
	}
	if got, want := n.remote.state(), "1:in-444-tcp:444:a:700"; got != want {
		t.Errorf("node holds %s, want %s", got, want)
	}
	if got, want := n.panel(), "444:a:700"; got != want || n.row("a").Id != a {
		t.Errorf("panel lists %s with a as inbound %d, want %s and %d", got, n.row("a").Id, want, a)
	}
	if reloadNode(t, n.node.Id).ConfigDirty {
		t.Error("the node is still owed something")
	}
}
