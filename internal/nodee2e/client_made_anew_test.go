package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// The master deletes a client while its node is down, and the node makes one of the same name again before the
// two meet. It is another client: it stays on the node, the master takes it over, and the node is not left pending.
func TestClientMadeAnewWhileApartStaysOnItsNode(t *testing.T) {
	bin := panelBinary(t)
	master, node := newPanel(t, bin, "anew-master"), newPanel(t, bin, "anew-node")
	const email = "anew"
	master.start()
	node.start()
	enrollTrafficNode(t, master, node)
	port, nodeID := freePort(t), 1
	master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("anew-in", port, &nodeID, vlessClient(email), vlessClient("other")))
	var here inboundView
	eventually(t, settleTimeout, "the node runs the client", func() (bool, string) {
		var found bool
		here, found = node.inboundOnPort(port)
		return found && here.client(email) != nil, fmt.Sprintf("inbound there: %v", found)
	})

	node.stop()
	master.call(http.MethodPost, "/panel/api/clients/del/"+email, nil)
	master.stop()
	node.start()
	node.call(http.MethodPost, "/panel/api/clients/del/"+email, nil)
	anew := vlessClient(email)
	anew["id"] = newUUID("anew-second")
	node.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": anew, "inboundIds": []int{here.Id}})
	master.start()

	eventually(t, settleTimeout, "the master takes the new client over", func() (bool, string) {
		at, _ := node.inboundOnPort(port)
		if at.client(email) == nil {
			t.Fatal("the node lost the client that was made after the deletion")
		}
		mine, _ := master.inboundOnPort(port)
		held := mine.client(email)
		return held != nil && held["id"] == anew["id"], fmt.Sprintf("the master holds %v", held)
	})
	eventually(t, settleTimeout, "the node has nothing pending", func() (bool, string) {
		var nodes []struct {
			ConfigDirty bool `json:"configDirty"`
		}
		if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/nodes/list", nil), &nodes); err != nil || len(nodes) != 1 {
			t.Fatalf("nodes: %v %v", nodes, err)
		}
		return !nodes[0].ConfigDirty, "config sync pending"
	})
}
