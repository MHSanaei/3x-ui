//go:build linux

package tsubasa

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestIsolatedLookFallbackFixture is a dummy local TCP/UDP sink for the
// reserved-in-guest public pin. It does not proxy or contact any other host.
func TestIsolatedLookFallbackFixture(t *testing.T) {
	if os.Getenv("TSUBASA_LOOK_FALLBACK_FIXTURE") != "1" {
		t.Skip("subprocess helper")
	}
	requireIsolatedGuest(t)
	tcp, err := net.Listen("tcp4", "93.184.216.34:443")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", "93.184.216.34:443")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		for {
			conn, e := tcp.Accept()
			if e != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	go func() {
		var b [2048]byte
		for {
			if _, _, e := udp.ReadFrom(b[:]); e != nil {
				return
			}
		}
	}()
	if err = os.WriteFile(os.Getenv("TSUBASA_LOOK_FIXTURE_READY"), []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(time.Second)
	}
}

// TestIsolatedBrowserLookConnectivity tests official clients and servers with QUIC/TLS looks.
// The pin routes only to a dummy endpoint inside a NIC-less guest.
func TestIsolatedBrowserLookConnectivity(t *testing.T) {
	requireIsolatedGuest(t)
	fixtureRun(t, "ip", "netns", "add", "ts-look-pin")
	defer func() { _ = exec.Command("ip", "netns", "del", "ts-look-pin").Run() }()
	fixtureRun(t, "ip", "link", "add", "look-host", "type", "veth", "peer", "name", "look-peer")
	defer func() { _ = exec.Command("ip", "link", "del", "look-host").Run() }()
	fixtureRun(t, "ip", "link", "set", "look-peer", "netns", "ts-look-pin")
	fixtureRun(t, "ip", "addr", "add", "198.51.100.1/30", "dev", "look-host")
	fixtureRun(t, "ip", "link", "set", "look-host", "up")
	fixtureRun(t, "ip", "-n", "ts-look-pin", "addr", "add", "198.51.100.2/30", "dev", "look-peer")
	fixtureRun(t, "ip", "-n", "ts-look-pin", "link", "set", "look-peer", "up")
	fixtureRun(t, "ip", "-n", "ts-look-pin", "link", "set", "lo", "up")
	fixtureRun(t, "ip", "-n", "ts-look-pin", "addr", "add", "93.184.216.34/32", "dev", "lo")
	fixtureRun(t, "ip", "route", "add", "93.184.216.34/32", "via", "198.51.100.2", "dev", "look-host")
	defer func() {
		_ = exec.Command("ip", "route", "del", "93.184.216.34/32", "via", "198.51.100.2", "dev", "look-host").Run()
	}()
	fixtureRun(t, "ping", "-c", "1", "-W", "2", "93.184.216.34")
	root, err := os.MkdirTemp("", "ts-look-pin-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	ready := filepath.Join(root, "ready")
	fallback := exec.CommandContext(ctx, "ip", "netns", "exec", "ts-look-pin", os.Args[0], "-test.run=^TestIsolatedLookFallbackFixture$")
	fallback.Env = append(os.Environ(), "TSUBASA_LOOK_FALLBACK_FIXTURE=1", "TSUBASA_LOOK_FIXTURE_READY="+ready)
	if err = fallback.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fallback.Process.Kill(); _ = fallback.Wait() }()
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		if _, e := os.Stat(ready); e == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err = os.Stat(ready); err != nil {
		t.Fatal("local dummy TCP/UDP pinned endpoint not ready")
	}
	for _, tc := range []struct{ mode, transport string }{{"quic", "udp"}, {"tls", "faketcp"}} {
		t.Run(tc.mode, func(t *testing.T) {
			r, e := os.MkdirTemp("", "ts-look-")
			if e != nil {
				t.Fatal(e)
			}
			defer os.RemoveAll(r)
			c := NewController(filepath.Join(r, "runtime"))
			defer c.Stop(context.Background())
			d := lookModeDraft(t, tc.mode, tc.transport)
			d.Binary = os.Getenv("TSUBASA_TEST_BINARY")
			d.ListenIP = "192.0.2.1"
			var settings InboundSettings
			if err = json.Unmarshal([]byte(d.Settings), &settings); err != nil {
				t.Fatal(err)
			}
			const password = "isolated-browser-look-secret"
			settings.Clients[0].Password = password
			raw, e := json.Marshal(settings)
			if e != nil {
				t.Fatal(e)
			}
			d.Settings = string(raw)
			if e = c.Reconcile(ctx, d, time.Now()); e != nil {
				t.Fatal(e)
			}
			if !c.MatchesConfig(d, time.Now()) {
				t.Fatal("look runtime not matched")
			}
			peer := func(pw string) func() {
				t.Helper()
				cmd := exec.CommandContext(ctx, "ip", "netns", "exec", "peer", d.Binary, "-mode", "client", "-transport", tc.transport,
					"-tun-addr", "10.9.0.2/24", "-server", "192.0.2.1:15300", "-routes", "10.9.0.0/24",
					"-fec", "-look", tc.mode, "-look-name", "public.example.com")
				cmd.Env = append(os.Environ(), "TSUBASA_PASSWORD="+pw)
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
			ping := func(want bool, timeout time.Duration) {
				t.Helper()
				until := time.Now().Add(timeout)
				for time.Now().Before(until) {
					pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
					e := exec.CommandContext(pctx, "ip", "netns", "exec", "peer", "ping", "-c", "1", "-W", "1", "10.9.0.1").Run()
					pcancel()
					if e == nil {
						if !want {
							t.Fatal("unauthorized look client moved traffic")
						}
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
				if want {
					t.Fatal("authorized browser-look tunnel did not transfer packets")
				}
			}
			func() { stop := peer("wrong-isolated-look-secret"); defer stop(); ping(false, 5*time.Second) }()
			func() { stop := peer(password); defer stop(); ping(true, 30*time.Second) }()
		})
	}
}

// TestIsolatedRawUDPConnectivity proves that explicitly advertising no client
// obfuscation does not weaken the independent roster password authentication.
func TestIsolatedRawUDPConnectivity(t *testing.T) {
	requireIsolatedGuest(t)
	root, err := os.MkdirTemp("", "ts-raw-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	c := NewController(filepath.Join(root, "runtime"))
	defer c.Stop(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	d := serverOptionsDraft(t, `,"server":{"gateway":false},"link":{"mode":"none"}`)
	d.Binary = os.Getenv("TSUBASA_TEST_BINARY")
	d.ListenIP = "192.0.2.1"
	var settings InboundSettings
	if err = json.Unmarshal([]byte(d.Settings), &settings); err != nil {
		t.Fatal(err)
	}
	const password = "isolated-raw-udp-secret"
	settings.Clients[0].Password = password
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	d.Settings = string(raw)
	if err = c.Reconcile(ctx, d, time.Now()); err != nil {
		t.Fatal(err)
	}
	if c.prepared.Config.Link != nil {
		t.Fatal("raw link-only mode changed server runtime")
	}
	peer := func(pw string) func() {
		t.Helper()
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", "peer", d.Binary, "-mode", "client", "-transport", "udp", "-tun-addr", "10.9.0.2/24", "-server", "192.0.2.1:15300", "-routes", "10.9.0.0/24", "-fec")
		cmd.Env = append(os.Environ(), "TSUBASA_PASSWORD="+pw)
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
	ping := func(want bool, timeout time.Duration) {
		t.Helper()
		until := time.Now().Add(timeout)
		for time.Now().Before(until) {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			e := exec.CommandContext(pctx, "ip", "netns", "exec", "peer", "ping", "-c", "1", "-W", "1", "10.9.0.1").Run()
			pcancel()
			if e == nil {
				if !want {
					t.Fatal("raw UDP client bypassed roster authentication")
				}
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		if want {
			t.Fatal("authenticated raw UDP client did not transfer traffic")
		}
	}
	func() { stop := peer("wrong-isolated-raw-secret"); defer stop(); ping(false, 5*time.Second) }()
	func() { stop := peer(password); defer stop(); ping(true, 20*time.Second) }()
}
