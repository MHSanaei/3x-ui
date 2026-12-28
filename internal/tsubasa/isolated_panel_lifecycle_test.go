//go:build linux

package tsubasa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestControllerEarlyChildExitReadiness(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "tsubasa-tun")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n[ \"$3\" = -check ] && exit 0\nexit 7\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("", "ts-exit-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	c := NewController(root)
	c.preflight = func(Config) error { return nil }
	c.resolveBinary = func(p string) (string, error) { return p, nil }
	c.verifyVersion = func(context.Context, string) error { return nil }
	c.probe = func(ctx context.Context, _ *Prepared) error { <-ctx.Done(); return ctx.Err() }
	d := serverOptionsDraft(t, "")
	d.Binary = binary
	start := time.Now()
	err = c.Reconcile(context.Background(), d, start)
	if err == nil || time.Since(start) > 3*time.Second || c.Running() || c.prepared != nil {
		t.Fatalf("early child exit did not fail promptly and safely: %v", err)
	}
}

type panelFixtureReady struct {
	PID    int
	Socket string
}

// TestOwnedPanelFixture is a helper subprocess used only by the disposable
// guest test below. Killing the helper (not its child) simulates panel death.
func TestOwnedPanelFixture(t *testing.T) {
	if os.Getenv("TSUBASA_PANEL_FIXTURE") != "1" {
		t.Skip("subprocess helper")
	}
	requireIsolatedGuest(t)
	root := os.Getenv("TSUBASA_PANEL_FIXTURE_ROOT")
	if root == "" {
		t.Fatal("fixture root missing")
	}
	c := NewController(filepath.Join(root, "runtime"))
	defer c.Stop(context.Background())
	d := serverOptionsDraft(t, "")
	d.Binary = os.Getenv("TSUBASA_TEST_BINARY")
	// The wildcard single port is precisely where upstream automatic free-port
	// redirection could otherwise expand the scope. The managed config disables it.
	d.ListenIP = ""
	d.Settings = `{"tunnelAddress":"10.253.0.1/24","clients":[{"email":"fixture@example.invalid","password":"isolated-panel-fixture-secret","allowedIPs":["10.253.0.2"],"enable":true}]}`
	if err := c.Reconcile(context.Background(), d, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(panelFixtureReady{PID: c.manager.pid(), Socket: c.prepared.SocketPath})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "ready.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(time.Second)
	}
}

func requireIsolatedGuest(t *testing.T) {
	t.Helper()
	if os.Getenv("TSUBASA_ISOLATED_E2E") != "1" {
		t.Skip("requires disposable no-external-network Linux VM fixture")
	}
	marker, err := os.ReadFile("/etc/tsubasa-isolated-e2e")
	if err != nil || string(marker) != "disposable-no-external-network\n" {
		t.Fatal("isolated guest marker missing")
	}
	if os.Getenv("TSUBASA_TEST_BINARY") == "" {
		t.Fatal("official binary required")
	}
}

func fixtureRun(t *testing.T, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("fixture command %s failed: %v: %s", name, err, out)
	}
	return string(out)
}

