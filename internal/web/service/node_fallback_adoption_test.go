package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const fallbackHostStream = `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/c","keyFile":"/k"}]}}`

// fallbackDests lists where the settings of an inbound send unmatched traffic.
func fallbackDests(t *testing.T, stored string) []string {
	t.Helper()
	var settings struct {
		Fallbacks []struct{ Dest string }
	}
	if err := json.Unmarshal([]byte(stored), &settings); err != nil {
		t.Fatal(err)
	}
	dests := make([]string, 0, len(settings.Fallbacks))
	for _, fallback := range settings.Fallbacks {
		dests = append(dests, fallback.Dest)
	}
	return dests
}

func assertFallbackDests(t *testing.T, where, settings string, want ...string) {
	t.Helper()
	got, _ := json.Marshal(fallbackDests(t, settings))
	wanted, _ := json.Marshal(append([]string{}, want...))
	if string(got) != string(wanted) {
		t.Errorf("%s falls back to %s, want %s", where, got, wanted)
	}
}

// The node reports the list it was pushed. Taken for the inbound's own settings, it would be pushed for good.
func TestFallbackRemovedHereLeavesTheNode(t *testing.T) {
	const child, site = "127.0.0.1:444", "127.0.0.1:8080"
	for _, tc := range []struct {
		name   string
		remove func(t *testing.T, n *syncedNode) error
		want   []string
	}{
		{"one of two", func(t *testing.T, n *syncedNode) error {
			return (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{Dest: site}})
		}, []string{site}},
		{"the whole list", func(t *testing.T, n *syncedNode) error {
			return (&FallbackService{}).SetByMaster(n.row("host").Id, nil)
		}, nil},
		{"the inbound it leads to", func(t *testing.T, n *syncedNode) error {
			n.remove("child")
			return nil
		}, []string{site}},
		{"with the TLS it needs", func(t *testing.T, n *syncedNode) error {
			row := n.row("host")
			row.StreamSettings = `{"network":"ws","security":"none","wsSettings":{"path":"/x"}}`
			svc := *n.svc
			svc.ClearIncompatibleFallbacks = true
			_, _, err := svc.UpdateInbound(row)
			return err
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := identityInbound("in-443-tcp", 443, "host", oursUUID, 700)
			host.StreamSettings = fallbackHostStream
			n := newSyncedNode(t, "all", nil, host, identityInbound("in-444-tcp", 444, "child", heldUUID, 5))
			if err := (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{ChildId: n.row("child").Id}, {Dest: site}}); err != nil {
				t.Fatal(err)
			}
			n.sync()
			n.sync()
			assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, child, site)
			if err := tc.remove(t, n); err != nil {
				t.Fatal(err)
			}
			n.sync()
			n.sync()
			assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, tc.want...)
			assertFallbackDests(t, "the stored row", n.row("host").Settings)
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node stays pending")
			}
		})
	}
}

// The admin of the node changes the inbound a fallback leads to; the list was built here from what that inbound was.
func TestFallbackFollowsItsTargetOnTheNode(t *testing.T) {
	const site = "127.0.0.1:8080"
	for _, tc := range []struct {
		name   string
		change func(n *syncedNode)
		want   []string
	}{
		{"moved to another port", func(n *syncedNode) {
			n.remote.change(2, func(ib *model.Inbound) { ib.Port, ib.Tag = 555, "in-555-tcp" })
		}, []string{"127.0.0.1:555", site}},
		{"given another address", func(n *syncedNode) {
			n.remote.change(2, func(ib *model.Inbound) { ib.Listen = "127.0.0.2" })
		}, []string{"127.0.0.2:444", site}},
		{"deleted", func(n *syncedNode) {
			n.remote.mu.Lock()
			defer n.remote.mu.Unlock()
			delete(n.remote.rows, 2)
		}, []string{site}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := identityInbound("in-443-tcp", 443, "host", oursUUID, 700)
			host.StreamSettings = fallbackHostStream
			n := newSyncedNode(t, "all", nil, host, identityInbound("in-444-tcp", 444, "child", heldUUID, 5))
			if err := (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{ChildId: n.row("child").Id}, {Dest: site}}); err != nil {
				t.Fatal(err)
			}
			n.sync()
			n.sync()
			tc.change(n)
			for range 3 {
				n.sync()
			}
			assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, tc.want...)
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node stays pending")
			}
		})
	}
}

