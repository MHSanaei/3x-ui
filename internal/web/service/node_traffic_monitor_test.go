package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/outbound"
)

func testTransferNode(now time.Time) *model.Node {
	return &model.Node{Id: 7, Name: "edge", Enable: true, Status: "online", LastHeartbeat: now.Unix(), TrafficCheckInterval: 300, TrafficFailureThreshold: 10, TrafficProbeTag: "edge-v6"}
}

func TestNodeTrafficTransferThresholdAndRecovery(t *testing.T) {
	at := time.Unix(1800000000, 0)
	n := testTransferNode(at)
	nodes := []*model.Node{n}
	for round := 1; round <= 13; round++ {
		n.LastHeartbeat = at.Unix()
		if len(DueNodeTransfers(nodes, at)) != 1 {
			t.Fatalf("round %d not due", round)
		}
		reason := "partial"
		if round >= 12 {
			reason = ""
		}
		e := recordTestTransfer(t, n, at, outbound.TransferResult{Reason: reason})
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
		check := nodeTrafficStatus(n, at)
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
		n.LastHeartbeat = at.Add(299 * time.Second).Unix()
		if len(DueNodeTransfers(nodes, at.Add(299*time.Second))) != 0 {
			t.Fatal("checked before interval")
		}
		at = at.Add(300 * time.Second)
	}
}

func recordTestTransfer(t *testing.T, n *model.Node, now time.Time, result outbound.TransferResult) *eventbus.Event {
	t.Helper()
	state, e := nextTransfer(n, now, now, result)
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	n.TrafficCheckState = string(raw)
	return e
}

func TestNodeTrafficInactiveOrReplaced(t *testing.T) {
	for _, tc := range []string{"offline", "disabled", "stale", "transitive", "monitor off", "deleted", "reconfigured", "replaced", "restore", "concurrent update"} {
		t.Run(tc, func(t *testing.T) {
			at := time.Now()
			n := testTransferNode(at)
			next := *n
			gen := database.ConnectionGeneration()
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
				next.TrafficProbeTag = "new"
			case "replaced":
				next.Guid = "other"
			case "restore":
				gen++
			case "concurrent update":
				next.TrafficCheckState = "changed"
			case "deleted":
				next.Id = 0
			}
			if sameTransfer(n, &next, at, gen) {
				t.Fatal("stale observation accepted")
			}
			if tc == "offline" || tc == "disabled" || tc == "stale" || tc == "transitive" || tc == "monitor off" {
				if len(DueNodeTransfers([]*model.Node{&next}, at)) != 0 {
					t.Fatal("ineligible node scheduled")
				}
			}
		})
	}
}

func TestNodeTrafficMissingObservationPreservesStreak(t *testing.T) {
	at := time.Now()
	n := testTransferNode(at)
	n.TrafficFailureThreshold = 2
	for _, result := range []outbound.TransferResult{{Reason: "connection"}, {Reason: "tester"}, {Reason: "http", HTTPStatus: 429}, {Reason: "response"}, {Reason: "route"}} {
		n.LastHeartbeat = at.Unix()
		if e := recordTestTransfer(t, n, at, result); e != nil {
			t.Fatal(e)
		}
		check := nodeTrafficStatus(n, at)
		if check.Failures != 1 || check.Reason != result.Reason || check.HTTPStatus != result.HTTPStatus || result.Reason != "connection" && check.Status != "unknown" {
			t.Fatal(check)
		}
		at = at.Add(5 * time.Minute)
	}
	if e := recordTestTransfer(t, n, at, outbound.TransferResult{Reason: "timeout"}); e == nil || e.Data.(*eventbus.NodeTrafficData).Reason != "timeout" {
		t.Fatal("missing timeout alert")
	}
}

func TestNodeTrafficTesterRetryIsIsolated(t *testing.T) {
	at := time.Now()
	a, b := testTransferNode(at), testTransferNode(at)
	b.Id++
	b.TrafficProbeTag = "other"
	for _, n := range []*model.Node{a, b} {
		recordTestTransfer(t, n, at, outbound.TransferResult{Reason: "tester"})
	}
	if due := DueNodeTransfers([]*model.Node{a, b}, at.Add(5*time.Second)); len(due) != 0 {
		t.Fatal("busy loop")
	}
	if due := DueNodeTransfers([]*model.Node{a, b}, at.Add(16*time.Second)); len(due) != 1 {
		t.Fatal("retry must isolate suspect routes")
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
	defer func() { eventBus.Stop(); eventBus = oldBus }()
	notices := make(chan eventbus.Event, 2)
	eventBus.Subscribe("test", func(e eventbus.Event) { notices <- e })
	n := testTransferNode(time.Now())
	n.TrafficFailureThreshold = 1
	n.Address = "192.0.2.1"
	n.Port = 2053
	if err := database.GetDB().Create(n).Error; err != nil {
		t.Fatal(err)
	}
	batch := DueNodeTransfers([]*model.Node{n}, time.Now())
	if len(batch) != 1 {
		t.Fatal("first check not due")
	}
	runNodeTransferChecks(t.Context(), batch, func(_ context.Context, tags []string, routes []any, _ json_util.RawMessage) map[string]outbound.TransferResult {
		if len(tags) != 1 || tags[0] != "edge-v6" || len(routes) != 1 || routes[0].(map[string]any)["tag"] != "edge-v6" {
			t.Fatal("unexpected route")
		}
		return map[string]outbound.TransferResult{"edge-v6": {Reason: "partial"}}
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

func TestNodeTrafficHeartbeatGapDoesNotLoseRecovery(t *testing.T) {
	at := time.Now()
	n := testTransferNode(at)
	n.TrafficFailureThreshold = 1
	if e := recordTestTransfer(t, n, at, outbound.TransferResult{Reason: "partial"}); e == nil || e.Type != eventbus.EventNodeTrafficFailed {
		t.Fatal("no failure alert")
	}
	n.Status = "offline"
	if len(DueNodeTransfers([]*model.Node{n}, at.Add(5*time.Second))) != 0 || nodeTrafficStatus(n, at).Status != "unknown" {
		t.Fatal("offline")
	}
	n.Status = "online"
	n.TrafficCheckInterval = 60
	n.TrafficFailureThreshold = 10
	n.Address = "192.0.2.3"
	at = at.Add(time.Minute)
	n.LastHeartbeat = at.Unix()
	if e := recordTestTransfer(t, n, at, outbound.TransferResult{Reason: "timeout"}); e != nil || nodeTrafficStatus(n, at).Status != "failed" {
		t.Fatal("duplicate alert or lost failure")
	}
	if e := recordTestTransfer(t, n, at.Add(time.Minute), outbound.TransferResult{}); e == nil || e.Type != eventbus.EventNodeTrafficRecovered {
		t.Fatal("heartbeat gap lost recovery alert")
	}
}