// Wait for the official client's requested route to appear, rather than
// mistaking a transient TUN address ping during failed route setup for egress.
func assertPeerTunnelRoute(t *testing.T, dst string, ipv6 bool) {
	t.Helper()
	args := []string{"-n", "peer"}
	if ipv6 {
		args = append(args, "-6")
	}
	args = append(args, "route", "get", dst)
	until := time.Now().Add(10 * time.Second)
	for time.Now().Before(until) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput()
		cancel()
		if err == nil && strings.Contains(string(out), "dev tsub0") {
			t.Logf("verified client tunnel route: %s", strings.TrimSpace(string(out)))
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("official client did not install the requested route to %s", dst)
}

func processExited(pid int) bool {
	p, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	i := strings.LastIndexByte(string(p), ')')
	if i < 0 {
		return false
	}
	fields := strings.Fields(string(p[i+1:]))
	return len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X")
}

// TestIsolatedPanelDeathAndFirewall proves actual managed official binary
// behavior: only explicit ingress, normal tunneled gateway NAT, and exact
// child/route/control cleanup after abrupt parent exit. Both veth endpoints
// and the documentation-address egress namespace stay entirely in the guest.
func TestIsolatedPanelDeathAndFirewall(t *testing.T) {
	requireIsolatedGuest(t)
	// A local fake WAN/egress, with no route back to the tunnel source network.
	fixtureRun(t, "ip", "netns", "add", "ts-egress")
	defer func() { _ = exec.Command("ip", "netns", "del", "ts-egress").Run() }()
	fixtureRun(t, "ip", "link", "add", "wan-ts", "type", "veth", "peer", "name", "wan-peer")
	defer func() { _ = exec.Command("ip", "link", "del", "wan-ts").Run() }()
	fixtureRun(t, "ip", "link", "set", "wan-peer", "netns", "ts-egress")
	fixtureRun(t, "ip", "addr", "add", "198.51.100.1/30", "dev", "wan-ts")
	fixtureRun(t, "ip", "link", "set", "wan-ts", "up")
	fixtureRun(t, "ip", "-n", "ts-egress", "addr", "add", "198.51.100.2/30", "dev", "wan-peer")
	fixtureRun(t, "ip", "-n", "ts-egress", "link", "set", "wan-peer", "up")
	fixtureRun(t, "ip", "-n", "ts-egress", "link", "set", "lo", "up")
	fixtureRun(t, "ip", "-n", "ts-egress", "addr", "add", "203.0.113.1/32", "dev", "lo")
	fixtureRun(t, "ip", "route", "add", "default", "via", "198.51.100.2", "dev", "wan-ts")
	fixtureRun(t, "ping", "-c", "1", "-W", "2", "203.0.113.1")
	defer func() {
		_ = exec.Command("ip", "route", "del", "default", "via", "198.51.100.2", "dev", "wan-ts").Run()
	}()
	// Explicit administrator deny on a distinct UDP port. A broad pre-filter
	// wildcard redirect would bypass the intended destination-port scope.
	fixtureRun(t, "nft", "add", "table", "inet", "ts_panel_fixture")
	defer func() { _ = exec.Command("nft", "delete", "table", "inet", "ts_panel_fixture").Run() }()
	fixtureRun(t, "nft", "add", "chain", "inet", "ts_panel_fixture", "input", "{ type filter hook input priority 0; policy accept; }")
	fixtureRun(t, "nft", "add", "rule", "inet", "ts_panel_fixture", "input", "udp", "dport", "15300", "accept")
	fixtureRun(t, "nft", "add", "rule", "inet", "ts_panel_fixture", "input", "udp", "dport", "15303", "drop")
	baseline := func() string {
		fwd, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
		if err != nil {
			t.Fatal(err)
		}
		return string(fwd) + fixtureRun(t, "nft", "list", "tables") + fixtureRun(t, "iptables", "-S") + fixtureRun(t, "iptables", "-t", "nat", "-S")
	}
	before := baseline()
	root, err := os.MkdirTemp("", "ts-parent-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	helper := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOwnedPanelFixture$")
	helper.Env = append(os.Environ(), "TSUBASA_PANEL_FIXTURE=1", "TSUBASA_PANEL_FIXTURE_ROOT="+root)
	helper.Stdout = os.Stdout
	helper.Stderr = os.Stderr
	if err = helper.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = helper.Process.Kill()
			_ = helper.Wait()
		}
	}()
	var ready panelFixtureReady
	until := time.Now().Add(20 * time.Second)
	for time.Now().Before(until) {
		if raw, e := os.ReadFile(filepath.Join(root, "ready.json")); e == nil && json.Unmarshal(raw, &ready) == nil && ready.PID > 0 && ready.Socket != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ready.PID == 0 {
		t.Fatal("helper panel did not become ready")
	}
	if _, err = os.Stat(ready.Socket); err != nil {
		t.Fatalf("ready control socket missing: %v", err)
	}
	if processExited(ready.PID) {
		t.Fatal("owned core exited before helper death")
	}
	peer := func(port string) func() {
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", "peer", os.Getenv("TSUBASA_TEST_BINARY"), "-mode", "client", "-tun-addr", "10.253.0.2/24", "-server", "192.0.2.1:"+port, "-routes", "10.253.0.0/24,203.0.113.1/32", "-fec", "-obfs")
		cmd.Env = append(os.Environ(), "TSUBASA_PASSWORD=isolated-panel-fixture-secret")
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
	ping := func(tt *testing.T, dst string, deadline time.Duration, want bool) {
		tt.Helper()
		end := time.Now().Add(deadline)
		for time.Now().Before(end) {
			pc, stop := context.WithTimeout(ctx, 2*time.Second)
			e := exec.CommandContext(pc, "ip", "netns", "exec", "peer", "ping", "-c", "1", "-W", "1", dst).Run()
			stop()
			if e == nil {
				if !want {
					tt.Fatal("unexpected traffic outside permitted tunnel ingress")
				}
				return
			}
		}
		if want {
			tt.Fatalf("no authorized tunneled traffic to %s", dst)
		}
	}
	// The unselected port must not work even with a valid client password.
	func() { stop := peer("15303"); defer stop(); ping(t, "10.253.0.1", 5*time.Second, false) }()
	func() {
		stop := peer("15300")
		defer stop()
		ping(t, "10.253.0.1", 20*time.Second, true)
		t.Run("routed-ipv4-egress", func(st *testing.T) {
			assertPeerTunnelRoute(st, "203.0.113.1", false)
			ping(st, "203.0.113.1", 10*time.Second, true)
		})
	}()
	if processExited(ready.PID) {
		t.Fatal("owned core no longer running before panel kill")
	}
	if err = helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()
	waited = true
	until = time.Now().Add(15 * time.Second)
	for time.Now().Before(until) {
		_, socketErr := os.Stat(ready.Socket)
		if processExited(ready.PID) && errors.Is(socketErr, os.ErrNotExist) && exec.Command("ip", "link", "show", "tsub0").Run() != nil {
			if after := baseline(); after != before {
				t.Fatalf("gateway/firewall state did not revert after panel crash:\nbefore:\n%s\nafter:\n%s", before, after)
			}
			t.Log("verified owned child exited; control socket, TUN, and gateway rules cleaned after abrupt panel death")
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("panel death left owned child, control socket or TUN active")
}
