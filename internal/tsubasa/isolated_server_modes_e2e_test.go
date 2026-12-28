//go:build linux

package tsubasa

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestIsolatedServerModeOptions proves default isolation and explicit dual-stack opt-in.
// Independently authenticated peers and fake WAN stay within the guest.
func TestIsolatedServerModeOptions(t *testing.T) {
	requireIsolatedGuest(t)
	fixtureRun(t, "ip", "netns", "add", "ts-peer2")
	defer func() { _ = exec.Command("ip", "netns", "del", "ts-peer2").Run() }()
	fixtureRun(t, "ip", "link", "add", "peer2-host", "type", "veth", "peer", "name", "peer2-veth")
	defer func() { _ = exec.Command("ip", "link", "del", "peer2-host").Run() }()
	fixtureRun(t, "ip", "link", "set", "peer2-veth", "netns", "ts-peer2")
	fixtureRun(t, "ip", "addr", "add", "192.0.2.5/30", "dev", "peer2-host")
	fixtureRun(t, "ip", "link", "set", "peer2-host", "up")
	fixtureRun(t, "ip", "-n", "ts-peer2", "addr", "add", "192.0.2.6/30", "dev", "peer2-veth")
	fixtureRun(t, "ip", "-n", "ts-peer2", "link", "set", "peer2-veth", "up")
	fixtureRun(t, "ip", "-n", "ts-peer2", "link", "set", "lo", "up")
	// A real local default route, but no path outside the disposable guest.
	fixtureRun(t, "ip", "netns", "add", "ts-mode-egress")
	defer func() { _ = exec.Command("ip", "netns", "del", "ts-mode-egress").Run() }()
	fixtureRun(t, "ip", "link", "add", "mode-wan", "type", "veth", "peer", "name", "mode-wanpeer")
	defer func() { _ = exec.Command("ip", "link", "del", "mode-wan").Run() }()
	fixtureRun(t, "ip", "link", "set", "mode-wanpeer", "netns", "ts-mode-egress")
	fixtureRun(t, "ip", "addr", "add", "198.51.100.1/30", "dev", "mode-wan")
	fixtureRun(t, "ip", "link", "set", "mode-wan", "up")
	fixtureRun(t, "ip", "-n", "ts-mode-egress", "addr", "add", "198.51.100.2/30", "dev", "mode-wanpeer")
	fixtureRun(t, "ip", "-n", "ts-mode-egress", "link", "set", "mode-wanpeer", "up")
	fixtureRun(t, "ip", "-n", "ts-mode-egress", "link", "set", "lo", "up")
	fixtureRun(t, "ip", "-n", "ts-mode-egress", "addr", "add", "203.0.113.1/32", "dev", "lo")
	fixtureRun(t, "ip", "route", "add", "default", "via", "198.51.100.2", "dev", "mode-wan")
	defer func() {
		_ = exec.Command("ip", "route", "del", "default", "via", "198.51.100.2", "dev", "mode-wan").Run()
	}()
	fixtureRun(t, "ping", "-c", "1", "-W", "2", "203.0.113.1")
	gatewayBaseline := func() string {
		fwd, e := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
		if e != nil {
			t.Fatal(e)
		}
		return string(fwd) + fixtureRun(t, "iptables", "-t", "nat", "-S") + fixtureRun(t, "iptables", "-S")
	}
	before := gatewayBaseline()
	root, err := os.MkdirTemp("", "ts-modes-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	c := NewController(filepath.Join(root, "runtime"))
	defer c.Stop(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	const p1 = "isolated-mode-peer-one-secret"
	const p2 = "isolated-mode-peer-two-secret"
	disable := false
	hold, depth, tun := 125, 512, 1280
	roster := InboundSettings{
		TunnelAddress: "10.253.0.1/24", TunnelAddressV6: "fd09::1/64",
		Clients: []RosterClient{
			{Email: "one@example.invalid", Password: p1, AllowedIPs: []string{"10.253.0.2", "fd09::2"}, Enable: true},
			{Email: "two@example.invalid", Password: p2, AllowedIPs: []string{"10.253.0.3", "fd09::3"}, Enable: true},
		},
		Server: &ServerOptions{Gateway: &disable, Streams: &disable, ClientToClient: &disable, ReorderHoldMS: &hold, ReorderDepth: &depth, TunMTU: &tun},
	}
	reconcile := func() {
		t.Helper()
		b, e := json.Marshal(roster)
		if e != nil {
			t.Fatal(e)
		}
		d := InboundDraft{ID: 1, Enable: true, Binary: os.Getenv("TSUBASA_TEST_BINARY"), Port: 15300, Settings: string(b)}
		if e = c.Reconcile(ctx, d, time.Now()); e != nil {
			t.Fatal(e)
		}
		// Actual interface size, not merely parser acceptance.
		if !strings.Contains(fixtureRun(t, "ip", "link", "show", "tsub0"), "mtu 1280") {
			t.Fatal("configured TUN MTU not present")
		}
		if gatewayBaseline() != before {
			t.Fatal("gateway opt-out modified forwarding or NAT policy")
		}
	}
	peer := func(ns, addr, v4, v6, password string) func() {
		t.Helper()
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, os.Getenv("TSUBASA_TEST_BINARY"),
			"-mode", "client", "-tun-addr", v4+"/24,"+v6+"/64", "-server", addr+":15300",
			"-routes", "10.253.0.0/24,fd09::/64,203.0.113.1/32", "-fec", "-obfs")
		cmd.Env = append(os.Environ(), "TSUBASA_PASSWORD="+password)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return func() {
			_ = cmd.Process.Signal(os.Interrupt)
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	}
	ping := func(ns, dst string, v6, want bool, timeout time.Duration) {
		t.Helper()
		until := time.Now().Add(timeout)
		for time.Now().Before(until) {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			app := "ping"
			if v6 {
				app = "ping6"
			}
			e := exec.CommandContext(pctx, "ip", "netns", "exec", ns, app, "-c", "1", "-W", "1", dst).Run()
			pcancel()
			if e == nil {
				if !want {
					t.Fatalf("unexpected packet reachability from %s to %s", ns, dst)
				}
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		if want {
			t.Fatalf("no expected packet reachability from %s to %s", ns, dst)
		}
	}
	runPeers := func(allow bool) {
		t.Helper()
		stop1 := peer("peer", "192.0.2.1", "10.253.0.2", "fd09::2", p1)
		defer stop1()
		stop2 := peer("ts-peer2", "192.0.2.5", "10.253.0.3", "fd09::3", p2)
		defer stop2()
		ping("peer", "10.253.0.1", false, true, 20*time.Second)
		ping("peer", "fd09::1", true, true, 10*time.Second)
		ping("ts-peer2", "10.253.0.1", false, true, 20*time.Second)
		ping("ts-peer2", "fd09::1", true, true, 10*time.Second)
		// Real official endpoint sample, not just the synthetic Unix HTTP fixture.
		obs, err := c.ObserveUsers(ctx)
		if err != nil || obs.Generation == "" || obs.Generation != c.ReadyGeneration() || len(obs.Users) != 2 {
			t.Fatalf("official owned user observation failed: %v", err)
		}
		for _, row := range obs.Users {
			if row.BytesFromClient == 0 || row.BytesToClient == 0 {
				t.Fatal("official user observation did not account for known packet traffic")
			}
		}
		// Reachability only after explicit client-to-client opt-in.
		timeout := 5 * time.Second
		if allow {
			timeout = 10 * time.Second
		}
		ping("peer", "10.253.0.3", false, allow, timeout)
		ping("peer", "fd09::3", true, allow, timeout)
		if !allow {
			assertPeerTunnelRoute(t, "203.0.113.1", false)
			ping("peer", "203.0.113.1", false, false, 5*time.Second)
		}
	}
	reconcile()
	firstGeneration := c.ReadyGeneration()
	runPeers(false)
	enable := true
	roster.Server.ClientToClient = &enable
	reconcile()
	if c.ReadyGeneration() == "" || c.ReadyGeneration() == firstGeneration {
		t.Fatal("mode change did not establish a new generation")
	}
	runPeers(true)
	if err = c.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if gatewayBaseline() != before {
		t.Fatal("mode test left forwarding or NAT changes")
	}
	t.Log("verified default peer isolation, explicit dual-stack peer reachability, packet mode, TUN MTU, and gateway opt-out")
}
