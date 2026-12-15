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
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamedsanaei/openvpn-go/client"
	"github.com/hamedsanaei/openvpn-go/transport"
	"github.com/hamedsanaei/openvpn-go/tunnel"
)

func TestManagedOpenVPNAvailabilityAndNativeOnlyConfig(t *testing.T) {
	const key = "XUI_EXPERIMENTAL_OPENVPN"
	native := json.RawMessage(`{"tag":"direct","protocol":"freedom","settings":{}}`)
	profile := configuredOutbound{Tag: "vpn", Protocol: Protocol, Settings: Settings{
		Profile: testProfile(t, false),
	}}
	raw, err := json.Marshal([]any{native, profile})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, value string
		unset       bool
		want        string
	}{
		{name: "unset", unset: true, want: "trojan"},
		{name: "empty", want: "trojan"},
		{name: "old opt-in", value: "1", want: "trojan"},
		{name: "explicit opt-out", value: "0", want: "blackhole"},
		{name: "whitespace only", value: " \t ", want: "trojan"},
		{name: "padded opt-in", value: " 1 ", want: "trojan"},
		{name: "false", value: "false", want: "blackhole"},
		{name: "off", value: "off", want: "blackhole"},
		{name: "no", value: "no", want: "blackhole"},
		{name: "unsupported value", value: "true", want: "blackhole"},
		{name: "malformed value", value: "1 0", want: "blackhole"},
		{name: "padded opt-out", value: " 0 ", want: "blackhole"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			if tc.unset {
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
			var manager Manager
			t.Cleanup(manager.Close)
			nativeConfig := append(append([]byte{'['}, native...), ']')
			unchanged, nativePlan, err := manager.Transform(nativeConfig)
			if err != nil || !bytes.Equal(unchanged, nativeConfig) {
				t.Fatalf("native-only config changed: %s (%v)", unchanged, err)
			}
			manager.Apply(nativePlan)
			if manager.listener != nil || len(manager.Statuses()) != 0 {
				t.Fatal("native-only apply created OpenVPN resources")
			}
			output, plan, err := manager.Transform(raw)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { manager.Release(plan) })
			var entries []json.RawMessage
			if err := json.Unmarshal(output, &entries); err != nil || len(entries) != 2 ||
				!bytes.Equal(entries[0], native) {
				t.Fatalf("native outbound changed within mixed config: %s (%v)", output, err)
			}
			var result struct{ Protocol string }
			if err := json.Unmarshal(entries[1], &result); err != nil || result.Protocol != tc.want {
				t.Fatalf("managed runtime protocol = %q (%v), want %q", result.Protocol, err, tc.want)
			}
			if tc.want == "blackhole" && manager.listener != nil {
				t.Fatal("the opt-out allocated a bridge listener")
			}
		})
	}
}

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

func TestManagedOpenVPNRecoveryClassification(t *testing.T) {
	recoverable := []client.ErrorCode{
		client.CodeNetwork,
		client.CodeTimeout,
		client.CodePeerRestart,
		client.CodeCapacity,
	}
	for _, code := range recoverable {
		err := &client.Error{Op: "connect", Code: code}
		if !canRecoverFailure(err) {
			t.Fatalf("canRecoverFailure(%q) = false, want true", code)
		}
	}
	terminal := []error{
		nil,
		errors.New("unclassified error"),
		errDNSPolicy,
		client.ErrTunnelCleanup,
		&client.Error{Op: "connect", Code: client.CodeAuthentication},
		&client.Error{Op: "connect", Code: client.CodeCertificate},
		&client.Error{Op: "connect", Code: client.CodeConfig},
		&client.Error{Op: "run", Code: client.CodePeerStopped},
		&client.Error{Op: "run", Code: client.CodeProtocol},
		&client.Error{Op: "run", Code: client.CodeKeyExhausted},
		&client.Error{Op: "run", Code: client.CodeTunnel},
		&client.Error{Op: "close", Code: client.CodeCleanup},
		&client.Error{Op: "run", Code: client.CodeCanceled},
		&client.Error{Op: "run", Code: client.CodeClosed},
		errors.Join(&client.Error{Op: "connect", Code: client.CodeNetwork}, &client.Error{Op: "close", Code: client.CodeCleanup}),
		errors.Join(&client.Error{Op: "run", Code: client.CodeTunnel}, errDNSPolicy),
		errors.Join(&client.Error{Op: "run", Code: client.CodeNetwork}, client.ErrTunnelCleanup),
	}
	for _, err := range terminal {
		if canRecoverFailure(err) {
			t.Fatalf("canRecoverFailure(%v) = true, want false", err)
		}
	}
	joinedCleanup := errors.Join(
		&client.Error{Op: "connect", Code: client.CodeNetwork},
		&client.Error{Op: "close", Code: client.CodeCleanup},
	)
	if got := failureCode(joinedCleanup); got != string(client.CodeCleanup) {
		t.Fatalf("failureCode(joinedCleanup) = %q, want %q", got, client.CodeCleanup)
	}
	joinedTunnelCleanup := errors.Join(
		&client.Error{Op: "run", Code: client.CodeNetwork},
		client.ErrTunnelCleanup,
	)
	if got := failureCode(joinedTunnelCleanup); got != string(client.CodeCleanup) {
		t.Fatalf("failureCode(joinedTunnelCleanup) = %q, want %q", got, client.CodeCleanup)
	}
}

