package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// serveInbounds stores rows and lets the running core have those that serve.
func serveInbounds(t *testing.T, rows map[*model.Inbound]bool) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	core := xray.NewTestProcess(&xray.Config{}, filepath.Join(dir, "core.json"))
	if err := core.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Stop() })
	t.Cleanup(SetXrayProcessForTest(core))
	for row, serves := range rows {
		row.UserId = 1
		if row.Protocol == "" {
			row.Protocol, row.Settings, row.StreamSettings = model.VLESS, `{"clients":[],"decryption":"none"}`, `{"network":"tcp","security":"none"}`
		}
		if err := database.GetDB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
		if serves {
			core.PutInbound(row.GenXrayInboundConfig())
		}
	}
}

func TestPushedFallbackLeadsToAnInboundThatServes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}
	setupConflictDB(t)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(&fakeNodeRuntime{})
	serveInbounds(t, map[*model.Inbound]bool{
		{Tag: "site", Enable: true, Port: 44400}:                                  true,
		{Tag: "loopback", Enable: true, Port: 44408, Listen: "127.0.0.1"}:         true,
		{Tag: "other-loopback", Enable: true, Port: 44409, Listen: "127.0.0.2"}:   true,
		{Tag: "one-address", Enable: true, Port: 44401, Listen: "10.0.0.7"}:       true,
		{Tag: "socket", Enable: true, Port: 44402, Listen: "/run/site.sock,0666"}: true,
		{Tag: "abstract", Enable: true, Port: 44411, Listen: "@@site"}:            true,
		// The core binds these two elsewhere than at /run/docker.sock.
		{Tag: "links", Enable: true, Port: 44412, Listen: "/run/shm/../docker.sock"}:                                                                  true,
		{Tag: "commas", Enable: true, Port: 44413, Listen: "/run/docker.sock,a,b"}:                                                                    true,
		{Tag: "datagrams", Enable: true, Port: 44403, Protocol: model.Hysteria, Settings: `{"clients":[]}`, StreamSettings: `{"network":"hysteria"}`}: true,
		{Tag: "off", Port: 44404}:                                 false,
		{Tag: "not-started", Enable: true, Port: 44405}:           false,
		{Tag: "off-socket", Port: 44406, Listen: "/run/off.sock"}: false,
		{Tag: "sidecar-relay", Enable: true, Port: 44407, Protocol: model.MTProto, Settings: `{"clients":[]}`}: true,
		{Tag: "core-api-port", Enable: true, Port: 62789}:                                                      true,
	})
	push := &InboundService{FromNodeSync: true}
	for dest, accepted := range map[string]bool{
		`44400`:             true,
		`"44400"`:           true,
		`"127.0.0.1:44400"`: true,
		`"localhost:44400"`: true,
		`"[::1]:44400"`:     true,
		`"10.0.0.7:44401"`:  true,
		`44408`:             true,
		`"localhost:44409"`: false,
		`"127.0.0.2:44409"`: true,
		`"/run/site.sock"`:  true,
		// The core dials the name as it is given, and the system follows links in it before "..".
		`"/run/lock/../site.sock"`: false,
		`"/run/site.sock,other"`:   false,
		`"/run/docker.sock"`:       false,
		`"@@site"`:                 true,
		`"@site"`:                  false,
		`"www.example.com:443"`:    true,
		`"10.0.0.5:44400"`:         false,
		`"0.0.0.0:44400"`:          true,
		`44401`:                    false,
		`"10.0.0.7:44400"`:         false,
		`"/run/other.sock"`:        false,
		`44403`:                    false,
		`44404`:                    false,
		`44405`:                    false,
		`"/run/off.sock"`:          false,
		`44407`:                    false,
		`62789`:                    false,
	} {
		_, _, err := push.AddInbound(&model.Inbound{
			Tag: "host", Enable: true, Port: 44410, Protocol: model.VLESS, StreamSettings: `{"network":"tcp","security":"none"}`,
			Settings: fmt.Sprintf(`{"clients":[],"decryption":"none","fallbacks":[{"dest":%s}]}`, dest),
		})
		if refused := errors.Is(err, wirecodec.InboundFallbackInvalid); refused == accepted || accepted && err != nil {
			t.Errorf("a fallback to %s: %v, want accepted=%t", dest, err, accepted)
		}
		if err := database.GetDB().Where("tag = ?", "host").Delete(&model.Inbound{}).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// The core's JSON reader folds more than ASCII case when it matches a key.
func TestPushedFieldsAreReadAsTheCoreReadsThem(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(&fakeNodeRuntime{})
	for _, key := range []string{"realitySettings", "REALITYSETTINGS", "reality\u017fettings"} {
		stream := fmt.Sprintf(`{"network":"tcp","security":"reality",%q:{"target":"10.0.0.5:443"}}`, key)
		var read struct {
			RealitySettings struct{ Target string }
		}
		if err := json.Unmarshal([]byte(stream), &read); err != nil || read.RealitySettings.Target == "" {
			t.Fatalf("%q does not name the field: %v", key, err)
		}
		err := validatePushedInbound(nil, &model.Inbound{Protocol: model.VLESS, Settings: `{"clients":[]}`, StreamSettings: stream}, nil)
		if err == nil || !strings.Contains(err.Error(), "may not set REALITY target") {
			t.Errorf("%q: %v, want it refused", key, err)
		}
	}
}

// fallbackHost is a node with a host and an inbound "site" that the host falls back to; nothing serves on idle.
func fallbackHost(t *testing.T, idle string, siteOn bool, dest string) *syncedNode {
	t.Helper()
	host, site := identityInbound("in-443-tcp", 443, "host", oursUUID, 700), identityInbound("in-445-tcp", 445, "site", heldUUID, 5)
	host.StreamSettings, site.Enable = fallbackHostStream, siteOn
	n := newSyncedNode(t, "all", nil, host, site)
	n.remote.idle = idle
	n.fallBack("host", "site", dest)
	return n
}

func (n *syncedNode) fallBack(host, child, dest string) {
	n.t.Helper()
	if err := (&FallbackService{}).SetByMaster(n.row(host).Id, []FallbackInput{{ChildId: n.row(child).Id, Dest: dest}}); err != nil {
		n.t.Fatal(err)
	}
}

func (n *syncedNode) switchOn(remark string, on bool) {
	n.t.Helper()
	if _, err := n.svc.SetInboundEnable(n.row(remark).Id, on); err != nil {
		n.t.Fatal(err)
	}
}

func (n *syncedNode) expectDests(when string, want ...string) {
	n.t.Helper()
	there := n.remote.inbounds()
	host := slices.IndexFunc(there, func(ib model.Inbound) bool { return ib.Remark == "host" })
	if host < 0 {
		n.t.Fatalf("%s: the node has no host", when)
	}
	assertFallbackDests(n.t, when, there[host].Settings, want...)
}

// A rule to an inbound that is off leads nowhere, so its host gets it once that is on.
func TestHostGetsItsFallbackWhenTheInboundIsOn(t *testing.T) {
	n := fallbackHost(t, "445", false, "")
	n.sync()
	n.expectDests("while it is off")
	if reloadNode(t, n.node.Id).ConfigDirty {
		t.Error("the node still waits for its config")
	}
	n.switchOn("host", false)
	if n.remote.inbounds()[0].Enable {
		t.Error("the host is still on right after it was switched off")
	}
	n.switchOn("host", true)
	n.remote.idle = ""
	n.switchOn("site", true)
	n.sync()
	n.expectDests("once it is on", "127.0.0.1:445")

	// Off again, the rule stays: without it the host would be set up anew and drop its connections.
	n.switchOn("site", false)
	n.remote.idle = "445"
	n.edit("host", func(ib *model.Inbound) { ib.Total = 12345 })
	n.remote.writes(true)
	n.sync()
	n.expectDests("off again", "127.0.0.1:445")
	n.remote.mu.Lock()
	if slices.Contains(n.remote.log, "list") {
		t.Errorf("read every inbound of the node whole to change a total: %q", n.remote.log)
	}
	n.remote.mu.Unlock()
	if got := n.remote.inbounds()[0].Total; got != 12345 {
		t.Errorf("the host has a total of %d, want 12345", got)
	}
	n.remote.mu.Lock()
	n.remote.rows[1].Total = 777
	n.remote.mu.Unlock()
	n.tick()
	n.edit("host", func(ib *model.Inbound) { ib.ExpiryTime = 4102444800000 })
	n.sync()
	n.expectDests("edited on both sides", "127.0.0.1:445")
}

// The node's admin can switch the inbound on as well, and edit the host in the same moment.
func TestFallbackFollowsWhenTheNodeSwitchesItsInboundOn(t *testing.T) {
	site, host := identityInbound("in-445-tcp", 445, "site", heldUUID, 5), identityInbound("in-443-tcp", 443, "host", oursUUID, 700)
	host.StreamSettings, site.Enable = fallbackHostStream, false
	n := newSyncedNode(t, "all", nil, site, host)
	n.remote.idle = "445"
	n.fallBack("host", "site", "")
	n.sync()

	n.remote.idle = ""
	n.remote.mu.Lock()
	n.remote.rows[1].Enable, n.remote.rows[2].Total = true, 777
	n.remote.mu.Unlock()
	n.tick()
	n.tick()
	n.expectDests("once it is on", "127.0.0.1:445")
}

// Only the node knows that nothing serves there: its core is down, or another program has the port. Everything
// else about the host still arrives, and the rule is tried again after its delay.
func TestARefusedFallbackHoldsBackNothingElse(t *testing.T) {
	for name, tc := range map[string]struct {
		siteOn bool
		dest   string
	}{
		"an inbound that did not start": {siteOn: true},
		"a typed address nobody has":    {dest: "127.0.0.1:445"},
	} {
		t.Run(name, func(t *testing.T) {
			n := fallbackHost(t, "445", tc.siteOn, tc.dest)
			n.sync()
			n.switchOn("host", false)
			n.tick()
			if got, want := n.remote.state(), "1:in-443-tcp:443:host:700:off"; !strings.HasPrefix(got, want) {
				t.Errorf("the node has %s, want %s", got, want)
			}
			if !reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the missing rule is not owed any more")
			}
			n.remote.writes(true)
			n.tick()
			if again := n.remote.writes(false); len(again) > 0 {
				t.Errorf("pushed again before the delay has passed: %q", again)
			}
			n.remote.writes(true)
			n.sync()
			if again := n.remote.writes(false); len(again) != 1 {
				t.Errorf("a new try pushed %q, want the rule tried and the rest left alone", again)
			}
			n.remote.idle = ""
			n.sync()
			n.expectDests("once something serves there", "127.0.0.1:445")
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node still waits for its config")
			}
		})
	}
}

