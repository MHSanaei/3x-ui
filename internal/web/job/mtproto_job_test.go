package job

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/mtproto"
)

// Fronted bytes leave through mtg's own dialer, never through the Xray bridge,
// so a routed inbound has to count them here or nothing counts them at all.
func TestRollUpMtprotoTraffic(t *testing.T) {
	routed := map[string]bool{"routed": true}
	clients := []mtproto.Traffic{
		{Tag: "direct", Email: "alice", Up: 1, Down: 2},
		{Tag: "direct", Email: "bob", Up: 10, Down: 20},
		{Tag: "routed", Email: "carol", Up: 100, Down: 200},
	}
	fronted := []mtproto.FrontedTraffic{
		{Tag: "direct", Up: 1000, Down: 2000},
		{Tag: "routed", Up: 10000, Down: 20000},
	}

	inbounds, clientTraffics := rollUpMtprotoTraffic(clients, fronted, routed)

	got := map[string][2]int64{}
	for _, tr := range inbounds {
		if !tr.IsInbound {
			t.Fatalf("traffic for %q must be inbound traffic", tr.Tag)
		}
		got[tr.Tag] = [2]int64{tr.Up, tr.Down}
	}
	want := map[string][2]int64{
		"direct": {1011, 2022},
		"routed": {10000, 20000},
	}
	if len(got) != len(want) || got["direct"] != want["direct"] || got["routed"] != want["routed"] {
		t.Fatalf("inbound totals = %v, want %v", got, want)
	}

	if len(clientTraffics) != 3 {
		t.Fatalf("every client delta must be kept, fronted bytes belong to no client: %+v", clientTraffics)
	}
	for i, c := range clients {
		if ct := clientTraffics[i]; ct.Email != c.Email || ct.Up != c.Up || ct.Down != c.Down {
			t.Fatalf("client traffic %d = %+v, want %+v", i, ct, c)
		}
	}
}
