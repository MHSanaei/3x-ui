package nodee2e

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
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

func adoptedOnPort(t *testing.T, master *panel, port int) (adopted inboundView) {
	t.Helper()
	eventually(t, 60*time.Second, fmt.Sprintf("%s adopts the inbound on port %d", master.name, port), func() (bool, string) {
		ib, ok := master.inboundOnPort(port)
		adopted = ib
		return ok, ""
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

// linkTo is an address of the node that only one master uses, so that master alone can be cut off.
func linkTo(t *testing.T, node *panel) (port int, cut *atomic.Bool) {
	t.Helper()
	target, err := url.Parse(node.url())
	if err != nil {
		t.Fatal(err)
	}
	cut = new(atomic.Bool)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cut.Load() {
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port, cut
}

// A master that was away owes the node its own change only. What it still has from before
// must not undo what another master did to the same inbound meanwhile.
func TestReturningMasterKeepsNewerChangesOfTheOther(t *testing.T) {
	bin := panelBinary(t)
	first, second := newPanel(t, bin, "stale-first"), newPanel(t, bin, "stale-second")
	node := newPanel(t, bin, "stale-node")
	for _, p := range []*panel{first, second, node} {
		p.start()
	}
	port, newPort, gonePort := freePort(t), freePort(t), freePort(t)
	node.call(http.MethodPost, "/panel/api/inbounds/add",
		vlessInbound("shared", port, nil, vlessClient("base"), vlessClient("leaver")))
	node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("gone", gonePort, nil, vlessClient("of-gone")))
	link, cut := linkTo(t, node)
	direct := node.port
	mine := adoptNodeInbound(t, first, node, port, 2)
	node.port = link
	adoptNodeInbound(t, second, node, port, 2)
	node.port = direct
	theirs, _ := second.inboundOnPort(port)
	gone := adoptedOnPort(t, first, gonePort)
	adoptedOnPort(t, second, gonePort)

	cut.Store(true)
	eventually(t, 60*time.Second, "the second master loses the node", func() (bool, string) {
		state := string(second.call(http.MethodGet, "/panel/api/nodes/list", nil))
		return strings.Contains(state, `"status":"offline"`), state
	})
	second.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": vlessClient("of-second"), "inboundIds": []int{theirs.Id},
	})
	edited := vlessClient("base")
	edited["totalGB"], edited["comment"] = 7<<30, "raised by the first"
	first.call(http.MethodPost, "/panel/api/clients/update/base", edited)
	first.call(http.MethodPost, "/panel/api/clients/leaver/detach", map[string]any{"inboundIds": []int{mine.Id}})
	moved := vlessInbound("renamed by the first", newPort, mine.NodeID, vlessClient("base"))
	first.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", mine.Id), moved)
	first.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/del/%d", gone.Id), nil)
	state := func(p *panel, want ...string) (bool, string) {
		if ib, ok := p.inboundOnPort(gonePort); ok {
			return false, fmt.Sprintf("%s still has the deleted inbound %d", p.name, ib.Id)
		}
		ib, ok := p.inboundOnPort(newPort)
		detail := fmt.Sprintf("%s: %q on %d has %v", p.name, ib.Remark, ib.Port, ib.clients())
		if !ok || ib.Remark != "renamed by the first" || len(ib.emails()) != len(want) || !hasAll(ib.emails(), want...) {
			return false, detail
		}
		for _, c := range ib.clients() {
			if c.email() == "base" && fmt.Sprint(c["totalGB"]) != fmt.Sprint(float64(7<<30)) {
				return false, detail
			}
		}
		return true, detail
	}
	eventually(t, 60*time.Second, "the node has the changes of the first master", func() (bool, string) { return state(node, "base") })

	cut.Store(false)
	for _, p := range []*panel{node, second, first} {
		eventually(t, 60*time.Second, p.name+" has the changes of both masters", func() (bool, string) { return state(p, "base", "of-second") })
	}
	time.Sleep(12 * time.Second)
	for _, p := range []*panel{node, first, second} {
		if ok, detail := state(p, "base", "of-second"); !ok {
			t.Fatalf("the changes did not hold: %s", detail)
		}
	}
}

// Only one of two panels cuts a client off. The other may say once more that it allows the client, but the two
// must not take turns: each cut-off ends every session on the node.
func TestPanelsThatDisagreeOnAClientDoNotTakeTurns(t *testing.T) {
	bin := panelBinary(t)
	first, second := newPanel(t, bin, "disagree-first"), newPanel(t, bin, "disagree-second")
	node := newPanel(t, bin, "disagree-node")
	for _, p := range []*panel{first, second, node} {
		p.start()
	}
	port := freePort(t)
	limited := vlessClient("limited")
	limited["totalGB"] = 1_000_000
	node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("shared", port, nil, limited, vlessClient("banned")))
	adoptNodeInbound(t, first, node, port, 2)
	adoptNodeInbound(t, second, node, port, 2)

	on := func(p *panel, email string) bool {
		ib, _ := p.inboundOnPort(port)
		enabled, _ := ib.client(email)["enable"].(bool)
		return enabled
	}
	// The second panel has usage of the first client from elsewhere, and its admin switches the other one off.
	second.call(http.MethodPost, "/panel/api/clients/updateTraffic/limited", map[string]any{"upload": 2_000_000, "download": 0})
	second.call(http.MethodPost, "/panel/api/clients/update/banned", map[string]any{"enable": false})
	eventually(t, 40*time.Second, "the node cuts both clients off", func() (bool, string) {
		l, b := on(node, "limited"), on(node, "banned")
		return !l && !b, fmt.Sprintf("limited %v, banned %v", l, b)
	})
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		for _, email := range []string{"limited", "banned"} {
			if on(node, email) {
				t.Fatalf("%s is on again at the node", email)
			}
			if !on(first, email) {
				t.Fatalf("%s is off at the panel that allows it", email)
			}
		}
	}
	// And it comes back as soon as the panel that kept it off allows it.
	second.call(http.MethodPost, "/panel/api/clients/update/banned", map[string]any{"enable": true})
	eventually(t, 30*time.Second, "the node switches the client on again", func() (bool, string) {
		return on(node, "banned"), ""
	})
}
