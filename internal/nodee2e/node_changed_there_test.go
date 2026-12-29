package nodee2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func waitNothingPending(t *testing.T, master *panel) {
	t.Helper()
	eventually(t, settleTimeout, "the node has nothing pending", func() (bool, string) {
		var nodes []struct {
			ConfigDirty bool   `json:"configDirty"`
			Status      string `json:"status"`
		}
		if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/nodes/list", nil), &nodes); err != nil || len(nodes) != 1 {
			t.Fatalf("nodes: %v %v", nodes, err)
		}
		return nodes[0].Status == "online" && !nodes[0].ConfigDirty, fmt.Sprintf("%+v", nodes[0])
	})
}

// The admin of a node works on it directly. The master follows without making anything a second time.
func TestMasterFollowsWhatTheNodesAdminDoes(t *testing.T) {
	bin := panelBinary(t)
	master, node := newPanel(t, bin, "there-master"), newPanel(t, bin, "there-node")
	master.start()
	node.start()
	kept, dropped := freePort(t), freePort(t)
	node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("kept", kept, nil, vlessClient("both")))
	node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("dropped", dropped, nil, vlessClient("there-one")))
	link, cut := linkTo(t, node)
	direct := node.port
	node.port = link
	enrollTrafficNode(t, master, node)
	node.port = direct
	row := adoptedOnPort(t, master, kept)
	adoptedOnPort(t, master, dropped)
	waitNothingPending(t, master)

	onMaster := func(what string, ok func(clientEntry) bool, email string) {
		t.Helper()
		eventually(t, settleTimeout, what, func() (bool, string) {
			ib, _ := master.inboundOnPort(dropped)
			c := ib.client(email)
			return c != nil && ok(c), fmt.Sprintf("the master has %v", ib.clients())
		})
	}
	renamed := vlessClient("there-one")
	renamed["email"] = "there-renamed"
	node.call(http.MethodPost, "/panel/api/clients/update/there-one", renamed)
	onMaster("the master renames the client", func(clientEntry) bool { return true }, "there-renamed")
	for _, enable := range []bool{false, true} {
		renamed["enable"] = enable
		node.call(http.MethodPost, "/panel/api/clients/update/there-renamed", renamed)
		onMaster(fmt.Sprintf("the client is switched to %t on the master", enable), func(c clientEntry) bool { return c["enable"] == enable }, "there-renamed")
	}
	waitNothingPending(t, master)

	// While apart, the node gives the port of an inbound it deletes to another, whose client the master deletes.
	cut.Store(true)
	eventually(t, 60*time.Second, "the master loses the node", func() (bool, string) {
		state := string(master.call(http.MethodGet, "/panel/api/nodes/list", nil))
		return strings.Contains(state, `"status":"offline"`), state
	})
	at := func(port int) int {
		ib, ok := node.inboundOnPort(port)
		if !ok {
			t.Fatalf("the node has no inbound on port %d", port)
		}
		return ib.Id
	}
	node.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/del/%d", at(dropped)), nil)
	left := at(kept)
	node.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", left), vlessInbound("kept", dropped, nil, vlessClient("both")))
	node.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": vlessClient("new-there"), "inboundIds": []int{left}})
	master.call(http.MethodPost, "/panel/api/clients/del/both", nil)
	cut.Store(false)
	settled := func() (bool, string) {
		detail := ""
		for _, p := range []*panel{node, master} {
			all := p.inbounds()
			if len(all) != 1 || all[0].Port != dropped || !slices.Equal(all[0].emails(), []string{"new-there"}) || p == master && all[0].Id != row.Id {
				detail += fmt.Sprintf("%s has %+v; ", p.name, all)
			}
		}
		return detail == "", detail
	}
	eventually(t, 90*time.Second, "both have the one inbound that is left", settled)
	waitNothingPending(t, master)
	if ok, detail := settled(); !ok {
		t.Fatalf("it did not stay: %s", detail)
	}
}

