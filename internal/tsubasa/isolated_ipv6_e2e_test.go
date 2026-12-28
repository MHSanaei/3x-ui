//go:build linux

package tsubasa

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestIsolatedDualStackLifecycle verifies real v4/v6 tunnel traffic, v6 NAT
// to an isolated fake WAN, fixed-source authentication, password changes and
// expiry. It never uses a real external network.
func TestIsolatedDualStackLifecycle(t *testing.T) {
	requireIsolatedGuest(t)
	fixtureRun(t, "ip", "netns", "add", "ts-v6-egress")
	defer func() { _ = exec.Command("ip", "netns", "del", "ts-v6-egress").Run() }()
	fixtureRun(t, "ip", "link", "add", "wan6-ts", "type", "veth", "peer", "name", "wan6-peer")
	defer func() { _ = exec.Command("ip", "link", "del", "wan6-ts").Run() }()
	fixtureRun(t, "ip", "link", "set", "wan6-peer", "netns", "ts-v6-egress")
	fixtureRun(t, "ip", "link", "set", "wan6-ts", "up")
	fixtureRun(t, "ip", "-6", "addr", "add", "2001:db8:1::1/64", "dev", "wan6-ts", "nodad")
	fixtureRun(t, "ip", "-n", "ts-v6-egress", "link", "set", "wan6-peer", "up")
	fixtureRun(t, "ip", "-n", "ts-v6-egress", "link", "set", "lo", "up")
	fixtureRun(t, "ip", "-n", "ts-v6-egress", "-6", "addr", "add", "2001:db8:1::2/64", "dev", "wan6-peer", "nodad")
	fixtureRun(t, "ip", "-n", "ts-v6-egress", "-6", "addr", "add", "2001:db8:2::1/128", "dev", "lo", "nodad")
	fixtureRun(t, "ip", "-6", "route", "add", "default", "via", "2001:db8:1::2", "dev", "wan6-ts")
	fixtureRun(t, "ping6", "-c", "1", "-W", "2", "2001:db8:2::1")
	defer func() {
		_ = exec.Command("ip", "-6", "route", "del", "default", "via", "2001:db8:1::2", "dev", "wan6-ts").Run()
	}()
	baseline := func() string {
		fwd, err := os.ReadFile("/proc/sys/net/ipv6/conf/all/forwarding")
		if err != nil {
			t.Fatal(err)
		}
		return string(fwd) + fixtureRun(t, "ip", "-6", "route", "show") + fixtureRun(t, "nft", "list", "tables") + fixtureRun(t, "ip6tables", "-S") + fixtureRun(t, "ip6tables", "-t", "nat", "-S")
	}
	before := baseline()
	root, err := os.MkdirTemp("", "ts-v6-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	c := NewController(filepath.Join(root, "runtime"))
	defer c.Stop(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	const old = "isolated-v6-old-secret"
	const newer = "isolated-v6-new-secret"
	roster := InboundSettings{
		TunnelAddress: "10.253.0.1/24", TunnelAddressV6: "fd09::1/64",
		Clients: []RosterClient{{Email: "fixture@example.invalid", Password: old, AllowedIPs: []string{"10.253.0.2/32", "fd09::2/128"}, Enable: true}},
	}
	reconcile := func() {
		t.Helper()
		raw, e := json.Marshal(roster)
		if e != nil {
			t.Fatal(e)
		}
		d := InboundDraft{ID: 1, Enable: true, Binary: os.Getenv("TSUBASA_TEST_BINARY"), ListenIP: "192.0.2.1", Port: 15300, Settings: string(raw)}
		if e = c.Reconcile(ctx, d, time.Now()); e != nil {
			t.Fatal(e)
		}
	}
	peer := func(password, ipv6 string) func() {
		t.Helper()
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", "peer", os.Getenv("TSUBASA_TEST_BINARY"), "-mode", "client",
			"-tun-addr", "10.253.0.2/24,"+ipv6+"/64", "-server", "192.0.2.1:15300",
			"-routes", "10.253.0.0/24,fd09::/64,2001:db8:2::1/128", "-fec", "-obfs")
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
	ping := func(tt *testing.T, dst string, v6, want bool, timeout time.Duration) {
		tt.Helper()
		until := time.Now().Add(timeout)
		for time.Now().Before(until) {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			program := "ping"
			if v6 {
				program = "ping6"
			}
			e := exec.CommandContext(pctx, "ip", "netns", "exec", "peer", program, "-c", "1", "-W", "1", dst).Run()
			pcancel()
			if e == nil {
				if !want {
					tt.Fatal("revoked or unauthorized address transferred traffic")
				}
				return
			}
		}
		if want {
			tt.Fatalf("no authorized tunnel traffic to %s", dst)
		}
	}
	reconcile()
	func() {
		stop := peer(old, "fd09::2")
		defer stop()
		ping(t, "10.253.0.1", false, true, 20*time.Second)
		ping(t, "fd09::1", true, true, 10*time.Second)
		t.Run("routed-ipv6-egress", func(st *testing.T) {
			assertPeerTunnelRoute(st, "2001:db8:2::1", true)
			ping(st, "2001:db8:2::1", true, true, 10*time.Second)
		}) // no ULA return route at fake WAN
	}()
	func() { stop := peer(old, "fd09::3"); defer stop(); ping(t, "fd09::1", true, false, 5*time.Second) }()
	roster.Clients[0].Password = newer
	reconcile()
	func() {
		stop := peer(old, "fd09::2")
		defer stop()
		ping(t, "10.253.0.1", false, false, 5*time.Second)
		ping(t, "fd09::1", true, false, 5*time.Second)
	}()
	func() {
		stop := peer(newer, "fd09::2")
		defer stop()
		ping(t, "10.253.0.1", false, true, 20*time.Second)
		ping(t, "fd09::1", true, true, 10*time.Second)
		roster.Clients[0].ExpiryTime = time.Now().Add(-time.Second).UnixMilli()
		reconcile()
		if c.Running() {
			t.Fatal("expired dual-stack roster left core running")
		}
		ping(t, "fd09::1", true, false, 5*time.Second)
	}()
	if exec.Command("ip", "link", "show", "tsub0").Run() == nil {
		t.Fatal("dual-stack TUN remains after stop")
	}
	if after := baseline(); after != before {
		t.Fatalf("IPv6 route/firewall/forwarding state not restored:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	t.Log("verified dual-stack local access, fixed-address rejection, credential rotation, expiry and cleanup")
}
