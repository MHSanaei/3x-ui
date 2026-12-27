package nodee2e

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
)

// adoptNodeInbound registers node on master and waits until master shows its inbound.
func adoptNodeInbound(t *testing.T, master, node *panel, port, clients int) inboundView {
	t.Helper()
	master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": node.name, "scheme": "http", "address": "127.0.0.1", "port": node.port, "basePath": "/",
		"apiToken": node.mintToken(master.name, "node-sync"), "enable": true, "allowPrivateAddress": true,
	})
	var adopted inboundView
	eventually(t, 90*time.Second, master.name+" adopts the shared inbound", func() (bool, string) {
		ib, ok := master.inboundOnPort(port)
		adopted = ib
		return ok && len(ib.emails()) == clients, fmt.Sprint(ib.emails())
	})
	return adopted
}

func takeNodeOffline(t *testing.T, node *panel, masters ...*panel) {
	t.Helper()
	node.stop()
	for _, master := range masters {
		eventually(t, 60*time.Second, master.name+" sees the node offline", func() (bool, string) {
			state := string(master.call(http.MethodGet, "/panel/api/nodes/list", nil))
			return strings.Contains(state, `"status":"offline"`), state
		})
	}
}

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
		rows[master] = adoptNodeInbound(t, master, node, port, 2)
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

	takeNodeOffline(t, node, first, second)
	for master, email := range map[*panel]string{first: "of-first", second: "of-second"} {
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client": vlessClient(email), "inboundIds": []int{rows[master].Id},
		})
	}
	node.start()
	allSettleOn("base", "leaver", "of-first", "of-second")

	// A removal still travels with the full push, and only that client goes.
	takeNodeOffline(t, node, first, second)
	first.call(http.MethodPost, "/panel/api/clients/leaver/detach", map[string]any{"inboundIds": []int{rows[first].Id}})
	node.start()
	allSettleOn("base", "of-first", "of-second")
}

// Masters allocate tunnel addresses on their own, so both hand out the same free one while the
// node is away. The node must still end up with one holder per address.
func TestSharedTunnelInboundGivesEveryClientItsOwnAddress(t *testing.T) {
	bin := panelBinary(t)
	first, second := newPanel(t, bin, "tunnel-first"), newPanel(t, bin, "tunnel-second")
	node := newPanel(t, bin, "tunnel-node")
	for _, p := range []*panel{first, second, node} {
		p.start()
	}
	port := freePort(t)
	node.call(http.MethodPost, "/panel/api/inbounds/add", map[string]any{
		"remark": "tunnel", "enable": true, "port": port, "protocol": "wireguard",
		"settings":       fmt.Sprintf(`{"mtu":1420,"secretKey":%q,"clients":[]}`, base64.StdEncoding.EncodeToString([]byte(newUUID("tunnel")[:32]))),
		"streamSettings": `{}`, "sniffing": `{}`,
	})
	rows := map[*panel]inboundView{}
	for _, master := range []*panel{first, second} {
		rows[master] = adoptNodeInbound(t, master, node, port, 0)
	}

	takeNodeOffline(t, node, first, second)
	addresses := func(p *panel) map[string]string {
		ib, _ := p.inboundOnPort(port)
		out := map[string]string{}
		for _, c := range ib.clients() {
			out[c.email()] = fmt.Sprint(c["allowedIPs"])
		}
		return out
	}
	for master, email := range map[*panel]string{first: "of-first", second: "of-second"} {
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client": map[string]any{"email": email, "enable": true}, "inboundIds": []int{rows[master].Id},
		})
	}
	if a, b := addresses(first)["of-first"], addresses(second)["of-second"]; a != b {
		t.Fatalf("masters allocated %s and %s apart; the scenario needs a collision", a, b)
	}

	node.start()
	settled := func() (bool, string) {
		want := addresses(node)
		detail := fmt.Sprintf("node %v, first %v, second %v", want, addresses(first), addresses(second))
		return len(want) == 2 && want["of-first"] != want["of-second"] &&
			maps.Equal(want, addresses(first)) && maps.Equal(want, addresses(second)), detail
	}
	eventually(t, 60*time.Second, "one address per client on all three panels", settled)
	time.Sleep(12 * time.Second)
	if ok, detail := settled(); !ok {
		t.Fatalf("addresses did not hold: %s", detail)
	}
}
