package openvpn

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hamedsanaei/openvpn-go/client"
	"github.com/hamedsanaei/openvpn-go/transport"
	"github.com/hamedsanaei/openvpn-go/tunnel"
)

func TestManagedOpenVPNTransformAndProbeStayFailClosed(t *testing.T) {
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "1")
	var manager Manager
	t.Cleanup(manager.Close)
	base := configuredOutbound{Tag: "vpn", Protocol: Protocol, Settings: Settings{
		Profile: testProfile(t, true), Username: "fixture", Password: "not-a-bridge-password",
	}}
	native := json.RawMessage(`{"tag":"direct","protocol":"freedom","settings":{}}`)
	encode := func(ob configuredOutbound) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(ob)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	raw, _ := json.Marshal([]json.RawMessage{native, encode(base)})
	output, plan, err := manager.Transform(raw)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(output, []byte(base.Settings.Password)) || bytes.Contains(output, []byte("auth-user-pass")) {
		t.Fatal("managed secrets leaked into the runtime Xray JSON")
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(output, &entries); err != nil || !bytes.Equal(entries[0], native) ||
		!bytes.Contains(entries[1], []byte(`"tag":"vpn"`)) || !bytes.Contains(entries[1], []byte(`"protocol":"trojan"`)) {
		t.Fatalf("unexpected transformed outbound shape: %v", err)
	}
	if bytes.Contains(plan.Redact(output), []byte(plan.specs["vpn"].password)) {
		t.Fatal("bridge token leaked into exported config")
	}
	probe, _ := manager.TransformProbe(raw)
	if !bytes.Contains(probe, []byte(`"protocol":"blackhole"`)) {
		t.Fatal("unapplied profile was available to the probe")
	}
	raw, _ = json.Marshal([]json.RawMessage{encode(base), encode(base)})
	if _, _, err := manager.Transform(raw); err == nil || !strings.Contains(err.Error(), "unique tags") {
		t.Fatalf("duplicate tag: %v", err)
	}
	if manager.listener != nil {
		// Re-check with a fresh manager so an invalid later outbound cannot open a listener.
		var fresh Manager
		t.Cleanup(fresh.Close)
		invalid := configuredOutbound{Tag: "bad", Protocol: Protocol, Settings: Settings{Profile: "client\ndev tun\n"}}
		mixed, _ := json.Marshal([]json.RawMessage{encode(base), encode(invalid)})
		if _, _, err := fresh.Transform(mixed); err == nil {
			t.Fatal("accepted invalid second OpenVPN outbound")
		}
		if fresh.listener != nil {
			t.Fatal("failed Transform opened a loopback listener")
		}
		redacted, err := fresh.TransformRedacted(raw[:0])
		if err != nil || len(redacted) != 0 {
			t.Fatalf("empty TransformRedacted = (%q, %v)", redacted, err)
		}
		validRaw, _ := json.Marshal([]json.RawMessage{native, encode(base)})
		redacted, err = fresh.TransformRedacted(validRaw)
		if err != nil || !bytes.Contains(redacted, []byte(`"protocol":"blackhole"`)) || bytes.Contains(redacted, []byte(base.Settings.Password)) {
			t.Fatalf("TransformRedacted = (%s, %v)", redacted, err)
		}
		if fresh.listener != nil {
			t.Fatal("TransformRedacted opened a loopback listener")
		}
	}
	if scrubbed := plan.SanitizeOutput([]byte("err: " + plan.specs["vpn"].password)); bytes.Contains(scrubbed, []byte(plan.specs["vpn"].password)) {
		t.Fatalf("SanitizeOutput leaked bridge password: %s", scrubbed)
	}
}

func TestManagedOpenVPNApplyPreservesUnchangedAndJoinsReplacedRuntime(t *testing.T) {
	var manager Manager
	t.Cleanup(manager.Close)
	base, err := (Settings{Profile: testProfile(t, true), Username: "user", Password: "password"}).clientConfig()
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 8)
	stopped := make(chan string, 8)
	spec := func(id string) managedSpec {
		config := base
		config.Dialer = dialFunc(func(ctx context.Context, _, _ string) (transport.PacketConn, error) {
			started <- id
			<-ctx.Done()
			stopped <- id
			return nil, ctx.Err()
		})
		return managedSpec{config: config, password: id}
	}
	plan := &Plan{specs: map[string]managedSpec{"first": spec("one"), "second": spec("two")}}
	manager.Apply(plan)
	wantEvent := func(events <-chan string, id string) {
		t.Helper()
		select {
		case value := <-events:
			if value != id {
				t.Fatalf("got runtime %q, want %q", value, id)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing event for %q", id)
		}
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("initial runtimes did not start")
		}
	}
	unchanged := manager.live["second"]
	first := manager.live["first"]
	manager.Apply(plan)
	if manager.live["first"] != first || manager.live["second"] != unchanged {
		t.Fatal("an idempotent apply replaced a runtime")
	}
	plan.specs["first"] = spec("replacement")
	manager.Apply(plan)
	wantEvent(stopped, "one")
	wantEvent(started, "replacement")
	if manager.live["second"] != unchanged {
		t.Fatal("replacing one profile replaced an independent profile")
	}
	if err := manager.Reconnect("first"); err != nil {
		t.Fatal(err)
	}
	wantEvent(stopped, "replacement")
	wantEvent(started, "replacement")
	manager.Apply(&Plan{specs: map[string]managedSpec{"second": plan.specs["second"]}})
	wantEvent(stopped, "replacement")
	manager.mu.Lock()
	_, _, err = manager.listenerLocked()
	manager.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	manager.Apply(nil)
	wantEvent(stopped, "two")
	manager.mu.Lock()
	leakedListener := manager.listener != nil
	manager.mu.Unlock()
	if leakedListener {
		t.Fatal("Apply(nil) left the loopback listener open with no active outbounds")
	}
	manager.Close()
}

