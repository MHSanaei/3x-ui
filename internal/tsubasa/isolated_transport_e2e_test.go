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

// TestIsolatedAdvancedTransports exercises the official executable against a
// peer on a veth in a disposable guest. It must never run against a live host.
func TestIsolatedAdvancedTransports(t *testing.T) {
	if os.Getenv("TSUBASA_ISOLATED_E2E") != "1" {
		t.Skip("requires the disposable no-external-network Linux VM fixture")
	}
	marker, err := os.ReadFile("/etc/tsubasa-isolated-e2e")
	if err != nil || string(marker) != "disposable-no-external-network\n" {
		t.Fatal("isolated guest fixture marker missing")
	}
	binary := os.Getenv("TSUBASA_TEST_BINARY")
	if binary == "" {
		t.Fatal("supply official upstream binary")
	}
	for _, tc := range []struct{ server, client string }{
		{"faketcp", "faketcp"},
		{"auto", "udp"},
		{"auto", "faketcp"},
	} {
		t.Run(tc.server+"-"+tc.client, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
			defer cancel()
			root, err := os.MkdirTemp("", "ts-wire-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(root)
			c := NewController(filepath.Join(root, "runtime"))
			defer c.Stop(context.Background())
			const password = "isolated-transport-secret"
			maxRate, memory, mtu, idle := 100, 16, 1400, 90
			tail, reorder := false, false
			roster := InboundSettings{
				TunnelAddress: "10.253.0.1/24",
				Clients:       []RosterClient{{Email: "fixture@example.invalid", Password: password, AllowedIPs: []string{"10.253.0.2/32"}, Enable: true}},
				Server: &ServerOptions{
					Transport: tc.server, MaxRateMbps: &maxRate, ConnWindowMiB: &memory,
					MTU: &mtu, IdleSeconds: &idle, TailRepair: &tail, Reorder: &reorder,
				},
			}
			raw, err := json.Marshal(roster)
			if err != nil {
				t.Fatal(err)
			}
			d := InboundDraft{ID: 1, Enable: true, Binary: binary, ListenIP: "192.0.2.1", Port: 15300, Settings: string(raw)}
			if err := c.Reconcile(ctx, d, time.Now()); err != nil {
				t.Fatal(err)
			}
			if !c.MatchesConfig(d, time.Now()) {
				t.Fatal("started server configuration did not match")
			}
			cmd := exec.CommandContext(ctx, "ip", "netns", "exec", "peer", binary, "-mode", "client",
				"-transport", tc.client, "-tun-addr", "10.253.0.2/24", "-server", "192.0.2.1:15300",
				"-routes", "10.253.0.0/24", "-fec", "-obfs")
			cmd.Env = append(os.Environ(), "TSUBASA_PASSWORD="+password)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = cmd.Process.Signal(os.Interrupt)
				done := make(chan struct{})
				go func() { _ = cmd.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					_ = cmd.Process.Kill()
					<-done
				}
			}()
			until := time.Now().Add(25 * time.Second)
			for time.Now().Before(until) {
				pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
				err := exec.CommandContext(pctx, "ip", "netns", "exec", "peer", "ping", "-c", "1", "-W", "1", "10.253.0.1").Run()
				pcancel()
				if err == nil {
					return
				}
				time.Sleep(250 * time.Millisecond)
			}
			t.Fatal("no traffic through isolated transport tunnel")
		})
	}
}
