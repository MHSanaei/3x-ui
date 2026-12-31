package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Two masters manage the same two nodes, and a client is on both nodes.
func TestSharedClientHasOneVersionOnAllItsServers(t *testing.T) {
	bin := panelBinary(t)
	first, second := newPanel(t, bin, "version-first"), newPanel(t, bin, "version-second")
	nodes := []*panel{newPanel(t, bin, "version-one"), newPanel(t, bin, "version-two")}
	ports := []int{freePort(t), freePort(t)}
	for _, p := range append([]*panel{first, second}, nodes...) {
		p.start()
	}
	client := vlessClient("both")
	client["subId"], client["expiryTime"] = "both-sub", time.Now().Add(240*time.Hour).UnixMilli()
	for i, node := range nodes {
		node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound(node.name, ports[i], nil, client))
	}
	for _, master := range []*panel{first, second} {
		for i, node := range nodes {
			adoptNodeInbound(t, master, node, ports[i], 1)
		}
	}
	quiet := func() (bool, string) {
		for _, master := range []*panel{first, second} {
			if state := string(master.call(http.MethodGet, "/panel/api/nodes/list", nil)); strings.Contains(state, `"configDirty":true`) {
				return false, master.name + " has a push pending"
			}
		}
		return true, ""
	}
	// everywhere waits for one version on all four panels, and then sees it stay.
	everywhere := func(what string, want map[string]any) {
		t.Helper()
		same := func() (bool, string) {
			for _, p := range append([]*panel{first, second}, nodes...) {
				for i, port := range ports {
					ib, ok := p.inboundOnPort(port)
					if !ok {
						if p == nodes[1-i] {
							continue
						}
						return false, fmt.Sprintf("%s has no inbound on port %d", p.name, port)
					}
					client := ib.client(want["email"].(string))
					for key, value := range want {
						if got, expected := toJSON(t, client[key]), toJSON(t, value); got != expected {
							return false, fmt.Sprintf("%s has %s %s on port %d, want %s", p.name, key, got, port, expected)
						}
					}
				}
			}
			return quiet()
		}
		eventually(t, 150*time.Second, what, same)
		for range 12 {
			time.Sleep(time.Second)
			if ok, detail := same(); !ok {
				t.Fatalf("%s, but it did not stay: %s", what, detail)
			}
		}
	}
	version := func(name string, id string, quota int64, days int) map[string]any {
		return map[string]any{
			"email": name, "id": newUUID(id), "subId": "both-sub", "enable": true,
			"totalGB": quota << 30, "expiryTime": time.Now().Add(time.Duration(days) * 24 * time.Hour).UnixMilli(),
		}
	}

	eventually(t, settleTimeout, "both masters owe the nodes nothing", quiet)
	edited := version("both", "of-the-first", 7, 30)
	first.call(http.MethodPost, "/panel/api/clients/update/both", edited)
	everywhere("the second master follows the first", edited)

	renamed := version("both-renamed", "of-the-first", 9, 5)
	second.call(http.MethodPost, "/panel/api/clients/update/both", renamed)
	everywhere("the first master follows the second", renamed)

	nodes[0].call(http.MethodPost, "/panel/api/clients/update/both-renamed", version("only-there", "of-the-first", 1, 90))
	everywhere("the node gets the version of all the others back", renamed)
}

func toJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
