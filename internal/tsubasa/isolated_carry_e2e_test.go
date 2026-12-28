//go:build linux

package tsubasa

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// TestIsolatedCarryRuntime proves adapter-managed credentials/listeners over two official relays.
// Both direct and carried paths use veth links within a disposable NIC-less guest.
func TestIsolatedCarryRuntime(t *testing.T) {
	requireIsolatedGuest(t)
	middle := os.Getenv("TSUBASA_TEST_MIDDLE")
	if !filepath.IsAbs(middle) {
		t.Fatal("explicit isolated official middle binary is required")
	}
	for _, ns := range []string{"carry-cc", "carry-r1", "carry-r2"} {
		fixtureRun(t, "ip", "netns", "add", ns)
		defer func() { _ = exec.Command("ip", "netns", "del", ns).Run() }()
		fixtureRun(t, "ip", "-n", ns, "link", "set", "lo", "up")
	}
	wire := func(left, leftNS, leftIP, right, rightNS, rightIP string) {
		t.Helper()
		fixtureRun(t, "ip", "link", "add", left, "type", "veth", "peer", "name", right)
		for _, side := range [][3]string{{left, leftNS, leftIP}, {right, rightNS, rightIP}} {
			if side[1] != "" {
				fixtureRun(t, "ip", "link", "set", side[0], "netns", side[1])
				fixtureRun(t, "ip", "-n", side[1], "addr", "add", side[2], "dev", side[0])
				fixtureRun(t, "ip", "-n", side[1], "link", "set", side[0], "up")
			} else {
				fixtureRun(t, "ip", "addr", "add", side[2], "dev", side[0])
				fixtureRun(t, "ip", "link", "set", side[0], "up")
			}
		}
	}
	wire("carry-c0", "carry-cc", "192.0.2.17/30", "carry-r10", "carry-r1", "192.0.2.18/30")
	wire("carry-r11", "carry-r1", "192.0.2.21/30", "carry-r20", "carry-r2", "192.0.2.22/30")
	wire("carry-r21", "carry-r2", "192.0.2.25/30", "carry-s0", "", "192.0.2.26/30")
	defer func() { _ = exec.Command("ip", "link", "del", "carry-s0").Run() }()
	for _, ns := range []string{"carry-cc", "carry-r1", "carry-r2"} {
		if out := fixtureRun(t, "ip", "-n", ns, "route", "show", "default"); out != "" {
			t.Fatal("unexpected route in isolated carried fixture")
		}
	}
	root, err := os.MkdirTemp("", "ts-carry-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c := NewController(filepath.Join(root, "runtime"))
	defer c.Stop(context.Background())
	const (
		directKey  = "fixture-direct-end-key-2026"
		carriedKey = "fixture-carried-end-key-2026"
		carryKey   = "fixture-last-hop-key-2026"
		firstKey   = "fixture-first-hop-key-2026"
		secondKey  = "fixture-second-hop-key-2026"
		wrongKey   = "fixture-wrong-secret-key-2026"
	)
	disable, carryEnd := false, 15304
	roster := InboundSettings{
		TunnelAddress: "10.253.0.1/24",
		Server:        &ServerOptions{Gateway: &disable},
		Carry:         &CarryOptions{Enabled: true, Port: 15303, PortEnd: &carryEnd, Password: carryKey},
		Clients: []RosterClient{
			{Email: "direct@example.invalid", Password: directKey, AllowedIPs: []string{"10.253.0.3"}, Enable: true},
			{Email: "carried@example.invalid", Password: carriedKey, AllowedIPs: []string{"10.253.0.2"}, Enable: true},
		},
	}
	bin := os.Getenv("TSUBASA_TEST_BINARY")
	reconcile := func() {
		t.Helper()
		raw, err := json.Marshal(roster)
		if err != nil {
			t.Fatal(err)
		}
		d := InboundDraft{ID: 1, Enable: true, Binary: bin, Port: 15300, Settings: string(raw)}
		if err := c.Reconcile(ctx, d, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	run := func(ns, app string, credentials, args []string) func() {
		t.Helper()
		command := append([]string{"netns", "exec", ns, app}, args...)
		cmd := exec.CommandContext(ctx, "ip", command...)
		cmd.Env = append(cleanEnv(), credentials...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stopped := false
		return func() {
			if stopped {
				return
			}
			stopped = true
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
	relay1 := func() func() {
		return run("carry-r1", middle, []string{"TSUBASA_PASSWORD=" + firstKey, "TSUBASA_UP_PASSWORD=" + secondKey},
			[]string{"-listen", "192.0.2.18:15301", "-next", "192.0.2.22:15302", "-transport", "udp", "-up-transport", "udp", "-fec"})
	}
	relay2 := func(key string) func() {
		return run("carry-r2", middle, []string{"TSUBASA_PASSWORD=" + secondKey, "TSUBASA_UP_PASSWORD=" + key},
			[]string{"-listen", "192.0.2.22:15302", "-next", "192.0.2.26:15304", "-transport", "udp", "-up-transport", "udp", "-fec"})
	}
	carried := func(endPassword, hopPassword string) func() {
		return run("carry-cc", bin, []string{"TSUBASA_PASSWORD=" + endPassword, "TSUBASA_VIA_PASSWORD=" + hopPassword},
			[]string{"-mode", "client", "-tun-addr", "10.253.0.2/24", "-via", "192.0.2.18:15301", "-transport", "udp", "-routes", "10.253.0.0/24", "-fec", "-obfs"})
	}
	direct := func(password string) func() {
		return run("peer", bin, []string{"TSUBASA_PASSWORD=" + password},
			[]string{"-mode", "client", "-tun-addr", "10.253.0.3/24", "-server", "192.0.2.1:15300", "-transport", "udp", "-routes", "10.253.0.0/24", "-fec", "-obfs"})
	}
	ping := func(ns string, want bool, timeout time.Duration) {
		t.Helper()
		until := time.Now().Add(timeout)
		for time.Now().Before(until) {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			err := exec.CommandContext(pctx, "ip", "netns", "exec", ns, "ping", "-c", "1", "-W", "1", "10.253.0.1").Run()
			pcancel()
			if err == nil {
				if !want {
					t.Fatalf("unexpected packet transfer by %s", ns)
				}
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		if want {
			t.Fatalf("no packet transfer by %s", ns)
		}
	}
	users := func() map[string]ControlUser {
		t.Helper()
		obs, err := c.ObserveUsers(ctx)
		if err != nil || len(obs.Users) != 2 || obs.Generation != c.ReadyGeneration() {
			t.Fatalf("owned named counters not observed: %v", err)
		}
		rows := make(map[string]ControlUser)
		for _, row := range obs.Users {
			rows[row.Name] = row
		}
		return rows
	}
	// Ambient credentials must never add a shared password or override carry.
	t.Setenv("TSUBASA_PASSWORD", wrongKey)
	t.Setenv("TSUBASA_CARRY_PASSWORD", wrongKey)
	t.Setenv("TSUBASA_VIA_PASSWORD", wrongKey)
	t.Setenv("TSUBASA_UP_PASSWORD", wrongKey)
	reconcile()
	oldID, oldSocket := c.identity, c.prepared.SocketPath
	if err := checkStartedTransport(c.prepared.Config, c.manager.pid()); err != nil {
		t.Fatal("owned primary and carry listeners missing")
	}
	stop1 := relay1()
	defer stop1()
	stop2 := relay2(wrongKey)
	defer func() { stop2() }()
	stopC := carried(carriedKey, firstKey)
	defer func() { stopC() }()
	ping("carry-cc", false, 6*time.Second)
	stopC()
	stop2()
	stop2 = relay2(carryKey)
	stopC = carried(carriedKey, wrongKey)
	ping("carry-cc", false, 6*time.Second)
	stopC()
	stopC = carried(wrongKey, firstKey)
	ping("carry-cc", false, 6*time.Second)
	stopC()
	stopD := direct(wrongKey)
	defer func() { stopD() }()
	ping("peer", false, 6*time.Second)
	stopD()
	for _, row := range users() {
		if row.Sessions != 0 || row.BytesFromClient != 0 || row.BytesToClient != 0 {
			t.Fatal("invalid credential created accounted traffic")
		}
	}
	dName, cName := stablePeerName(roster.Clients[0].Email), stablePeerName(roster.Clients[1].Email)
	stopC = carried(carriedKey, firstKey)
	ping("carry-cc", true, 25*time.Second)
	only := users()
	if only[cName].BytesFromClient == 0 || only[cName].BytesToClient == 0 ||
		only[dName].BytesFromClient != 0 || only[dName].BytesToClient != 0 {
		t.Fatal("carried traffic not isolated to its named user")
	}
	stopD = direct(directKey)
	ping("peer", true, 20*time.Second)
	ping("carry-cc", true, 5*time.Second)
	both := users()
	for _, name := range []string{dName, cName} {
		if both[name].BytesFromClient == 0 || both[name].BytesToClient == 0 {
			t.Fatal("direct and carried traffic did not retain distinct users")
		}
	}
	// Disable carry using normal reconciliation; the primary remains usable,
	// but no carry UDP socket or old generation may survive.
	stopD()
	roster.Carry.Enabled = false
	reconcile()
	if gone, err := OwnedProcessGone(oldID); err != nil || !gone {
		t.Fatalf("old owned carry generation not confirmed gone: %v", err)
	}
	if _, err := os.Stat(oldSocket); !os.IsNotExist(err) {
		t.Fatal("old carry control socket still present")
	}
	ping("carry-cc", false, 6*time.Second)
	stopC()
	for port := 15303; port <= 15304; port++ {
		l, err := net.ListenPacket("udp", net.JoinHostPort("", strconv.Itoa(port)))
		if err != nil {
			t.Fatal("disabled carry listener still bound")
		}
		_ = l.Close()
	}
	stopD = direct(directKey)
	ping("peer", true, 20*time.Second)
	stopD()
	stop1()
	stop2()
	finalSocket := c.prepared.SocketPath
	finalID := c.identity
	if err := c.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if gone, err := OwnedProcessGone(finalID); err != nil || !gone {
		t.Fatalf("final owned process not confirmed gone: %v", err)
	}
	if _, err := os.Stat(finalSocket); !os.IsNotExist(err) {
		t.Fatal("final control socket retained")
	}
	if err := exec.Command("ip", "link", "show", "tsub0").Run(); err == nil {
		t.Fatal("owned TUN retained")
	}
	t.Log("verified two real relay hops, named direct/carried counters, credential failures, carry range disable and owned cleanup")
}