// Nobody listens on 8080 of the node. The rule beside that one is a working one that gets edited, or a new one.
func TestARefusedFallbackHoldsBackNoOtherRule(t *testing.T) {
	for name, tc := range map[string]struct {
		asV3130, there bool
		want           []string
	}{
		"an edited rule":            {there: true, want: []string{"127.0.0.1:445"}},
		"a new rule":                {want: []string{"127.0.0.1:445"}},
		"an edited rule on v3.13.0": {asV3130: true, there: true, want: []string{"127.0.0.1:445"}},
		"a new rule on v3.13.0":     {asV3130: true},
	} {
		t.Run(name, func(t *testing.T) {
			n := fallbackHost(t, "8080", true, "")
			n.remote.asV3130 = tc.asV3130
			if !tc.there {
				if err := (&FallbackService{}).SetByMaster(n.row("host").Id, nil); err != nil {
					t.Fatal(err)
				}
			}
			n.sync()
			if err := (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{
				{ChildId: n.row("site").Id, Path: "/edited"}, {Dest: "127.0.0.1:8080"},
			}); err != nil {
				t.Fatal(err)
			}
			n.sync()
			n.sync()
			n.expectDests("beside a refused one", tc.want...)
			if rules := settingsFallbacks(n.remote.inbounds()[0].Settings); len(rules) == 1 && rules[0]["path"] != "/edited" {
				t.Errorf("the node has %v, want the edited rule", rules)
			}
			if !reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the refused rule is not owed any more")
			}
		})
	}
}