func TestManagedOpenVPNApplyRecoversTransientAndHoldsTerminalFailures(t *testing.T) {
	var manager Manager
	t.Cleanup(manager.Close)
	base, err := (Settings{Profile: testProfile(t, true), Username: "user", Password: "password"}).clientConfig()
	if err != nil {
		t.Fatal(err)
	}
	base.Retry = client.RetryPolicy{MaxAttempts: 1, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond}

	var transientAttempts, authAttempts, certAttempts, configAttempts, siblingAttempts atomic.Int32
	transientBlocked := make(chan struct{}, 2)
	siblingStarted := make(chan struct{}, 2)

	transientCfg := base
	transientCfg.Dialer = dialFunc(func(ctx context.Context, _, _ string) (transport.PacketConn, error) {
		if transientAttempts.Add(1) == 1 {
			return nil, errors.New("connection refused")
		}
		select {
		case transientBlocked <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})

	terminalSpec := func(counter *atomic.Int32, dialErr error, password string) managedSpec {
		cfg := base
		cfg.Dialer = dialFunc(func(context.Context, string, string) (transport.PacketConn, error) {
			counter.Add(1)
			return nil, dialErr
		})
		return managedSpec{config: cfg, password: password}
	}

	siblingCfg := base
	siblingCfg.Dialer = dialFunc(func(ctx context.Context, _, _ string) (transport.PacketConn, error) {
		siblingAttempts.Add(1)
		select {
		case siblingStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})

	plan := &Plan{specs: map[string]managedSpec{
		"transient": {config: transientCfg, password: "pw-transient"},
		"bad-auth":  terminalSpec(&authAttempts, transport.ErrProxyAuthentication, "pw-auth"),
		"bad-cert":  terminalSpec(&certAttempts, transport.ErrPeerCertificate, "pw-cert"),
		"bad-cfg":   terminalSpec(&configAttempts, transport.ErrUnsupportedNetwork, "pw-cfg"),
		"sibling":   {config: siblingCfg, password: "pw-sibling"},
	}}

	manager.Apply(plan)
	select {
	case <-siblingStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("sibling runtime did not start")
	}

	waitExited := func(tag string) *managedInstance {
		t.Helper()
		manager.mu.Lock()
		inst := manager.live[tag]
		manager.mu.Unlock()
		if inst == nil {
			t.Fatalf("missing instance for %q", tag)
		}
		select {
		case <-inst.done:
			return inst
		case <-time.After(2 * time.Second):
			t.Fatalf("instance %q did not exit", tag)
			return nil
		}
	}

	firstTransient := waitExited("transient")
	firstAuth := waitExited("bad-auth")
	firstCert := waitExited("bad-cert")
	firstCfg := waitExited("bad-cfg")
	manager.mu.Lock()
	siblingInst := manager.live["sibling"]
	manager.mu.Unlock()

	// Retry-budget exhaustion stays stopped until reconciliation rather than spinning a background loop.
	if got := manager.Statuses()["transient"]; got.State != "error" || got.Error != string(client.CodeNetwork) {
		t.Fatalf("transient status = %+v, want network error", got)
	}
	if transientAttempts.Load() != 1 {
		t.Fatalf("transient attempts before reconcile = %d, want 1", transientAttempts.Load())
	}

	// Reconciling the same plan recovers the transient failure, preserves sibling, and keeps terminal failures stopped.
	manager.Apply(plan)
	select {
	case <-transientBlocked:
	case <-time.After(2 * time.Second):
		t.Fatal("reconciling did not recover exited transient runtime")
	}
	manager.mu.Lock()
	recoveredTransient := manager.live["transient"]
	keptAuth := manager.live["bad-auth"]
	keptCert := manager.live["bad-cert"]
	keptCfg := manager.live["bad-cfg"]
	keptSibling := manager.live["sibling"]
	manager.mu.Unlock()

	if recoveredTransient == firstTransient {
		t.Fatal("Apply retained the exited transient instance instead of starting a replacement")
	}
	if keptSibling != siblingInst || siblingAttempts.Load() != 1 {
		t.Fatalf("unrelated sibling was disrupted: same=%v attempts=%d", keptSibling == siblingInst, siblingAttempts.Load())
	}
	if keptAuth != firstAuth || authAttempts.Load() != 1 {
		t.Fatalf("terminal auth failure was retried by Apply: attempts=%d", authAttempts.Load())
	}
	if keptCert != firstCert || certAttempts.Load() != 1 {
		t.Fatalf("terminal cert failure was retried by Apply: attempts=%d", certAttempts.Load())
	}
	if keptCfg != firstCfg || configAttempts.Load() != 1 {
		t.Fatalf("terminal config failure was retried by Apply: attempts=%d", configAttempts.Load())
	}

	// An unchanged running recovered instance stays preserved on a subsequent Apply.
	manager.Apply(plan)
	manager.mu.Lock()
	stillRecovered := manager.live["transient"]
	manager.mu.Unlock()
	if stillRecovered != recoveredTransient || transientAttempts.Load() != 2 {
		t.Fatalf("idempotent Apply replaced running recovered instance: attempts=%d", transientAttempts.Load())
	}

	// Explicit Reconnect overrides a terminal failure without touching siblings.
	if err := manager.Reconnect("bad-auth"); err != nil {
		t.Fatal(err)
	}
	waitExited("bad-auth")
	if authAttempts.Load() != 2 {
		t.Fatalf("explicit Reconnect did not retry terminal auth instance: attempts=%d", authAttempts.Load())
	}
	if siblingAttempts.Load() != 1 {
		t.Fatalf("explicit Reconnect disturbed sibling: attempts=%d", siblingAttempts.Load())
	}

	// Changing a terminal outbound's config replaces it via Apply.
	plan.specs["bad-cert"] = terminalSpec(&certAttempts, transport.ErrPeerCertificate, "pw-cert-updated")
	manager.Apply(plan)
	waitExited("bad-cert")
	if certAttempts.Load() != 2 {
		t.Fatalf("updated terminal config did not restart instance: attempts=%d", certAttempts.Load())
	}

	// Removal and shutdown cancel, join, and clear all remaining runtimes.
	manager.Apply(&Plan{specs: map[string]managedSpec{"sibling": plan.specs["sibling"]}})
	select {
	case <-recoveredTransient.done:
	case <-time.After(2 * time.Second):
		t.Fatal("removed recovered instance did not stop")
	}
	manager.Close()
	select {
	case <-siblingInst.done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not stop remaining sibling instance")
	}
}

func TestManagedOpenVPNCandidateReleaseOwnership(t *testing.T) {
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "1")
	var manager Manager
	t.Cleanup(manager.Close)
	entry := configuredOutbound{Tag: "vpn", Protocol: Protocol, Settings: Settings{
		Profile: testProfile(t, true), Username: "fixture", Password: "secret",
	}}
	raw, err := json.Marshal([]configuredOutbound{entry})
	if err != nil {
		t.Fatal(err)
	}

	// Initial abandoned candidate must release its loopback listener cleanly.
	_, abandoned, err := manager.Transform(raw)
	if err != nil {
		t.Fatal(err)
	}
	manager.mu.Lock()
	opened := manager.listener != nil
	manager.mu.Unlock()
	if !opened {
		t.Fatal("Transform did not open loopback listener for active candidate")
	}
	manager.Release(abandoned)
	manager.mu.Lock()
	stillOpen := manager.listener != nil
	remainingCandidates := len(manager.candidates)
	manager.mu.Unlock()
	if stillOpen || remainingCandidates != 0 {
		t.Fatalf("abandoned candidate leaked listener=%v candidates=%d", stillOpen, remainingCandidates)
	}
	// Release is idempotent and handles nil.
	manager.Release(abandoned)
	manager.Release(nil)

	// Overlapping candidates keep the listener open until all unapplied candidates are released.
	_, firstCandidate, err := manager.Transform(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, secondCandidate, err := manager.Transform(raw)
	if err != nil {
		t.Fatal(err)
	}
	manager.Release(firstCandidate)
	manager.mu.Lock()
	openForSecond := manager.listener != nil
	manager.mu.Unlock()
	if !openForSecond {
		t.Fatal("releasing first candidate closed listener still owned by second candidate")
	}

	// Applying a candidate promotes listener ownership to live runtimes; later Release is a no-op.
	manager.Apply(secondCandidate)
	manager.Release(secondCandidate)
	manager.mu.Lock()
	appliedListener := manager.listener
	manager.mu.Unlock()
	if appliedListener == nil {
		t.Fatal("Release after Apply closed applied listener")
	}

	// A rejected later candidate must not close the listener owned by the applied plan.
	_, rejectedCandidate, err := manager.Transform(raw)
	if err != nil {
		t.Fatal(err)
	}
	manager.Release(rejectedCandidate)
	manager.mu.Lock()
	preservedListener := manager.listener
	manager.mu.Unlock()
	if preservedListener != appliedListener {
		t.Fatal("releasing abandoned candidate disturbed applied listener")
	}

	// Explicit Close releases both live runtimes and pending candidate claims.
	_, beforeClose, err := manager.Transform(raw)
	if err != nil {
		t.Fatal(err)
	}
	manager.Close()
	manager.Release(beforeClose)
	manager.mu.Lock()
	leakedAfterClose := manager.listener != nil || len(manager.live) != 0 || len(manager.candidates) != 0
	manager.mu.Unlock()
	if leakedAfterClose {
		t.Fatal("Close left OpenVPN resources behind")
	}
}
