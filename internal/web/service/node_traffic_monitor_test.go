package service

import (
	"context"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

func testTransferNode(now time.Time) *model.Node {
	return &model.Node{Id: 7, Name: "edge", Enable: true, Status: "online", LastHeartbeat: now.Unix(), TrafficCheckInterval: 300, TrafficFailureThreshold: 10, TrafficProbeTag: "edge-v6"}
}

func TestNodeTrafficTransferThresholdAndRecovery(t *testing.T) {
	var r nodeTrafficRegistry
	at := time.Unix(1800000000, 0)
	n := testTransferNode(at)
	nodes := map[int]*model.Node{n.Id: n}
	for round := 1; round <= 13; round++ {
		n.LastHeartbeat = at.Unix()
		if !r.reconcile(nodes, at, 1) {
			t.Fatalf("round %d not due", round)
		}
		item := r.due(at)[0]
		e := r.record(item, n, at, at, round >= 12, true)
		var want eventbus.EventType
		if round == 10 {
			want = eventbus.EventNodeTrafficFailed
		}
		if round == 12 {
			want = eventbus.EventNodeTrafficRecovered
		}
		if want == "" {
			if e != nil {
				t.Fatalf("unexpected event %+v", e)
			}
		} else if e == nil || e.Type != want || e.Source != "edge" || e.Data.(*eventbus.NodeTrafficData).Tag != "edge-v6" {
			t.Fatalf("round %d: %+v", round, e)
		}
		check := r.status(n, at, 1)
		expected := "pending"
		if round >= 10 {
			expected = "failed"
		}
		if round >= 12 {
			expected = "healthy"
		}
		if check.Status != expected || check.LastCheck != at.Unix() || round < 12 && check.Failures != round || round >= 12 && check.LastSuccess != at.Unix() {
			t.Fatal(check)
		}
		if len(r.due(at.Add(299*time.Second))) != 0 {
			t.Fatal("checked before interval")
		}
		at = at.Add(300 * time.Second)
	}
}

func TestNodeTrafficInactiveOrReplaced(t *testing.T) {
	for _, tc := range []string{"offline", "disabled", "stale", "transitive", "monitor off", "deleted", "reconfigured", "replaced", "restore"} {
		t.Run(tc, func(t *testing.T) {
			var r nodeTrafficRegistry
			at := time.Unix(1800000000, 0)
			n := testTransferNode(at)
			nodes := map[int]*model.Node{n.Id: n}
			r.reconcile(nodes, at, 1)
			item := r.due(at)[0]
			next := *n
			gen := uint64(1)
			switch tc {
			case "offline":
				next.Status = "offline"
			case "disabled":
				next.Enable = false
			case "stale":
				next.LastHeartbeat -= 30
			case "transitive":
				next.Transitive = true
			case "monitor off":
				next.TrafficCheckInterval = 0
			case "reconfigured":
				next.TrafficProbeTag = "other"
			case "replaced":
				next.CreatedAt++
			case "restore":
				gen++
			}
			nodes[n.Id] = &next
			if tc == "deleted" {
				delete(nodes, n.Id)
			}
			if r.reconcile(nodes, at, gen) && tc != "reconfigured" && tc != "replaced" && tc != "restore" {
				t.Fatal("ineligible node scheduled")
			}
			if e := r.record(item, n, at, at, false, true); e != nil {
				t.Fatal(e)
			}
			nodes[n.Id] = n
			r.reconcile(nodes, at, gen)
			if checks := r.status(n, at, gen); checks.Status != "unknown" || checks.Failures != 0 {
				t.Fatal(checks)
			}
		})
	}
}

func TestNodeTrafficNoObservationBreaksStreak(t *testing.T) {
	var r nodeTrafficRegistry
	at := time.Now()
	n := testTransferNode(at)
	n.TrafficFailureThreshold = 2
	for _, observed := range []bool{true, false, true} {
		n.LastHeartbeat = at.Unix()
		r.reconcile(map[int]*model.Node{n.Id: n}, at, 1)
		for _, item := range r.due(at) {
			if e := r.record(item, n, at, at, false, observed); e != nil {
				t.Fatal(e)
			}
		}
		at = at.Add(5 * time.Minute)
	}
	if checks := r.status(n, at.Add(-5*time.Minute), 1); checks.Failures != 1 {
		t.Fatal(checks)
	}
}

func TestNodeTrafficRequiresExplicitProxy(t *testing.T) {
	c := transferCatalog(`{"outbounds":[
 {"tag":"direct","protocol":"freedom"},{"tag":"drop","protocol":"blackhole"},
 {"tag":"off","protocol":"vmess","enabled":false},{"tag":"v4","protocol":"vless"},
 {"tag":"v6","protocol":"trojan","streamSettings":{"sockopt":{"dialerProxy":"v4"}}},
 {"tag":"chain","protocol":"socks","proxySettings":{"tag":"off"}},
 {"tag":"cycle","protocol":"http","proxySettings":{"tag":"cycle"}},
 {"tag":"dup","protocol":"vless"},{"tag":"dup","protocol":"vless"}
 ]}`)
	for _, tag := range []string{"direct", "drop", "off", "chain", "cycle", "dup", "missing"} {
		if len(c.chain(tag)) != 0 {
			t.Errorf("%s allowed", tag)
		}
	}
	if len(c.chain("v6")) != 2 || len(c.chain("v4")) != 1 {
		t.Fatal("missing proxy or dialer dependency")
	}
}

func TestNodeTrafficWorkerUsesSelectedRouteWithoutClients(t *testing.T) {
	setupNodeTrafficSettings(t)
	oldBus := eventBus
	eventBus = eventbus.New(4)
	defer func() { eventBus.Stop(); eventBus = oldBus; NodeTransferChecksDue(nil) }()
	notices := make(chan eventbus.Event, 2)
	eventBus.Subscribe("test", func(e eventbus.Event) { notices <- e })
	n := testTransferNode(time.Now())
	n.TrafficFailureThreshold = 1
	n.Address = "192.0.2.1"
	n.Port = 2053
	if err := database.GetDB().Create(n).Error; err != nil {
		t.Fatal(err)
	}
	if !NodeTransferChecksDue(map[int]*model.Node{n.Id: n}) {
		t.Fatal("first check not due")
	}
	runNodeTransferChecks(t.Context(), func(_ context.Context, tags []string, routes []any, _ json_util.RawMessage) map[string]bool {
		if len(tags) != 1 || tags[0] != "edge-v6" || len(routes) != 1 || routes[0].(map[string]any)["tag"] != "edge-v6" {
			t.Fatal("unexpected route")
		}
		return map[string]bool{"edge-v6": false}
	})
	select {
	case e := <-notices:
		if e.Type != eventbus.EventNodeTrafficFailed {
			t.Fatal(e.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("missing transfer alert")
	}
	view, err := new(NodeService).GetViewById(n.Id)
	if err != nil || view.TrafficCheck == nil || view.TrafficCheck.Status != "failed" {
		t.Fatalf("wrong status or error %v", err)
	}
}