// SQLite gives a freed id out again, so a rule left behind would bind to the next inbound made.
func TestDeletedInboundTakesItsFallbackRulesAlong(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	ids := make(map[string]int)
	for i, remark := range []string{"host", "child", "other host"} {
		ib := identityInbound(fmt.Sprintf("in-%d", i), 1000+i, remark, oursUUID, 0)
		ib.StreamSettings, ib.UserId, ib.Enable = fallbackHostStream, 1, false
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		ids[remark] = ib.Id
	}
	for _, host := range []string{"host", "other host"} {
		if err := (&FallbackService{}).SetByMaster(ids[host], []FallbackInput{{ChildId: ids["child"]}, {ChildId: ids["child"], Dest: "8080"}}); err != nil {
			t.Fatal(err)
		}
	}
	rules := func() string {
		var rows []model.InboundFallback
		if err := db.Order("id").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, row := range rows {
			out = append(out, fmt.Sprintf("%d>%d %s", row.MasterId, row.ChildId, row.Dest))
		}
		return strings.Join(out, "|")
	}
	restart, err := (&InboundService{}).DelInbound(ids["child"])
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%d>0 8080|%d>0 8080", ids["host"], ids["other host"]); rules() != want {
		t.Errorf("rules after the target is deleted: %q, want %q", rules(), want)
	}
	if !restart {
		t.Error("the core still runs the fallback to the deleted inbound")
	}
	if restart, err = (&InboundService{}).DelInbound(ids["host"]); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%d>0 8080", ids["other host"]); rules() != want || restart {
		t.Errorf("rules after a host is deleted: %q, want %q; restart %t", rules(), want, restart)
	}
}

// Without rows of this panel the list belongs to the settings, and is kept as the node has it.
func TestFallbacksInTheSettingsOfANodeInboundAreKept(t *testing.T) {
	host := identityInbound("in-443-tcp", 443, "host", oursUUID, 700)
	host.StreamSettings = fallbackHostStream
	host.Settings = host.Settings[:len(host.Settings)-1] + `,"fallbacks":[{"dest":"127.0.0.1:8080"}]}`
	n := newSyncedNode(t, "all", nil, host)
	n.edit("host", func(ib *model.Inbound) { ib.Total = 5 })
	n.sync()
	n.sync()
	assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, "127.0.0.1:8080")
	assertFallbackDests(t, "the stored row", n.row("host").Settings, "127.0.0.1:8080")
}

// A rule without a destination of its own leads to a port of its target on the server of the host.
func TestFallbackTargetHasToRunOnTheSameServer(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	node := &model.Node{Name: "n", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: "node-guid"}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]int)
	for i, at := range []struct {
		name   string
		nodeID *int
		origin string
	}{
		{"here", nil, ""},
		{"here too", nil, ""},
		{"node", &node.Id, "node-guid"},
		{"node, not taken yet", &node.Id, ""},
		{"below the node", &node.Id, "below-guid"},
	} {
		ib := identityInbound(fmt.Sprintf("in-%d", i), 1000+i, at.name, oursUUID, 0)
		ib.StreamSettings, ib.UserId, ib.NodeID, ib.OriginNodeGuid = fallbackHostStream, 1, at.nodeID, at.origin
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		ids[at.name] = ib.Id
	}
	for _, tc := range []struct {
		host, target, dest string
		ok                 bool
	}{
		{"here", "here too", "", true},
		{"here", "node", "", false},
		{"here", "node", "192.0.2.1:1002", true},
		{"node", "node, not taken yet", "", true},
		{"node", "here", "", false},
		{"node", "below the node", "", false},
		{"below the node", "node", "", false},
	} {
		if err := db.Where("1 = 1").Delete(&model.InboundFallback{}).Error; err != nil {
			t.Fatal(err)
		}
		err := (&FallbackService{}).SetByMaster(ids[tc.host], []FallbackInput{{ChildId: ids[tc.target], Dest: tc.dest}})
		if (err == nil) != tc.ok || err != nil && !strings.Contains(err.Error(), "another server") {
			t.Errorf("%s to %s with destination %q: %v, want accepted=%t", tc.host, tc.target, tc.dest, err, tc.ok)
		}
	}
}

// The move has checked that no rule leads from or to the inbound, and takes only the inbound along.
func TestFallbacksWaitForAMove(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	var ids []int
	for i := range 3 {
		ib := identityInbound(fmt.Sprintf("in-%d", i), 1000+i, "r", oursUUID, 0)
		ib.StreamSettings, ib.UserId = fallbackHostStream, 1
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ib.Id)
	}
	if err := db.Create(&model.InboundMoveJob{OperationID: "op", InboundID: ids[0], ActiveInboundID: &ids[0], Phase: "reserved"}).Error; err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]int{"from the moving inbound": {ids[0], ids[1]}, "to the moving inbound": {ids[1], ids[0]}} {
		if err := (&FallbackService{}).SetByMaster(pair[0], []FallbackInput{{ChildId: pair[1]}}); !errors.Is(err, inboundmove.ErrReserved) {
			t.Errorf("a rule %s: %v, want %v", name, err, inboundmove.ErrReserved)
		}
	}
	if err := (&FallbackService{}).SetByMaster(ids[1], []FallbackInput{{ChildId: ids[2]}}); err != nil {
		t.Errorf("a rule between two others: %v", err)
	}
}
