package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/net/proxy"

	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestManagedKernelWireGuardOutboundLifecycle(t *testing.T) {
	mode := os.Getenv("XRAY_WG_TUN_E2E")
	if mode == "" {
		t.Skip("set XRAY_WG_TUN_E2E to kernel or blocked in a disposable Linux network namespace")
	}
	binary := os.Getenv("XRAY_E2E_BINARY")
	if binary == "" {
		t.Fatal("XRAY_E2E_BINARY must point to the pinned Xray binary")
	}
	if mode != "kernel" && mode != "blocked" {
		t.Fatalf("unknown test environment %q", mode)
	}
	kernel := mode == "kernel"
	if xray.KernelTunBlocked() == kernel {
		t.Fatalf("kernel TUN preconditions do not match mode %q", mode)
	}

	setupConflictDB(t)
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	t.Cleanup(func() {
		if t.Failed() {
			for _, name := range []string{"peer.log", "managed.log"} {
				path := filepath.Join(dir, name)
				data, _ := os.ReadFile(path)
				t.Logf("%s: %s", name, data[max(0, len(data)-4000):])
			}
		}
	})
	if err := os.Symlink(binary, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	restore := SetXrayProcessForTest(nil)
	stopped := isManuallyStopped.Swap(false)
	t.Cleanup(func() {
		if process := currentXrayProcess(); process != nil {
			_ = process.Stop()
		}
		restore()
		isManuallyStopped.Store(stopped)
	})
	var sentinel *netlink.Dummy
	if kernel {
		sentinel = &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "xui-wg-sentinel"}}
		if err := netlink.LinkAdd(sentinel); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = netlink.LinkDel(sentinel) })
		_, subnet, err := net.ParseCIDR("192.0.2.0/24")
		if err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(sentinel); err != nil {
			t.Fatal(err)
		}
		if err := netlink.RouteAdd(&netlink.Route{LinkIndex: sentinel.Attrs().Index, Dst: subnet}); err != nil {
			t.Fatal(err)
		}
	}
	base := readWireGuardResources(t)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "wireguard fixture")
	}))
	defer origin.Close()

	type keypair struct{ secret, public string }
	newKey := func() keypair {
		secret, public, err := wgutil.GenerateWireguardKeypair()
		if err != nil {
			t.Fatal(err)
		}
		return keypair{secret, public}
	}
	peerKey, firstKey, secondKey := newKey(), newKey(), newKey()
	peerSocket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	peerPort := peerSocket.LocalAddr().(*net.UDPAddr).Port
	_ = peerSocket.Close()
	peer := xray.NewTestProcess(&xray.Config{
		LogConfig: fmt.Appendf(nil, `{"loglevel":"debug","error":%q}`, filepath.Join(dir, "peer.log")),
		InboundConfigs: []xray.InboundConfig{{
			Tag: "peer", Listen: []byte(`"127.0.0.1"`), Port: peerPort, Protocol: "wireguard",
			Settings: fmt.Appendf(nil, `{"secretKey":%q,"address":["10.252.0.1","fd52::1"],"peers":[
				{"publicKey":%q,"allowedIPs":["10.252.0.2/32","fd52::2/128"]},
				{"publicKey":%q,"allowedIPs":["10.252.0.3/32","fd52::3/128"]}]}`, peerKey.secret, firstKey.public, secondKey.public),
		}},
		OutboundConfigs: fmt.Appendf(nil, `[{"protocol":"freedom","tag":"origin","settings":{"redirect":%q,"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]`, origin.Listener.Addr().String()),
	}, filepath.Join(dir, "peer.json"))
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Stop() })
	if err := peer.CheckStartup(time.Second); err != nil {
		t.Fatal(err)
	}

	svc := &XrayService{}
	apiPort, firstPort, secondPort := freeLoopbackPort(t), freeLoopbackPort(t), freeLoopbackPort(t)
	restart := func(tag string, mtu int, includeFirst, includeSecond, userspace, invalid, unrelated bool) error {
		outbounds := []json.RawMessage{[]byte(`{"protocol":"freedom","tag":"direct"}`)}
		newOutbound := func(name string, key keypair, n int) json.RawMessage {
			mode := fmt.Sprint(userspace)
			if invalid {
				mode = `"true"`
			}
			return fmt.Appendf(nil, `{"protocol":"wireguard","tag":%q,"settings":{"noKernelTun":%s,"secretKey":%q,"address":["10.252.0.%d","fd52::%d"],"mtu":%d,
				"peers":[{"publicKey":%q,"endpoint":"127.0.0.1:%d","allowedIPs":["10.252.0.1/32","fd52::1/128"]}]}}`, name, mode, key.secret, n, n, mtu, peerKey.public, peerPort)
		}
		if includeFirst {
			outbounds = append(outbounds, newOutbound(tag, firstKey, 2))
		}
		if includeSecond {
			outbounds = append(outbounds, newOutbound("wg-b", secondKey, 3))
		}
		if unrelated {
			outbounds = append(outbounds, []byte(`{"protocol":"blackhole","tag":"unrelated"}`))
		}
		template := fmt.Sprintf(`{"log":{"loglevel":"debug","error":%q},"api":{"tag":"api","services":["HandlerService","RoutingService"]},
			"inbounds":[{"tag":"api","listen":"127.0.0.1","port":%d,"protocol":"tunnel","settings":{"rewriteAddress":"127.0.0.1"}},
				{"tag":"a","listen":"127.0.0.1","port":%d,"protocol":"socks","settings":{"auth":"password","accounts":[{"user":"probe","pass":"fixture"}]}},
				{"tag":"b","listen":"127.0.0.1","port":%d,"protocol":"socks","settings":{"auth":"password","accounts":[{"user":"probe","pass":"fixture"}]}}],
			"outbounds":%s,
			"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"},
				{"type":"field","inboundTag":["a"],"outboundTag":%q},
				{"type":"field","inboundTag":["b"],"outboundTag":%q}]}}`, filepath.Join(dir, "managed.log"), apiPort, firstPort, secondPort,
			mustJSON(t, outbounds), wireGuardFixtureTarget(tag, includeFirst), wireGuardFixtureTarget("wg-b", includeSecond))
		if err := svc.settingService.saveSetting("xrayTemplateConfig", template); err != nil {
			t.Fatal(err)
		}
		return svc.RestartXray(false)
	}

	for _, step := range []struct {
		name, tag                           string
		mtu                                 int
		first, second, userspace, unrelated bool
		kernelTunCount                      int
		cold                                bool
	}{
		{"start", "wg-a", 1420, false, false, false, false, 0, false},
		{"add", "wg-a", 1420, true, true, false, false, 2, true},
		{"replace", "wg-a", 1380, true, true, false, false, 2, true},
		{"rename", "wg-renamed", 1380, true, true, false, false, 2, true},
		{"unrelated", "wg-renamed", 1380, true, true, false, true, 2, false},
		{"no-op", "wg-renamed", 1380, true, true, false, true, 2, false},
		{"mode change", "wg-renamed", 1380, true, true, true, true, 0, true},
		{"kernel again", "wg-renamed", 1380, true, true, false, true, 2, true},
		{"remove first", "wg-renamed", 1380, false, true, false, true, 1, true},
		{"remove final", "wg-renamed", 1380, false, false, false, true, 0, true},
	} {
		before := currentXrayProcess()
		if kernel && step.name == "replace" {
			stopErr := errors.New("fixture: old core could not be stopped")
			svc.stopCore = func(process *xray.Process) error {
				if process != before {
					t.Fatal("restart tried to stop an unexpected child")
				}
				return stopErr
			}
			err := restart(step.tag, step.mtu-1, true, true, false, false, false)
			svc.stopCore = nil
			if !errors.Is(err, stopErr) || currentXrayProcess() != before || !before.IsRunning() {
				t.Fatalf("failed stop must preserve the live child: %v", err)
			}
			probeWireGuardTraffic(t, firstPort)
			probeWireGuardTraffic(t, secondPort)
		}
		begin := time.Now()
		if err := restart(step.tag, step.mtu, step.first, step.second, step.userspace, false, step.unrelated); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		current := currentXrayProcess()
		pid, _ := current.LifecycleState()
		wantTun := step.kernelTunCount
		if !kernel {
			wantTun = 0
		}
		if before != nil && (current != before) != (kernel && step.cold) {
			t.Fatalf("%s: unexpected process replacement: mode=%s replaced=%t", step.name, mode, current != before)
		}
		if before != nil && before != current && before.IsRunning() {
			t.Fatalf("%s: previous Xray still running", step.name)
		}
		resources := readWireGuardResources(t)
		if len(resources.tuns)-len(base.tuns) != wantTun ||
			resources.rules4 != base.rules4 || resources.rules6-base.rules6 != 2*wantTun ||
			resources.routes4-base.routes4 != wantTun || resources.routes6-base.routes6 != wantTun {
			t.Fatalf("%s: resource counts: now=%+v baseline=%+v expected TUNs=%d", step.name, resources, base, wantTun)
		}
		owned := wireGuardTunFDs(t, pid)
		for _, name := range resources.tuns {
			if !slices.Contains(base.tuns, name) && !slices.Contains(owned, name) {
				t.Fatalf("%s: Xray PID %d does not own %s, FDs=%v", step.name, pid, name, owned)
			}
		}
		if len(owned) != wantTun {
			t.Fatalf("%s: owned TUN FDs=%v, want %d", step.name, owned, wantTun)
		}
		if sentinel != nil {
			link, err := netlink.LinkByName(sentinel.Attrs().Name)
			if err != nil || link.Attrs().Index != sentinel.Attrs().Index {
				t.Fatalf("sentinel interface changed: %v", err)
			}
			routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
			if err != nil || !slices.ContainsFunc(routes, func(r netlink.Route) bool {
				return r.Dst != nil && r.Dst.String() == "192.0.2.0/24"
			}) {
				t.Fatalf("sentinel route changed: %v", err)
			}
		}
		if step.first {
			probeWireGuardTraffic(t, firstPort)
		}
		if step.second {
			probeWireGuardTraffic(t, secondPort)
		}
		t.Logf("%s: pid=%d tuns=%d fds=%d rules4=%d rules6=%d routes4=%d routes6=%d transition+probe=%s", step.name, pid, wantTun, len(owned),
			resources.rules4, resources.rules6, resources.routes4, resources.routes6, time.Since(begin).Round(time.Millisecond))
		if step.name == "add" {
			if err := restart(step.tag, step.mtu, true, true, false, true, false); err == nil || currentXrayProcess() != current || !current.IsRunning() {
				t.Fatalf("invalid quoted bool must preserve the live core: %v", err)
			}
			probeWireGuardTraffic(t, firstPort)
		}
		if !kernel && (step.first || step.second) {
			// The peer's HandshakeInitationRate limits new handshakes for the same key.
			// Consecutive hot swaps can otherwise hit it before the next probe.
			const peerHandshakeInterval = 20 * time.Millisecond
			time.Sleep(peerHandshakeInterval)
		}
	}
}