// The host is the older one; what it falls back to has to be there first.
func TestANodeSetUpAnewGetsTheHostLast(t *testing.T) {
	n := fallbackHost(t, "", true, "")
	n.sync()
	n.remote.knowsServing = true
	n.remote.restore(1)
	if err := database.GetDB().Where("1 = 1").Delete(&model.NodeInboundBase{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&NodeService{}).MarkNodeDirty(n.node.Id); err != nil {
		t.Fatal(err)
	}
	n.remote.writes(true)
	n.sync()
	if got := n.remote.writes(false); len(got) != 2 {
		t.Errorf("made both with %q, want one request each", got)
	}
	n.expectDests("set up anew", "127.0.0.1:445")
}

// A new host is made on the node without the rule that nothing serves yet.
func TestANewHostDoesNotWaitForItsFallback(t *testing.T) {
	for _, asV3130 := range []bool{false, true} {
		n := fallbackHost(t, "445", true, "")
		n.remote.asV3130 = asV3130
		n.remote.mu.Lock()
		delete(n.remote.rows, 1)
		n.remote.mu.Unlock()
		n.edit("host", func(ib *model.Inbound) { ib.Total = 12345 })
		n.sync()
		if got := n.remote.state(); !strings.Contains(got, "in-443-tcp:443:host") {
			t.Errorf("a node of v3.13.0: %t: it has %s, want the host there too", asV3130, got)
		}
	}
}

// A host the node refuses for a reason of its own keeps its delay, whatever its rules.
func TestARefusedHostWithAFallbackIsNotPushedEveryPass(t *testing.T) {
	for _, asV3130 := range []bool{false, true} {
		n := fallbackHost(t, "445", true, "")
		n.remote.asV3130 = asV3130
		n.remote.refuse = func(ib *model.Inbound) bool {
			return ib.Remark == "host" && !strings.Contains(ib.Settings, "127.0.0.1:445")
		}
		n.setStatus("offline")
		n.edit("host", func(ib *model.Inbound) { ib.Total = 12345 })
		n.setStatus("online")
		n.remote.writes(true)
		for range 4 {
			n.tick()
		}
		if got := n.remote.writes(false); len(got) != 2 {
			t.Errorf("a node of v3.13.0: %t: pushed %d times in four passes, want once with the rule and once without: %q", asV3130, len(got), got)
		}
	}
}

// Each time a rule leaves or comes back the node sets the host up anew, which drops everyone on it.
func TestAWorkingFallbackStaysWhileItsInboundIsOff(t *testing.T) {
	const refusedBeside = "beside a refused one"
	for name, change := range map[string]func(*syncedNode){
		refusedBeside: func(n *syncedNode) {
			if err := (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{ChildId: n.row("site").Id}, {Dest: "127.0.0.1:8080"}}); err != nil {
				n.t.Fatal(err)
			}
		},
		"beside a new one to another that is off": func(n *syncedNode) {
			if err := (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{ChildId: n.row("site").Id}, {ChildId: n.row("later").Id, Path: "/later"}}); err != nil {
				n.t.Fatal(err)
			}
		},
		"with the host edited": func(n *syncedNode) {
			n.edit("host", func(ib *model.Inbound) { ib.Sniffing = `{"enabled":true,"destOverride":["http"]}` })
		},
	} {
		t.Run(name, func(t *testing.T) {
			host, site := identityInbound("in-443-tcp", 443, "host", oursUUID, 700), identityInbound("in-445-tcp", 445, "site", heldUUID, 5)
			later := identityInbound("in-446-tcp", 446, "later", privateUUID, 5)
			host.StreamSettings, later.Enable = fallbackHostStream, false
			n := newSyncedNode(t, "all", nil, host, site, later)
			n.remote.idle, n.remote.knowsServing = "8080", true
			n.fallBack("host", "site", "")
			n.sync()
			n.switchOn("site", false)
			change(n)
			n.expectDests("right after the change", "127.0.0.1:445")
			n.sync()
			n.sync()
			n.expectDests("while its inbound is off", "127.0.0.1:445")
			if owed := reloadNode(t, n.node.Id).ConfigDirty; owed != (name == refusedBeside) {
				t.Errorf("the node still waits for its config: %t", owed)
			}
		})
	}
}