// Every Shadowsocks 2022 cipher needs a key of its own length, and a core does not start with one that is not.
func TestClientOnInboundsWithDifferentKeysRunsOnItsNode(t *testing.T) {
	bin := panelBinary(t)
	master, node := newPanel(t, bin, "keys-master"), newPanel(t, bin, "keys-node")
	master.start()
	node.start()
	enrollTrafficNode(t, master, node)
	nodeID := 1
	add := func(name, protocol, settings string) int {
		t.Helper()
		port := freePort(t)
		master.call(http.MethodPost, "/panel/api/inbounds/add", map[string]any{
			"remark": name, "enable": true, "port": port, "protocol": protocol, "nodeId": nodeID,
			"settings": settings, "streamSettings": tcpStream, "sniffing": `{}`,
		})
		return port
	}
	key := func(length int) string { return base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", length))) }
	ss := `{"method":"2022-blake3-aes-%d-gcm","password":"%s","network":"tcp","clients":[]}`
	ports := []int{
		add("trojan", "trojan", `{"clients":[]}`),
		add("ss128", "shadowsocks", fmt.Sprintf(ss, 128, key(16))), add("ss256", "shadowsocks", fmt.Sprintf(ss, 256, key(32))),
	}
	ids := make([]int, len(ports))
	for i, port := range ports {
		ib, _ := master.inboundOnPort(port)
		ids[i] = ib.Id
	}
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": map[string]any{"email": "keys", "enable": true, "password": "of-trojan"}, "inboundIds": ids[:1],
	})
	master.call(http.MethodPost, "/panel/api/clients/keys/attach", map[string]any{"inboundIds": ids[1:]})

	passwords := func(p *panel) (all []string) {
		for _, port := range ports {
			ib, _ := p.inboundOnPort(port)
			all = append(all, fmt.Sprint(ib.client("keys")["password"]))
		}
		return all
	}
	want := passwords(master)
	for i, length := range []int{16, 32} {
		if raw, err := base64.StdEncoding.DecodeString(want[i+1]); err != nil || len(raw) != length {
			t.Fatalf("%q is no key of %d bytes", want[i+1], length)
		}
	}
	if want[0] != "of-trojan" {
		t.Fatalf("the password on Trojan became %q", want[0])
	}
	served := func() (bool, string) {
		if got := passwords(node); !slices.Equal(got, want) {
			return false, fmt.Sprintf("the node has %q, want %q", got, want)
		}
		for _, port := range ports {
			if err := dialFixturePort(port); err != nil {
				return false, err.Error()
			}
		}
		return true, ""
	}
	eventually(t, settleTimeout, "the node runs the client on all three", served)
	waitNothingPending(t, master)
	node.call(http.MethodPost, "/panel/api/server/restartXrayService", nil)
	eventually(t, settleTimeout, "a core started anew takes the keys", served)
	if got := passwords(master); !slices.Equal(got, want) {
		t.Fatalf("the master has %q now, want %q", got, want)
	}
}

// A panel up to v3.13.0 gives a client one password for all its inbounds, whatever their entries say.
func TestOlderNodeServesTheKeyItsMasterShows(t *testing.T) {
	bin, old := panelBinary(t), os.Getenv("XUI_NODE_E2E_OLD_BINARY")
	if old == "" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires a baseline panel and Xray")
	}
	master, node := newPanel(t, bin, "one-key-master"), newPanel(t, old, "one-key-node")
	master.start()
	node.start()
	ports := []int{freePort(t), freePort(t), freePort(t)}
	key := func(length int) string { return base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", length))) }
	ss := `{"method":"2022-blake3-aes-%d-gcm","password":"%s","network":"tcp","clients":[]}`
	for i, settings := range []string{`{"clients":[]}`, fmt.Sprintf(ss, 128, key(16)), fmt.Sprintf(ss, 256, key(32))} {
		node.call(http.MethodPost, "/panel/api/inbounds/add", map[string]any{
			"remark": fmt.Sprint(i), "enable": true, "port": ports[i], "protocol": []string{"trojan", "shadowsocks", "shadowsocks"}[i],
			"settings": settings, "streamSettings": tcpStream, "sniffing": `{}`,
		})
	}
	enrollTrafficNode(t, master, node)
	var ids []int
	for _, port := range ports {
		ids = append(ids, adoptedOnPort(t, master, port).Id)
	}
	waitNothingPending(t, master)
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": map[string]any{"email": "keys", "enable": true, "password": "of-trojan"}, "inboundIds": ids[:1],
	})
	master.call(http.MethodPost, "/panel/api/clients/keys/attach", map[string]any{"inboundIds": ids[1:2]})
	if env, err := master.try(http.MethodPost, "/panel/api/clients/keys/attach", map[string]any{"inboundIds": ids[2:]}); err != nil || env.Success || !strings.Contains(env.Msg, "update the node first") {
		t.Fatalf("a key of another length for the same client: %+v, %v", env, err)
	}

	// served is what the core of the node was started with, by port.
	served := func() map[int]string {
		var config struct {
			Inbounds []struct {
				Port     int `json:"port"`
				Settings struct {
					Clients []struct{ Password string } `json:"clients"`
					Users   []struct{ Password string } `json:"users"`
				} `json:"settings"`
			} `json:"inbounds"`
		}
		if err := json.Unmarshal(node.call(http.MethodGet, "/panel/api/server/getConfigJson", nil), &config); err != nil {
			t.Fatal(err)
		}
		passwords := make(map[int]string)
		for _, ib := range config.Inbounds {
			for _, client := range append(ib.Settings.Clients, ib.Settings.Users...) {
				passwords[ib.Port] = client.Password
			}
		}
		return passwords
	}
	shown := func() (bool, string) {
		got := served()
		for _, port := range ports[:2] {
			ib, _ := master.inboundOnPort(port)
			if want := fmt.Sprint(ib.client("keys")["password"]); got[port] != want {
				return false, fmt.Sprintf("the node serves %q on port %d, its master shows %q", got[port], port, want)
			}
		}
		return got[ports[0]] == got[ports[1]], fmt.Sprint(got)
	}
	eventually(t, settleTimeout, "the node serves what the master shows", shown)
	waitNothingPending(t, master)
	node.call(http.MethodPost, "/panel/api/server/restartXrayService", nil)
	eventually(t, settleTimeout, "a core started anew listens", func() (bool, string) {
		for _, port := range ports[:2] {
			if err := dialFixturePort(port); err != nil {
				return false, err.Error()
			}
		}
		return shown()
	})
}