func wireGuardFixtureTarget(tag string, enabled bool) string {
	if enabled {
		return tag
	}
	return "direct"
}

type wireGuardResources struct {
	tuns                             []string
	rules4, rules6, routes4, routes6 int
}

func readWireGuardResources(t *testing.T) wireGuardResources {
	t.Helper()
	var result wireGuardResources
	links, err := netlink.LinkList()
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range links {
		if link.Type() == "tuntap" {
			result.tuns = append(result.tuns, link.Attrs().Name)
		}
	}
	for _, family := range []struct {
		af            int
		rules, routes *int
	}{{netlink.FAMILY_V4, &result.rules4, &result.routes4}, {netlink.FAMILY_V6, &result.rules6, &result.routes6}} {
		rules, err := netlink.RuleList(family.af)
		if err != nil {
			t.Fatal(err)
		}
		*family.rules = len(rules)
		routes, err := netlink.RouteListFiltered(family.af, &netlink.Route{}, netlink.RT_FILTER_TABLE)
		if err != nil {
			t.Fatal(err)
		}
		for _, route := range routes {
			if family.af == netlink.FAMILY_V6 {
				// The core adds one IPv6 default route in a dedicated table per TUN.
				if route.Table <= 255 || (route.Dst != nil && !route.Dst.IP.IsUnspecified()) {
					continue
				}
			}
			for _, link := range links {
				if route.LinkIndex == link.Attrs().Index && link.Type() == "tuntap" {
					*family.routes++
				}
			}
		}
	}
	return result
}

func wireGuardTunFDs(t *testing.T, pid int) []string {
	t.Helper()
	var owned []string
	dir := fmt.Sprintf("/proc/%d/fdinfo", pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if name, ok := strings.CutPrefix(line, "iff:"); ok {
				owned = append(owned, strings.TrimSpace(name))
			}
		}
	}
	return owned
}

func probeWireGuardTraffic(t *testing.T, port int) {
	t.Helper()
	dialer, err := proxy.SOCKS5("tcp", fmt.Sprintf("127.0.0.1:%d", port),
		&proxy.Auth{User: "probe", Password: "fixture"}, &net.Dialer{Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{DialContext: dialer.(proxy.ContextDialer).DialContext, DisableKeepAlives: true}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	for _, addr := range []string{"10.252.0.1", "[fd52::1]"} {
		resp, err := client.Get("http://" + addr + ":8080/")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(body) != "wireguard fixture" {
			t.Fatalf("got %q from %s, err=%v", body, addr, err)
		}
	}
}
