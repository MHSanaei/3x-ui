//go:build linux

package tsubasa

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestIsolatedTunnelLifecycle is opt-in and requires a disposable guest with
// no external network. The fixture supplies a peer namespace on a veth only.
func TestIsolatedTunnelLifecycle(t *testing.T) {
	if os.Getenv("TSUBASA_ISOLATED_E2E") != "1" {
		t.Skip("requires the disposable no-external-network Linux VM fixture")
	}
	marker, err := os.ReadFile("/etc/tsubasa-isolated-e2e")
	if err != nil || string(marker) != "disposable-no-external-network\n" {
		t.Fatal("isolated guest fixture marker missing")
	}
	bin := os.Getenv("TSUBASA_TEST_BINARY")
	if bin == "" {
		t.Fatal("supply official test binary")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c := NewController(filepath.Join(t.TempDir(), "runtime"))
	t.Cleanup(func() { _ = c.Stop(context.Background()) })
	const old = "isolated-old-secret-123456"
	const newer = "isolated-new-secret-654321"
	roster := InboundSettings{TunnelAddress: "10.253.0.1/24", Clients: []RosterClient{{Email: "fixture@example.invalid", Password: old, AllowedIPs: []string{"10.253.0.2/32"}, Enable: true}}}
	reconcile := func(now time.Time) {
		t.Helper()
		raw, e := json.Marshal(roster)
		if e != nil {
			t.Fatal(e)
		}
		if err := c.Reconcile(ctx, InboundDraft{ID: 1, Enable: true, Binary: bin, ListenIP: "192.0.2.1", Port: 15300, Settings: string(raw)}, now); err != nil {
			t.Fatal(err)
		}
	}
	peer := func(password string) func() {
		t.Helper()
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", "peer", bin, "-mode", "client", "-tun-addr", "10.253.0.2/24", "-server", "192.0.2.1:15300", "-routes", "10.253.0.0/24", "-fec", "-obfs")
		cmd.Env = append(os.Environ(), "TSUBASA_PASSWORD="+password)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return func() {
			_ = cmd.Process.Signal(os.Interrupt)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	}
	ping := func(deadline time.Duration, want bool) {
		t.Helper()
		until := time.Now().Add(deadline)
		received := false
		for time.Now().Before(until) {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			e := exec.CommandContext(pctx, "ip", "netns", "exec", "peer", "ping", "-c", "1", "-W", "1", "10.253.0.1").Run()
			pcancel()
			if e == nil {
				if !want {
					t.Fatal("revoked credential still transferred traffic")
				}
				received = true
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if want && !received {
			t.Fatal(fmt.Sprintf("no traffic through isolated tunnel within %s", deadline))
		}
	}
	reconcile(time.Now())
	if !c.Running() {
		t.Fatal("server did not start")
	}
	stop := peer(old)
	ping(20*time.Second, true)
	stop()
	roster.Clients[0].Password = newer
	reconcile(time.Now())
	stop = peer(old)
	ping(8*time.Second, false)
	stop()
	stop = peer(newer)
	ping(20*time.Second, true)
	// Expire the only client. The managed core must stop and no traffic pass.
	roster.Clients[0].ExpiryTime = time.Now().Add(-time.Second).UnixMilli()
	reconcile(time.Now())
	if c.Running() {
		stop()
		t.Fatal("expired roster did not stop")
	}
	ping(5*time.Second, false)
	stop()
}