// Its new port is another inbound's on the node, so the host stays in its old place for now.
func TestAHostInItsOldPlaceGetsTheRestWithoutItsFallback(t *testing.T) {
	n := fallbackHost(t, "445", true, "")
	n.sync()
	own := identityInbound("own", 446, "own", privateUUID, 0)
	own.Id = 9
	n.remote.mu.Lock()
	n.remote.rows[9] = &own
	n.remote.mu.Unlock()
	n.setStatus("offline")
	n.edit("host", func(ib *model.Inbound) { ib.Port, ib.Tag, ib.Total = 446, "in-446-tcp", 12345 })
	n.setStatus("online")
	n.sync()
	if got := n.remote.inbounds()[0]; got.Port != 443 || got.Total != 12345 {
		t.Errorf("the host has port %d and a total of %d, want 443 and 12345", got.Port, got.Total)
	}
}

// Two hosts that swap ports are tried where they are first, and none may stay set aside for a rule.
func TestHostsWithARefusedFallbackSwapPorts(t *testing.T) {
	for name, tags := range map[string][2]string{"tags of the panel": {"in-443-tcp", "in-444-tcp"}, "tags of their own": {"alpha", "beta"}} {
		for _, siteOn := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, inbound on: %t", name, siteOn), func(t *testing.T) {
				first, second := identityInbound(tags[0], 443, "first", oursUUID, 700), identityInbound(tags[1], 444, "second", privateUUID, 5)
				site := identityInbound("in-445-tcp", 445, "site", heldUUID, 5)
				first.StreamSettings, second.StreamSettings, site.Enable = fallbackHostStream, fallbackHostStream, siteOn
				n := newSyncedNode(t, "all", nil, first, second, site)
				n.remote.idle = "445"
				n.fallBack("first", "site", "")
				n.fallBack("second", "site", "")
				n.sync()
				n.setStatus("offline")
				n.movePort("first", 555)
				n.movePort("second", 443)
				n.movePort("first", 444)
				n.setStatus("online")
				n.sync()
				there := n.remote.inbounds()
				if there[0].Port != 444 || there[1].Port != 443 || !there[0].Enable || !there[1].Enable {
					t.Fatalf("the node has %s, want the ports swapped and both on", n.remote.state())
				}
			})
		}
	}
}
