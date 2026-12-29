package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
		{Tag: "site", Enable: true, Port: 44400}:                                                                                                      true,
		{Tag: "one-address", Enable: true, Port: 44401, Listen: "10.0.0.7"}:                                                                           true,
		{Tag: "socket", Enable: true, Port: 44402, Listen: "/run/site.sock,0666"}:                                                                     true,
		{Tag: "datagrams", Enable: true, Port: 44403, Protocol: model.Hysteria, Settings: `{"clients":[]}`, StreamSettings: `{"network":"hysteria"}`}: true,
		{Tag: "off", Port: 44404}:                                 false,
		{Tag: "not-started", Enable: true, Port: 44405}:           false,
		{Tag: "off-socket", Port: 44406, Listen: "/run/off.sock"}: false,
		{Tag: "sidecar-relay", Enable: true, Port: 44407, Protocol: model.MTProto, Settings: `{"clients":[]}`}: true,
		{Tag: "core-api-port", Enable: true, Port: 62789}:                                                      true,
	})
	push := &InboundService{FromNodeSync: true}
	for dest, accepted := range map[string]bool{
		`44400`:                 true,
		`"44400"`:               true,
		`"127.0.0.1:44400"`:     true,
		`"localhost:44400"`:     true,
		`"[::1]:44400"`:         true,
		`"10.0.0.7:44401"`:      true,
		`"/run/site.sock"`:      true,
		`"www.example.com:443"`: true,
		`"10.0.0.5:44400"`:      false,
		`"0.0.0.0:44400"`:       true,
		`44401`:                 false,
		`"10.0.0.7:44400"`:      false,
		`"/run/other.sock"`:     false,
		`44403`:                 false,
		`44404`:                 false,
		`44405`:                 false,
		`"/run/off.sock"`:       false,
		`44407`:                 false,
		`62789`:                 false,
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

// A node takes a fallback only to what serves there. A rule to an inbound that is off must not hold up its host.
func TestHostReachesTheNodeWithoutTheFallbackToAnInboundThatIsOff(t *testing.T) {
	host, off := identityInbound("in-443-tcp", 443, "host", oursUUID, 700), identityInbound("in-445-tcp", 445, "off", heldUUID, 5)
	host.StreamSettings, off.Enable = fallbackHostStream, false
	n := newSyncedNode(t, "all", nil, host, identityInbound("in-444-tcp", 444, "site", privateUUID, 5), off)
	n.remote.idle = "445"
	if err := (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{ChildId: n.row("site").Id}, {ChildId: n.row("off").Id, Path: "/off"}}); err != nil {
		t.Fatal(err)
	}
	n.sync()
	assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, "127.0.0.1:444")
	if reloadNode(t, n.node.Id).ConfigDirty {
		t.Error("the node still waits for its config")
	}
	pushes := len(n.claims)
	if err := (&NodeService{}).MarkNodeDirty(n.node.Id); err != nil {
		t.Fatal(err)
	}
	n.sync()
	if again := n.claims[pushes:]; len(again) > 0 {
		t.Errorf("the refused rule was pushed again: %q", again)
	}

	n.remote.idle = ""
	if _, err := n.svc.SetInboundEnable(n.row("off").Id, true); err != nil {
		t.Fatal(err)
	}
	n.sync()
	assertFallbackDests(t, "the node once both are on", n.remote.inbounds()[0].Settings, "127.0.0.1:444", "127.0.0.1:445")

	// Off again, the rule stays: without it the host would be set up anew and drop its connections.
	if _, err := n.svc.SetInboundEnable(n.row("off").Id, false); err != nil {
		t.Fatal(err)
	}
	n.sync()
	assertFallbackDests(t, "the node with one off again", n.remote.inbounds()[0].Settings, "127.0.0.1:444", "127.0.0.1:445")
}

// The node's admin can switch the inbound on as well; the rule its host lacks is owed from then on.
func TestFallbackFollowsWhenTheNodeSwitchesItsInboundOn(t *testing.T) {
	host, off := identityInbound("in-443-tcp", 443, "host", oursUUID, 700), identityInbound("in-445-tcp", 445, "off", heldUUID, 5)
	host.StreamSettings, off.Enable = fallbackHostStream, false
	n := newSyncedNode(t, "all", nil, host, off)
	n.remote.idle = "445"
	if err := (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{ChildId: n.row("off").Id}}); err != nil {
		t.Fatal(err)
	}
	n.sync()
	assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings)

	n.remote.idle = ""
	n.remote.mu.Lock()
	n.remote.rows[2].Enable = true
	n.remote.mu.Unlock()
	n.sync()
	n.sync()
	assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, "127.0.0.1:445")
}

// Two hosts that swap ports are tried where they are first, and wait there while a push is refused.
func TestHostsWithAnIdleFallbackSwapPorts(t *testing.T) {
	first, second := identityInbound("in-443-tcp", 443, "first", oursUUID, 700), identityInbound("in-444-tcp", 444, "second", privateUUID, 5)
	off := identityInbound("in-445-tcp", 445, "off", heldUUID, 5)
	first.StreamSettings, second.StreamSettings, off.Enable = fallbackHostStream, fallbackHostStream, false
	n := newSyncedNode(t, "all", nil, first, second, off)
	n.remote.idle = "445"
	for _, remark := range []string{"first", "second"} {
		if err := (&FallbackService{}).SetByMaster(n.row(remark).Id, []FallbackInput{{ChildId: n.row("off").Id}}); err != nil {
			t.Fatal(err)
		}
	}
	n.sync()
	n.setStatus("offline")
	n.movePort("first", 555)
	n.movePort("second", 443)
	n.movePort("first", 444)
	n.setStatus("online")
	n.sync()
	if got, want := n.remote.state(), "1:in-444-tcp:444:first:700 2:in-443-tcp:443:second:5 3:in-445-tcp:445:off:5:off"; got != want {
		t.Fatalf("the node has %s, want %s", got, want)
	}
}