func TestManagedOpenVPNStopDoesNotBlockIndependentAdmission(t *testing.T) {
	var manager Manager
	t.Cleanup(manager.Close)
	base, err := (Settings{Profile: testProfile(t, true), Username: "user", Password: "password"}).clientConfig()
	if err != nil {
		t.Fatal(err)
	}
	slowStarted := make(chan struct{}, 2)
	unblock := make(chan struct{})
	var closeUnblock sync.Once
	release := func() { closeUnblock.Do(func() { close(unblock) }) }
	defer release()
	slow := base
	slow.Dialer = dialFunc(func(ctx context.Context, _, _ string) (transport.PacketConn, error) {
		select {
		case slowStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		<-unblock
		return nil, ctx.Err()
	})
	other := base
	other.Dialer = dialFunc(func(ctx context.Context, _, _ string) (transport.PacketConn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	manager.Apply(&Plan{specs: map[string]managedSpec{
		"slow":  {config: slow, password: "slow-password"},
		"other": {config: other, password: "other-password"},
	}})
	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow runtime did not start")
	}
	manager.mu.Lock()
	slowInst := manager.live["slow"]
	otherKey := manager.live["other"].key
	manager.mu.Unlock()
	reconnecting := make(chan error, 1)
	go func() { reconnecting <- manager.Reconnect("slow") }()

	// Wait until slow has been canceled inside Reconnect before probing other.
	deadline := time.Now().Add(2 * time.Second)
	for slowInst.ctx.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	done := make(chan bool, 1)
	go func() {
		inst := manager.admit(otherKey)
		if inst != nil {
			<-inst.slots
			inst.users.Done()
		}
		done <- inst != nil
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("independent outbound failed admission during sibling reconnect")
		}
	case <-time.After(time.Second):
		t.Fatal("stopping one OpenVPN outbound blocked admission for an unrelated outbound")
	}
	release()
	if err := <-reconnecting; err != nil {
		t.Fatal(err)
	}
}

func TestManagedOpenVPNLocalBridgeRejectsUnauthenticatedRequest(t *testing.T) {
	var manager Manager
	t.Cleanup(manager.Close)
	manager.mu.Lock()
	port, _, err := manager.listenerLocked()
	manager.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&tls.Dialer{
		NetDialer: &net.Dialer{Timeout: time.Second},
		Config:    &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // Test-only self-signed loopback bridge check.
	}).DialContext(t.Context(), "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, strings.Repeat("0", 56)+"\r\n\x01"); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("unauthenticated bridge read = (%d, %v), want EOF", n, err)
	}
}

func TestAuthenticatedDNSPolicyTracksGenerationAndFamily(t *testing.T) {
	var adapter packetAdapter
	first := tunnelGeneration("192.0.2.1/24")
	server := netip.MustParseAddrPort("192.0.2.53:53")
	first.Control.Tunnel = first.Control.Tunnel.WithNetworkOptions(nil, tunnel.DNSConfig{
		Servers: []tunnel.DNSServer{{Addresses: []netip.AddrPort{server}}},
	})
	retire := installGeneration(t, &adapter, t.Context(), first)
	previous := adapter.active
	if got := previous.dns; len(got) != 1 || got[0] != server {
		t.Fatalf("first generation DNS = %v", got)
	}
	retire()
	for _, group := range []tunnel.DNSServer{
		{Addresses: []netip.AddrPort{netip.MustParseAddrPort("[2001:db8::53]:53")}},
		{Addresses: []netip.AddrPort{server}, Transport: tunnel.DNSDoH},
	} {
		next := first
		next.Control.Tunnel = next.Control.Tunnel.WithNetworkOptions(nil, tunnel.DNSConfig{Servers: []tunnel.DNSServer{group}})
		if _, err := adapter.configure(t.Context(), next); err == nil {
			t.Fatalf("accepted unsupported DNS policy: %+v", group)
		}
	}
	installGeneration(t, &adapter, t.Context(), client.TunnelGeneration{Control: tunnelGeneration("192.0.2.2/24").Control})
	if conn, err := adapter.dialHost(t.Context(), "tcp", "example.test", 80); conn != nil || !errors.Is(err, errNoDNS) {
		t.Fatalf("replacement inherited DNS or used the host resolver: %v", err)
	}
	if conn, err := adapter.dialHost(t.Context(), "tcp", ".", 80); conn != nil || !errors.Is(err, errDNS) {
		t.Fatalf("root-dot host dial = (%v, %v), want errDNS", conn, err)
	}
	if conn, err := adapter.dialGeneration(t.Context(), previous, "udp", server); conn != nil || !errors.Is(err, errNotReady) {
		t.Fatalf("retired DNS lookup crossed a generation: %v", err)
	}
}
