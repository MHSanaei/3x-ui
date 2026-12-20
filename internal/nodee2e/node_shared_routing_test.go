package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

type routingNodeView struct {
	Id            int    `json:"id"`
	Status        string `json:"status"`
	SharedRouting bool   `json:"sharedRouting"`
	RoutingHash   string `json:"routingHash"`
	RoutingError  string `json:"routingError"`
}

func masterRoutingView(t *testing.T, master *panel, nodeID int) routingNodeView {
	t.Helper()
	var view routingNodeView
	if err := json.Unmarshal(master.call(http.MethodGet, fmt.Sprintf("/panel/api/nodes/get/%d", nodeID), nil), &view); err != nil {
		t.Fatalf("decode node view: %v", err)
	}
	return view
}

func nodeHeldRouting(t *testing.T, node *panel) []string {
	t.Helper()
	var rows []struct {
		Rules string `json:"rules"`
	}
	if err := json.Unmarshal(node.call(http.MethodGet, "/panel/api/xray/masterRouting", nil), &rows); err != nil {
		t.Fatalf("decode master routing: %v", err)
	}
	held := make([]string, 0, len(rows))
	for _, row := range rows {
		held = append(held, row.Rules)
	}
	return held
}

func saveSharedRouting(t *testing.T, master *panel, rules string, nodeIDs ...int) string {
	t.Helper()
	if nodeIDs == nil {
		nodeIDs = []int{}
	}
	var shared struct {
		Hash string `json:"hash"`
	}
	obj := master.call(http.MethodPost, "/panel/api/nodes/routing", map[string]any{"rules": json.RawMessage(rules), "nodeIds": nodeIDs})
	if err := json.Unmarshal(obj, &shared); err != nil || shared.Hash == "" && rules != "[]" {
		t.Fatalf("save shared routing = %s, %v", obj, err)
	}
	return shared.Hash
}

func enrollRoutingNode(t *testing.T, master, node *panel, scope string) int {
	t.Helper()
	var created struct {
		Id int `json:"id"`
	}
	obj := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": node.name, "scheme": "http", "address": "127.0.0.1", "port": node.port, "basePath": "/",
		"apiToken": node.mintToken("routing-"+scope, scope), "enable": true, "allowPrivateAddress": true,
	})
	if err := json.Unmarshal(obj, &created); err != nil || created.Id == 0 {
		t.Fatalf("add node = %s, %v", obj, err)
	}
	eventually(t, 30*time.Second, node.name+" heartbeat", func() (bool, string) {
		view := masterRoutingView(t, master, created.Id)
		return view.Status == "online", "status=" + view.Status
	})
	return created.Id
}

// A policy saved while a node is down has to reach it when it returns, and
// deselecting the node has to take the rules away again.
func TestSharedRoutingReachesANodeThatWasDownAndLeavesOnDeselect(t *testing.T) {
	bin := panelBinary(t)
	if os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("XUI_NODE_E2E_XRAY_BINARY is not set: the node tests the rules with its core")
	}
	master, node := newPanel(t, bin, "routing-master"), newPanel(t, bin, "routing-node")
	master.start()
	node.start()
	nodeID := enrollRoutingNode(t, master, node, "node-admin")

	const firstRules = `[{"type":"field","comment":"first","network":"tcp","port":"1","outboundTag":"direct"}]`
	firstHash := saveSharedRouting(t, master, firstRules, nodeID)
	eventually(t, 30*time.Second, "first policy on the node", func() (bool, string) {
		view := masterRoutingView(t, master, nodeID)
		return view.RoutingHash == firstHash && view.RoutingError == "", fmt.Sprintf("%+v", view)
	})
	if held := nodeHeldRouting(t, node); len(held) != 1 || held[0] != `[{"network":"tcp","outboundTag":"direct","port":"1","type":"field"}]` {
		t.Fatalf("node holds %v", held)
	}

	node.stop()
	eventually(t, 60*time.Second, "master sees the node down", func() (bool, string) {
		view := masterRoutingView(t, master, nodeID)
		return view.Status == "offline", "status=" + view.Status
	})
	const secondRules = `[{"type":"field","network":"udp","port":"2","outboundTag":"direct"}]`
	secondHash := saveSharedRouting(t, master, secondRules, nodeID)
	if view := masterRoutingView(t, master, nodeID); view.RoutingHash != firstHash || view.RoutingError != "" {
		t.Fatalf("while the node is down the master records %+v, want the old hash and no error", view)
	}

	node.start()
	eventually(t, 90*time.Second, "second policy after the node returned", func() (bool, string) {
		view := masterRoutingView(t, master, nodeID)
		return view.RoutingHash == secondHash && view.RoutingError == "", fmt.Sprintf("%+v", view)
	})
	if held := nodeHeldRouting(t, node); len(held) != 1 || held[0] != `[{"network":"udp","outboundTag":"direct","port":"2","type":"field"}]` {
		t.Fatalf("after its return the node holds %v", held)
	}

	saveSharedRouting(t, master, secondRules)
	eventually(t, 30*time.Second, "rules removed from the deselected node", func() (bool, string) {
		view := masterRoutingView(t, master, nodeID)
		return view.RoutingHash == "" && len(nodeHeldRouting(t, node)) == 0, fmt.Sprintf("%+v held=%v", view, nodeHeldRouting(t, node))
	})

	// A node deleted from the master must not keep running that master's rules.
	saveSharedRouting(t, master, secondRules, nodeID)
	eventually(t, 30*time.Second, "policy back on the reselected node", func() (bool, string) {
		view := masterRoutingView(t, master, nodeID)
		return view.RoutingHash == secondHash && view.RoutingError == "", fmt.Sprintf("%+v", view)
	})
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/nodes/del/%d", nodeID), nil)
	if held := nodeHeldRouting(t, node); len(held) != 0 {
		t.Fatalf("after its deletion from the master the node still holds %v", held)
	}
}

// A node-sync token never bought routing control; the master has to say so and the node stays clean.
func TestSharedRoutingIsRefusedByANodeSyncToken(t *testing.T) {
	bin := panelBinary(t)
	master, node := newPanel(t, bin, "routing-master"), newPanel(t, bin, "routing-node")
	master.start()
	node.start()
	nodeID := enrollRoutingNode(t, master, node, "node-sync")

	saveSharedRouting(t, master, `[{"type":"field","network":"tcp","port":"1","outboundTag":"direct"}]`, nodeID)
	eventually(t, 30*time.Second, "the refusal on the master", func() (bool, string) {
		view := masterRoutingView(t, master, nodeID)
		return view.RoutingError == "forbidden" && view.RoutingHash == "", fmt.Sprintf("%+v", view)
	})
	if held := nodeHeldRouting(t, node); len(held) != 0 {
		t.Fatalf("node holds %v after a forbidden push", held)
	}
}