// Adding a client to one more inbound says nothing about its quota or deadline, which the node's admin may have
// changed since the master last heard of the node.
func TestClientJoinsAnInboundWithItsNewestLimits(t *testing.T) {
	bin := panelBinary(t)
	master, node := newPanel(t, bin, "join-master"), newPanel(t, bin, "join-node")
	master.start()
	node.start()
	ports := []int{freePort(t), freePort(t), freePort(t), freePort(t)}
	for i, clients := range [][]map[string]any{{vlessClient("joins")}, {vlessClient("other-1")}, {vlessClient("other-2")}} {
		node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound(fmt.Sprint("in", i), ports[i], nil, clients...))
	}
	link, cut := linkTo(t, node)
	direct := node.port
	node.port = link
	enrollTrafficNode(t, master, node)
	node.port = direct
	for _, port := range ports[:3] {
		adoptedOnPort(t, master, port)
	}
	waitNothingPending(t, master)
	attach := func(port int) {
		t.Helper()
		ib, ok := master.inboundOnPort(port)
		if !ok {
			t.Fatalf("the master has no inbound on port %d", port)
		}
		master.call(http.MethodPost, "/panel/api/clients/joins/attach", map[string]any{"inboundIds": []int{ib.Id}})
	}
	name := "joins"
	edit := func(p *panel, quota, expiry int64) {
		t.Helper()
		c := vlessClient("joins")
		c["email"], c["totalGB"], c["expiryTime"] = name, quota, expiry
		p.call(http.MethodPost, "/panel/api/clients/update/joins", c)
	}
	limitsOn := func(quota, expiry int64, ports ...int) {
		t.Helper()
		check := func() (bool, string) {
			for _, p := range []*panel{node, master} {
				for _, port := range ports {
					ib, _ := p.inboundOnPort(port)
					c := ib.client(name)
					if c == nil || ib.client("joins") != nil && name != "joins" || fmt.Sprintf("%.0f %.0f", c["totalGB"], c["expiryTime"]) != fmt.Sprint(quota, " ", expiry) {
						return false, fmt.Sprintf("%s has %v on port %d", p.name, c, port)
					}
				}
			}
			return true, ""
		}
		eventually(t, 90*time.Second, fmt.Sprintf("a quota of %d and a deadline of %d everywhere", quota, expiry), check)
		waitNothingPending(t, master)
		if ok, detail := check(); !ok {
			t.Fatalf("they did not stay: %s", detail)
		}
	}
	const gb = int64(1) << 30
	soon := time.Now().Add(100 * time.Hour).UnixMilli()

	edit(node, 5*gb, soon)
	attach(ports[1])
	limitsOn(5*gb, soon, ports[0], ports[1])

	cut.Store(true)
	eventually(t, 60*time.Second, "the master loses the node", func() (bool, string) {
		state := string(master.call(http.MethodGet, "/panel/api/nodes/list", nil))
		return strings.Contains(state, `"status":"offline"`), state
	})
	name = "joins-renamed"
	edit(node, 6*gb, soon+1000)
	attach(ports[2])
	master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("made here", ports[3], new(1), vlessClient("other-3")))
	attach(ports[3])
	cut.Store(false)
	limitsOn(6*gb, soon+1000, ports...)
}
