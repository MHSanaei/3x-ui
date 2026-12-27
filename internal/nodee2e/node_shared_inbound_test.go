package nodee2e

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Two masters manage one node inbound. A full reconcile from one of them must not
// drop the clients the other added while the node was away.
func TestSharedInboundKeepsClientsOfBothMasters(t *testing.T) {
	bin := panelBinary(t)
	first, second := newPanel(t, bin, "shared-first"), newPanel(t, bin, "shared-second")
	node := newPanel(t, bin, "shared-node")
	for _, p := range []*panel{first, second, node} {
		p.start()
	}
	port := freePort(t)
	node.call(http.MethodPost, "/panel/api/inbounds/add",
		vlessInbound("shared", port, nil, vlessClient("base"), vlessClient("leaver")))
	rows := map[*panel]inboundView{}
	for _, master := range []*panel{first, second} {
		master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
			"name": node.name, "scheme": "http", "address": "127.0.0.1", "port": node.port, "basePath": "/",
			"apiToken": node.mintToken(master.name, "node-sync"), "enable": true, "allowPrivateAddress": true,
		})
		eventually(t, 90*time.Second, master.name+" adopts the shared inbound", func() (bool, string) {
			ib, ok := master.inboundOnPort(port)
			rows[master] = ib
			return ok && len(ib.emails()) == 2, fmt.Sprint(ib.emails())
		})
	}

	allSeeOffline := func() {
		t.Helper()
		node.stop()
		for _, master := range []*panel{first, second} {
			eventually(t, 60*time.Second, master.name+" sees the node offline", func() (bool, string) {
				state := string(master.call(http.MethodGet, "/panel/api/nodes/list", nil))
				return strings.Contains(state, `"status":"offline"`), state
			})
		}
	}
	allSettleOn := func(want ...string) {
		t.Helper()
		settled := func(p *panel) (bool, string) {
			ib, _ := p.inboundOnPort(port)
			got := ib.emails()
			return len(got) == len(want) && hasAll(got, want...), p.name + ": " + fmt.Sprint(got)
		}
		for _, p := range []*panel{node, first, second} {
			eventually(t, 60*time.Second, p.name+" lists "+fmt.Sprint(want), func() (bool, string) { return settled(p) })
		}
		// Two more sync rounds: neither master may take the other's client away again.
		time.Sleep(12 * time.Second)
		for _, p := range []*panel{node, first, second} {
			if ok, detail := settled(p); !ok {
				t.Fatalf("roster %v did not hold: %s", want, detail)
			}
		}
	}

	allSeeOffline()
	for master, email := range map[*panel]string{first: "of-first", second: "of-second"} {
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client": vlessClient(email), "inboundIds": []int{rows[master].Id},
		})
	}
	node.start()
	allSettleOn("base", "leaver", "of-first", "of-second")

	// A removal still travels with the full push, and only that client goes.
	allSeeOffline()
	first.call(http.MethodPost, "/panel/api/clients/leaver/detach", map[string]any{"inboundIds": []int{rows[first].Id}})
	node.start()
	allSettleOn("base", "of-first", "of-second")
}
