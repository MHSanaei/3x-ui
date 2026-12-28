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
	for _, tc := range []struct {
		name, server, client string
		end, peerPort        int
	}{
		{"faketcp-faketcp", "faketcp", "faketcp", 15300, 15300},
		{"auto-udp", "auto", "udp", 15300, 15300},
		{"auto-faketcp", "auto", "faketcp", 15300, 15300},
		{"range-udp-first", "udp", "udp", 15302, 15300},
		{"range-udp-last", "udp", "udp", 15302, 15302},
		{"range-faketcp-last", "faketcp", "faketcp", 15302, 15302},
		{"range-auto-udp-first", "auto", "udp", 15302, 15300},
		{"range-auto-faketcp-last", "auto", "faketcp", 15302, 15302},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
					Transport: tc.server, PortEnd: &tc.end, MaxRateMbps: &maxRate, ConnWindowMiB: &memory,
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
				"-transport", tc.client, "-tun-addr", "10.253.0.2/24", "-server", fmt.Sprintf("192.0.2.1:%d", tc.peerPort),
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
