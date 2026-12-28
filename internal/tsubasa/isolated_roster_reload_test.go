//go:build linux

package tsubasa

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// This opt-in proof exercises the private reload helper without changing the
// production controller. Only a disposable, NIC-less Linux guest is allowed.
func TestIsolatedRosterReloadContinuity(t *testing.T) {
	requireIsolatedGuest(t)
	fixtureRun(t, "ip", "netns", "add", "ts-reload-b")
	defer func() { _ = exec.Command("ip", "netns", "del", "ts-reload-b").Run() }()
	fixtureRun(t, "ip", "link", "add", "reload-b-host", "type", "veth", "peer", "name", "reload-b-veth")
	defer func() { _ = exec.Command("ip", "link", "del", "reload-b-host").Run() }()
	fixtureRun(t, "ip", "link", "set", "reload-b-veth", "netns", "ts-reload-b")
	fixtureRun(t, "ip", "addr", "add", "192.0.2.5/30", "dev", "reload-b-host")
	fixtureRun(t, "ip", "link", "set", "reload-b-host", "up")
	fixtureRun(t, "ip", "-n", "ts-reload-b", "addr", "add", "192.0.2.6/30", "dev", "reload-b-veth")
	fixtureRun(t, "ip", "-n", "ts-reload-b", "link", "set", "reload-b-veth", "up")
	fixtureRun(t, "ip", "-n", "ts-reload-b", "link", "set", "lo", "up")

	root, err := os.MkdirTemp("", "ts-reload-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	c := NewController(filepath.Join(root, "runtime"))
	defer c.Stop(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const (
		aKey   = "isolated-reload-peer-a-key"
		bOld   = "isolated-reload-peer-b-original"
		bNew   = "isolated-reload-peer-b-rotated"
		cKey   = "isolated-reload-peer-c-key"
		aEmail = "a@example.invalid"
		bEmail = "b@example.invalid"
		cEmail = "c@example.invalid"
	)
	disable := false
	roster := InboundSettings{
		TunnelAddress: "10.253.0.1/24",
		Server:        &ServerOptions{Gateway: &disable},
		Clients: []RosterClient{
			{Email: aEmail, Password: aKey, AllowedIPs: []string{"10.253.0.2"}, Enable: true},
			{Email: bEmail, Password: bOld, AllowedIPs: []string{"10.253.0.3"}, Enable: true},
		},
	}
	bin := os.Getenv("TSUBASA_TEST_BINARY")
	draft := func() InboundDraft {
		t.Helper()
		raw, err := json.Marshal(roster)
		if err != nil {
			t.Fatal(err)
		}
		return InboundDraft{ID: 1, Enable: true, Binary: bin, Port: 15300, Settings: string(raw)}
	}
	if err := c.Reconcile(ctx, draft(), time.Now()); err != nil {
		t.Fatal(err)
	}
	gen, pid, identity := c.ReadyGeneration(), c.manager.pid(), c.identity
	if gen == "" || pid < 1 {
		t.Fatal("missing owned readiness")
	}
	peer := func(ns, endpoint, addr, password string) func() {
		t.Helper()
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, bin, "-mode", "client",
			"-tun-addr", addr+"/24", "-server", endpoint+":15300",
			"-routes", "10.253.0.0/24", "-fec", "-obfs")
		cmd.Env = append(os.Environ(), "TSUBASA_PASSWORD="+password)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var stopped bool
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
	ping := func(ns string, want bool, timeout time.Duration) {
		t.Helper()
		until := time.Now().Add(timeout)
		for time.Now().Before(until) {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			err := exec.CommandContext(pctx, "ip", "netns", "exec", ns, "ping", "-c", "1", "-W", "1", "10.253.0.1").Run()
			pcancel()
			if err == nil {
				if !want {
					t.Fatalf("revoked peer %s transferred packets", ns)
				}
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		if want {
			t.Fatalf("peer %s could not transfer packets", ns)
		}
	}
	users := func() map[string]ControlUser {
		t.Helper()
		c.mu.Lock()
		rows, err := c.prepared.ReadUsers(ctx)
		matches := err == nil && rosterPeerNamesMatch(c.prepared.Config.Clients, rows)
		c.mu.Unlock()
		if !matches {
			t.Fatalf("exact roster observation failed: %v", err)
		}
		result := make(map[string]ControlUser)
		for _, row := range rows {
			result[row.Name] = row
		}
		return result
	}
	reload := func() ControlReloadResult {
		t.Helper()
		cfg, on, err := ConfigForInbound(draft(), time.Now())
		if err != nil || !on {
			t.Fatalf("cannot form desired config: %v", err)
		}
		c.mu.Lock()
		// The test intentionally bypasses Reconcile: only exercise
		// reloadRoster under its required owned lock.
		cfg.Binary = c.prepared.Config.Binary
		ack, err := c.prepared.reloadRoster(ctx, cfg)
		if err != nil {
			_ = c.stopLocked(context.Background())
		}
		c.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if c.ReadyGeneration() != gen || c.manager.pid() != pid || c.identity != identity {
			t.Fatal("roster reload replaced the process generation")
		}
		return ack
	}
	stopA := peer("peer", "192.0.2.1", "10.253.0.2", aKey)
	defer stopA()
	stopB := peer("ts-reload-b", "192.0.2.5", "10.253.0.3", bOld)
	defer func() { stopB() }()
	ping("peer", true, 20*time.Second)
	ping("ts-reload-b", true, 20*time.Second)
	a, b, cn := stablePeerName(aEmail), stablePeerName(bEmail), stablePeerName(cEmail)
	before := users()
	for _, row := range before {
		if row.Sessions < 1 || row.BytesFromClient == 0 || row.BytesToClient == 0 {
			t.Fatal("initial traffic/session was not accounted")
		}
	}

	// Keep A's process and ten-packet stream alive during B's rotation.
	// Require zero packet loss and unchanged peer age/counters.
	stream := exec.CommandContext(ctx, "ip", "netns", "exec", "peer", "ping", "-c", "10", "-i", "1", "-W", "1", "10.253.0.1")
	var streamOutput bytes.Buffer
	stream.Stdout = &streamOutput
	if err := stream.Start(); err != nil {
		t.Fatal(err)
	}
	streamDone := make(chan error, 1)
	go func() { streamDone <- stream.Wait() }()
	defer func() {
		_ = stream.Process.Kill()
	}()
	time.Sleep(time.Second)
	roster.Clients[1].Password = bNew
	transitionBefore, transitionAfter, attempted, err := c.ReloadRoster(ctx, draft(), time.Now())
	if err != nil || !attempted || !reloadCountersMonotonic(transitionBefore, transitionAfter) ||
		c.ReadyGeneration() != gen || c.manager.pid() != pid || c.identity != identity ||
		!c.MatchesConfig(draft(), time.Now()) {
		t.Fatalf("controlled same-binding rotation did not retain identity: %v", err)
	}
	select {
	case err := <-streamDone:
		if err != nil || !strings.Contains(streamOutput.String(), "10 packets received, 0% packet loss") {
			t.Fatal("unrelated A packet stream broke during B rotation")
		}
	case <-ctx.Done():
		t.Fatal("unrelated A packet stream timed out")
	}
	after := users()
	if !after[a].Since.Equal(before[a].Since) || after[a].Sessions < 1 ||
		after[a].BytesFromClient <= before[a].BytesFromClient || after[a].BytesToClient <= before[a].BytesToClient {
		t.Fatal("unchanged A session/traffic counters did not survive B rotation")
	}
	if !after[b].Since.Equal(before[b].Since) ||
		after[b].BytesFromClient < before[b].BytesFromClient || after[b].BytesToClient < before[b].BytesToClient {
		t.Fatal("changed B counter age or cumulative bytes regressed")
	}
	ping("ts-reload-b", false, 8*time.Second)
	stopB()
	stopB = peer("ts-reload-b", "192.0.2.5", "10.253.0.3", bOld)
	ping("ts-reload-b", false, 5*time.Second)
	stopB()
	stopB = peer("ts-reload-b", "192.0.2.5", "10.253.0.3", bNew)
	ping("ts-reload-b", true, 20*time.Second)
	ping("peer", true, 5*time.Second)
	stopB()
	last := users()[b]
	if !last.Since.Equal(before[b].Since) || last.BytesFromClient <= after[b].BytesFromClient || last.BytesToClient <= after[b].BytesToClient {
		t.Fatal("rotated B traffic was not accounted")
	}
	roster.Clients[1] = RosterClient{Email: cEmail, Password: cKey, AllowedIPs: []string{"10.253.0.4"}, Enable: true}
	ack := reload()
	if !samePeerSet(ack.Added, []string{cn}) || !samePeerSet(ack.Removed, []string{b}) ||
		len(ack.Changed) != 0 || len(ack.Final) != 1 || ack.Final[0].Name != b ||
		ack.Final[0].BytesFromClient < last.BytesFromClient || ack.Final[0].BytesToClient < last.BytesToClient {
		t.Fatal("add/remove acknowledgement omitted or duplicated removed counters")
	}
	// Identical reapplication cannot replay B's final row.
	ack = reload()
	if len(ack.Added)+len(ack.Changed)+len(ack.Removed)+len(ack.Final) != 0 {
		t.Fatal("identical roster replayed a removed counter")
	}
	stopB = peer("ts-reload-b", "192.0.2.5", "10.253.0.3", bNew)
	ping("ts-reload-b", false, 5*time.Second)
	stopB()
	stopC := peer("ts-reload-b", "192.0.2.5", "10.253.0.4", cKey)
	defer stopC()
	ping("ts-reload-b", true, 20*time.Second)
	ping("peer", true, 5*time.Second)
	after = users()
	if !after[a].Since.Equal(before[a].Since) || after[a].BytesFromClient <= before[a].BytesFromClient ||
		after[a].BytesToClient <= before[a].BytesToClient || after[cn].BytesFromClient == 0 {
		t.Fatal("A continuity or C traffic failed after add/remove")
	}
	// Empty roster is a stop request, not an upstream reload.
	c.mu.Lock()
	empty := c.prepared.Config
	empty.Clients = nil
	_, err = c.prepared.reloadRoster(ctx, empty)
	unchanged := len(c.prepared.Config.Clients) == 2
	c.mu.Unlock()
	if err == nil || !unchanged {
		t.Fatal("empty roster reload was accepted")
	}
	t.Log("verified same owned PID, rotation and revocation, unchanged A traffic, add/remove and exactly one final row")
}

// A malformed ACK must leave committed Config unchanged and never retry POST or GET.
// The caller stops only its exact owned dummy process.
func TestIsolatedRosterReloadUncertainAck(t *testing.T) {
	root, err := os.MkdirTemp("", "ts-reload-ack-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	binary := filepath.Join(root, "dummy")
	if err = os.WriteFile(binary, []byte("#!/bin/sh\n[ \"$3\" = -check ] && exit 0\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	c := NewController(filepath.Join(root, "runtime"))
	c.resolveBinary = func(p string) (string, error) { return p, nil }
	c.verifyVersion = func(context.Context, string) error { return nil }
	c.preflight = func(Config) error { return nil }
	c.probe = func(context.Context, *Prepared) error { return nil }
	c.transportReady = func(Config, int) error { return nil }
	defer c.Stop(context.Background())
	ctx := context.Background()
	d := serverOptionsDraft(t, "")
	d.Binary = binary
	if err := c.Reconcile(ctx, d, time.Now()); err != nil {
		t.Fatal(err)
	}
	identity := c.identity
	socket := c.prepared.SocketPath
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var posts, gets atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/reload" {
			posts.Add(1)
			_, _ = w.Write([]byte("{\"changed\":[]"))
		} else {
			gets.Add(1)
			w.WriteHeader(http.StatusBadRequest)
		}
	})}
	defer server.Close()
	go func() { _ = server.Serve(l) }()
	c.mu.Lock()
	old := c.prepared.Config.Clients[0]
	cfg := c.prepared.Config
	cfg.Clients = append([]Client(nil), cfg.Clients...)
	cfg.Clients[0].Password = "changed-fixture-secret"
	_, reloadErr := c.prepared.reloadRoster(ctx, cfg)
	oldStillCommitted := c.prepared.Config.Clients[0] == old
	body, readErr := os.ReadFile(c.prepared.PeersPath)
	// Mirror the helper's caller contract, not a production integration proof.
	stopErr := c.stopLocked(context.Background())
	c.mu.Unlock()
	if reloadErr == nil || !oldStillCommitted || readErr != nil || !strings.Contains(string(body), "changed-fixture-secret") ||
		posts.Load() != 1 || gets.Load() != 0 || stopErr != nil || c.ReadyGeneration() != "" || c.Running() {
		t.Fatal("uncertain reload did not fail closed")
	}
	if gone, err := OwnedProcessGone(identity); err != nil || !gone {
		t.Fatalf("owned dummy was not stopped: %v", err)
	}
}
