package xray

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	wireguard "github.com/xtls/xray-core/proxy/wireguard"

	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
)

// e2eCore is a real xray-core process plus a connected panel API client.
type e2eCore struct {
	api  *XrayAPI
	cmd  *exec.Cmd
	port int
}

// alive reports whether the core is still serving its API port. A gRPC call
// that hands the core an account type its inbound does not expect takes the
// whole process down, so every user probe checks this.
func (c *e2eCore) alive() bool {
	if c.cmd.ProcessState != nil {
		return false
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", c.port), time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// startE2ECore boots xray-core with the given inbounds plus the api inbound the
// panel talks through, and returns a connected client. Skips unless
// XRAY_E2E_BINARY points at an xray built from the version go.mod pins.
func startE2ECore(t *testing.T, inbounds []any, customize ...func(map[string]any)) *e2eCore {
	t.Helper()
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray binary to run this test")
	}

	apiPort := freePort(t)
	all := []any{
		map[string]any{
			"listen":   "127.0.0.1",
			"port":     apiPort,
			"protocol": "tunnel",
			"settings": map[string]any{"rewriteAddress": "127.0.0.1"},
			"tag":      "api",
		},
	}
	all = append(all, inbounds...)

	cfg := map[string]any{
		"log": map[string]any{"loglevel": "warning"},
		"api": map[string]any{
			"services": []string{"HandlerService", "StatsService", "RoutingService"},
			"tag":      "api",
		},
		"inbounds": all,
		"outbounds": []any{
			map[string]any{"protocol": "freedom", "settings": map[string]any{}, "tag": "direct"},
			map[string]any{"protocol": "blackhole", "settings": map[string]any{}, "tag": "blocked"},
		},
		"routing": map[string]any{
			"domainStrategy": "AsIs",
			"rules": []any{
				map[string]any{"type": "field", "inboundTag": []string{"api"}, "outboundTag": "api"},
			},
		},
		"policy": map[string]any{
			"levels": map[string]any{
				"0": map[string]any{"statsUserUplink": true, "statsUserDownlink": true, "statsUserOnline": true},
			},
			"system": map[string]any{"statsInboundUplink": true, "statsInboundDownlink": true},
		},
		"stats": map[string]any{},
	}
	for _, apply := range customize {
		apply(cfg)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "-c", cfgPath)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start xray: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	waitForPort(t, apiPort)

	api := &XrayAPI{}
	if err := api.Init(apiPort); err != nil {
		t.Fatalf("api init: %v", err)
	}
	t.Cleanup(api.Close)
	waitForXrayAPIReady(t, api, apiPort)
	return &e2eCore{api: api, cmd: cmd, port: apiPort}
}

// ssKey builds a base64 shadowsocks-2022 key of the given byte length.
func ssKey(n int, seed byte) string {
	raw := make([]byte, n)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// panelUser mirrors the map shape the panel's client-apply paths hand to
// AddUser: every field is always present, unused ones are empty.
func panelUser(email string, fields map[string]any) map[string]any {
	user := map[string]any{
		"email":        email,
		"id":           "",
		"auth":         "",
		"security":     "",
		"flow":         "",
		"password":     "",
		"cipher":       "",
		"publicKey":    "",
		"allowedIPs":   nil,
		"preSharedKey": "",
		"keepAlive":    "",
	}
	maps.Copy(user, fields)
	return user
}

// TestXrayAPI_E2E_Users runs the panel's add/remove user surface against a live
// core for every protocol it builds accounts for, pinning the error texts
// IsUserExistsErr, IsMissingHandlerErr and IsMissingUserErr match on.
func TestXrayAPI_E2E_Users(t *testing.T) {
	c := startE2ECore(t, []any{
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "vmess", "tag": "vmess-in",
			"settings": map[string]any{"clients": []any{
				map[string]any{"id": "b831381d-6324-4d53-ad4f-8cda48b30811", "email": "seed-vmess"},
			}},
		},
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "vless", "tag": "vless-in",
			"settings": map[string]any{"clients": []any{
				map[string]any{"id": "b831381d-6324-4d53-ad4f-8cda48b30812", "email": "seed-vless"},
			}, "decryption": "none"},
		},
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "trojan", "tag": "trojan-in",
			"settings": map[string]any{"clients": []any{
				map[string]any{"password": "seed-pw", "email": "seed-trojan"},
			}},
		},
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "shadowsocks", "tag": "ss-in",
			"settings": map[string]any{
				"method": "aes-256-gcm", "network": "tcp,udp",
				"clients": []any{map[string]any{"method": "aes-256-gcm", "password": "seed-pw", "email": "seed-ss"}},
			},
		},
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "shadowsocks", "tag": "ss2022-in",
			"settings": map[string]any{
				"method": "2022-blake3-aes-256-gcm", "password": ssKey(32, 1), "network": "tcp,udp",
				"clients": []any{map[string]any{"password": ssKey(32, 9), "email": "seed-ss2022"}},
			},
		},
	})

	tests := []struct {
		name     string
		protocol string
		tag      string
		user     map[string]any
		// rejectsDuplicateEmail is false for the legacy shadowsocks inbound,
		// whose validator does not dedupe emails at all.
		rejectsDuplicateEmail bool
	}{
		{
			name: "vmess", protocol: "vmess", tag: "vmess-in",
			user:                  panelUser("e2e-vmess", map[string]any{"id": "b831381d-6324-4d53-ad4f-8cda48b30821", "security": "auto"}),
			rejectsDuplicateEmail: true,
		},
		{
			name: "vless", protocol: "vless", tag: "vless-in",
			user:                  panelUser("e2e-vless", map[string]any{"id": "b831381d-6324-4d53-ad4f-8cda48b30822", "flow": "xtls-rprx-vision"}),
			rejectsDuplicateEmail: true,
		},
		{
			name: "trojan", protocol: "trojan", tag: "trojan-in",
			user:                  panelUser("e2e-trojan", map[string]any{"password": "e2e-pw"}),
			rejectsDuplicateEmail: true,
		},
		{
			name: "shadowsocks legacy", protocol: "shadowsocks", tag: "ss-in",
			user:                  panelUser("e2e-ss", map[string]any{"password": "e2e-pw", "cipher": "aes-256-gcm"}),
			rejectsDuplicateEmail: false,
		},
		{
			name: "shadowsocks 2022", protocol: "shadowsocks", tag: "ss2022-in",
			user:                  panelUser("e2e-ss2022", map[string]any{"password": ssKey(32, 40), "cipher": "2022-blake3-aes-256-gcm"}),
			rejectsDuplicateEmail: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			email := tt.user["email"].(string)
			if err := c.api.AddUser(tt.protocol, tt.tag, tt.user); err != nil {
				t.Fatalf("AddUser: %v", err)
			}
			if !c.alive() {
				t.Fatal("core died on AddUser: the account type does not match the running inbound")
			}

			if tt.rejectsDuplicateEmail {
				err := c.api.AddUser(tt.protocol, tt.tag, tt.user)
				if err == nil {
					t.Fatal("adding a user whose email is taken must fail")
				}
				if !IsUserExistsErr(err) {
					t.Fatalf("duplicate-email error not matched by IsUserExistsErr: %q", err)
				}
			}

			if present, err := c.api.HasInboundUser(t.Context(), email); err != nil || !present {
				t.Fatalf("runtime presence before removal: %v, %v", present, err)
			}
			if err := c.api.RemoveUser(tt.tag, email); err != nil {
				t.Fatalf("RemoveUser: %v", err)
			}
			if present, err := c.api.HasInboundUser(t.Context(), email); err != nil || present {
				t.Fatalf("runtime presence after removal: %v, %v", present, err)
			}
			err := c.api.RemoveUser(tt.tag, email)
			if err == nil {
				t.Fatal("the user is still registered after RemoveUser")
			}
			if !IsMissingHandlerErr(err) {
				t.Fatalf("missing-user error not matched by IsMissingHandlerErr: %q", err)
			}
			if !IsMissingUserErr(err) {
				t.Fatalf("missing-user error not matched by IsMissingUserErr: %q", err)
			}
		})
	}

	t.Run("unknown inbound tag", func(t *testing.T) {
		err := c.api.AddUser("vmess", "no-such-tag", panelUser("e2e-ghost", map[string]any{"id": "b831381d-6324-4d53-ad4f-8cda48b30899"}))
		if err == nil {
			t.Fatal("AddUser on an unknown tag must fail")
		}
		if !IsMissingHandlerErr(err) {
			t.Fatalf("unknown-tag error not matched by IsMissingHandlerErr: %q", err)
		}
		err = c.api.RemoveUser("no-such-tag", "e2e-ghost")
		if err == nil {
			t.Fatal("RemoveUser on an unknown tag must fail")
		}
		if IsMissingUserErr(err) {
			t.Fatalf("a missing handler must not read as a missing user: %q", err)
		}
	})
}

// TestXrayAPI_E2E_ShadowsocksAccountTypeGuess is the regression for the crash
// that took the whole core down: a shadowsocks user whose cipher the panel
// could not resolve used to be sent as a shadowsocks-2022 account, which the
// legacy inbound casts without checking. Every case here must leave the core
// running.
func TestXrayAPI_E2E_ShadowsocksAccountTypeGuess(t *testing.T) {
	c := startE2ECore(t, []any{
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "shadowsocks", "tag": "ss-in",
			"settings": map[string]any{
				"method": "aes-256-gcm", "network": "tcp,udp",
				"clients": []any{map[string]any{"method": "aes-256-gcm", "password": "seed-pw", "email": "seed-ss"}},
			},
		},
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "shadowsocks", "tag": "ss2022-in",
			"settings": map[string]any{
				"method": "2022-blake3-aes-256-gcm", "password": ssKey(32, 1), "network": "tcp,udp",
				"clients": []any{map[string]any{"password": ssKey(32, 9), "email": "seed-ss2022"}},
			},
		},
	})

	// The auto-renew path hands over the client object straight out of the
	// inbound's settings, which carries the cipher under "method".
	t.Run("client object from settings", func(t *testing.T) {
		user := map[string]any{"email": "renew-ss", "password": "pw", "method": "aes-256-gcm", "enable": true}
		if err := c.api.AddUser("shadowsocks", "ss-in", user); err != nil {
			t.Fatalf("AddUser with the settings-shaped client: %v", err)
		}
		if !c.alive() {
			t.Fatal("core died: a legacy shadowsocks client was sent as a 2022 account")
		}
		if err := c.api.RemoveUser("ss-in", "renew-ss"); err != nil {
			t.Fatalf("RemoveUser: %v", err)
		}
	})

	t.Run("cipher missing entirely", func(t *testing.T) {
		err := c.api.AddUser("shadowsocks", "ss-in", map[string]any{"email": "nocipher", "password": "pw"})
		if err == nil {
			t.Fatal("a shadowsocks user with no resolvable cipher must be refused, not guessed")
		}
		if !c.alive() {
			t.Fatal("core died on a shadowsocks user with no cipher")
		}
	})

	t.Run("legacy cipher against a 2022 inbound", func(t *testing.T) {
		// The reverse mismatch is only reachable when the panel's view of the
		// inbound has drifted from the running one; the account type is still
		// the one the cipher names, so the panel never guesses here.
		user := map[string]any{"email": "drift", "password": ssKey(32, 50), "cipher": "2022-blake3-aes-256-gcm"}
		if err := c.api.AddUser("shadowsocks", "ss2022-in", user); err != nil {
			t.Fatalf("AddUser: %v", err)
		}
		if !c.alive() {
			t.Fatal("core died adding a 2022 user to a 2022 inbound")
		}
		if err := c.api.RemoveUser("ss2022-in", "drift"); err != nil {
			t.Fatalf("RemoveUser: %v", err)
		}
	})
}

// TestXrayAPI_E2E_ShadowsocksAddIsIdempotent covers the legacy shadowsocks
// inbound accepting a second user under an email it already holds: one removal
// then left the client connectable. Adding twice must leave exactly one
// registration, so a single removal fully revokes the client.
func TestXrayAPI_E2E_ShadowsocksAddIsIdempotent(t *testing.T) {
	c := startE2ECore(t, []any{
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "shadowsocks", "tag": "ss-in",
			"settings": map[string]any{
				"method": "aes-256-gcm", "network": "tcp,udp",
				"clients": []any{map[string]any{"method": "aes-256-gcm", "password": "seed-pw", "email": "seed-ss"}},
			},
		},
	})

	user := map[string]any{"email": "dup-ss", "password": "pw", "cipher": "aes-256-gcm"}
	for i := range 2 {
		if err := c.api.AddUser("shadowsocks", "ss-in", user); err != nil {
			t.Fatalf("AddUser #%d: %v", i+1, err)
		}
	}

	if err := c.api.RemoveUser("ss-in", "dup-ss"); err != nil {
		t.Fatalf("RemoveUser: %v", err)
	}
	err := c.api.RemoveUser("ss-in", "dup-ss")
	if err == nil {
		t.Fatal("a second registration survived removal: a disabled client would keep connecting")
	}
	if !IsMissingHandlerErr(err) {
		t.Fatalf("missing-user error not matched by IsMissingHandlerErr: %q", err)
	}
}

func TestXrayAPI_E2E_BoundVLESSRemnant(t *testing.T) {
	const email = "bound-runtime@example.test"
	const original = "b831381d-6324-4d53-ad4f-8cda48b30812"
	const replacement = "b831381d-6324-4d53-ad4f-8cda48b30822"
	inbound := func(tag, id string) map[string]any {
		return map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "vless", "tag": tag,
			"settings": map[string]any{"decryption": "none", "clients": []any{
				map[string]any{"email": email, "id": id},
			}},
		}
	}
	c := startE2ECore(t, []any{
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "tunnel", "tag": "unrelated-tunnel",
			"settings": map[string]any{"rewriteAddress": "127.0.0.1"},
		},
		inbound("obsolete", original), inbound("replacement", replacement),
	})
	hasUser := func(tag string) bool {
		t.Helper()
		resp, err := (*c.api.HandlerServiceClient).GetInboundUsers(t.Context(), &command.GetInboundUserRequest{Tag: tag, Email: email})
		if err != nil {
			t.Fatal(err)
		}
		for _, user := range resp.GetUsers() {
			if user.GetEmail() == email {
				return true
			}
		}
		return false
	}
	if absent, err := c.api.HasInboundUser(t.Context(), "absent@example.test"); err != nil || absent {
		t.Fatalf("non-UserManager handler interfered with verification: present=%v err=%v", absent, err)
	}
	blocked := errors.New("desired state still contains the original membership")
	if err := c.api.RemoveBoundVLESSUsers(t.Context(), email, original, func() error { return blocked }); !errors.Is(err, blocked) {
		t.Fatalf("expected the blocking proof result: %v", err)
	}
	if !hasUser("obsolete") || !hasUser("replacement") {
		t.Fatal("failed desired-state proof removed a live user")
	}
	checks := 0
	for range 2 {
		if err := c.api.RemoveBoundVLESSUsers(t.Context(), email, original, func() error { checks++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if obsolete, current, alive := hasUser("obsolete"), hasUser("replacement"), c.alive(); checks != 2 || obsolete || !current || !alive {
		t.Fatalf("bound cleanup: checks=%d obsolete=%v replacement=%v core=%v", checks, obsolete, current, alive)
	}
}

// TestXrayAPI_E2E_NewClientTrafficIsCounted proves against a live core that a
// counter appearing after the baseline poll is reported in full: xray creates a
// user's counter on first use, and dropping that first sample lost a new
// client's traffic for a whole polling interval.
func TestXrayAPI_E2E_NewClientTrafficIsCounted(t *testing.T) {
	const payload = 64 * 1024

	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backend := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, payload))
	})}
	go func() { _ = backend.Serve(backendLn) }()
	t.Cleanup(func() { _ = backend.Close() })

	proxyPort := freePort(t)
	c := startE2ECore(t, []any{
		map[string]any{
			"listen": "127.0.0.1", "port": proxyPort, "protocol": "http", "tag": "http-in",
			"settings": map[string]any{
				"accounts": []any{map[string]any{"user": "e2e-fresh", "pass": "e2e-pass"}},
			},
		},
	})

	// Baseline poll: the client's counter does not exist yet.
	if _, _, err := c.api.GetTraffic(); err != nil {
		t.Fatalf("GetTraffic (baseline): %v", err)
	}

	proxyURL, err := url.Parse(fmt.Sprintf("http://e2e-fresh:e2e-pass@127.0.0.1:%d", proxyPort))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(fmt.Sprintf("http://%s/", backendLn.Addr().String()))
	if err != nil {
		t.Fatalf("proxied request: %v", err)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("reading the proxied response: %v", err)
	}
	if n != payload {
		t.Fatalf("proxied %d bytes, want %d", n, payload)
	}
	time.Sleep(500 * time.Millisecond)

	_, clients, err := c.api.GetTraffic()
	if err != nil {
		t.Fatalf("GetTraffic: %v", err)
	}
	var got *ClientTraffic
	for _, ct := range clients {
		if ct.Email == "e2e-fresh" {
			got = ct
		}
	}
	if got == nil {
		t.Fatalf("the new client's traffic was dropped; reported clients: %+v", clients)
	}
	if got.Down < payload {
		t.Fatalf("downlink = %d, want at least the %d bytes that were proxied", got.Down, payload)
	}
}

// TestXrayAPI_E2E_TestRoutePortRange keeps TestRoute from wrapping an
// out-of-range port into the uint32 the core is asked about.
func TestXrayAPI_E2E_TestRoutePortRange(t *testing.T) {
	c := startE2ECore(t, nil)

	for _, port := range []int{-1, 65536, 70000} {
		if _, err := c.api.TestRoute(RouteTestRequest{Domain: "example.com", Port: port}); err == nil {
			t.Fatalf("TestRoute accepted the out-of-range port %d", port)
		}
	}
	if _, err := c.api.TestRoute(RouteTestRequest{Domain: "example.com", Port: 65535}); err != nil {
		t.Fatalf("TestRoute rejected the valid port 65535: %v", err)
	}
}

func e2eInboundEmails(t *testing.T, c *e2eCore, tag string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), handlerRPCTimeout)
	defer cancel()
	resp, err := (*c.api.HandlerServiceClient).GetInboundUsers(ctx, &command.GetInboundUserRequest{Tag: tag})
	if err != nil {
		t.Fatalf("list users of %s: %v", tag, err)
	}
	emails := make([]string, 0, len(resp.GetUsers()))
	for _, u := range resp.GetUsers() {
		emails = append(emails, u.GetEmail())
	}
	slices.Sort(emails)
	return emails
}

// A client's WireGuard devices are peers sharing its email. The core must keep each
// one, and removing the client must drop all of them and nobody else's.
func TestXrayAPI_E2E_WireguardDevicesShareAnEmail(t *testing.T) {
	serverKey, _, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	_, otherPub, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	c := startE2ECore(t, []any{map[string]any{
		"listen": "127.0.0.1", "port": freePort(t), "protocol": "wireguard", "tag": "wg-in",
		"settings": map[string]any{
			"secretKey": serverKey, "mtu": 1420,
			"peers": []any{map[string]any{"publicKey": otherPub, "allowedIPs": []string{"10.0.0.2/32"}, "email": "other"}},
		},
	}})

	devices := make([]map[string]any, 3)
	for i := range devices {
		_, pub, err := wgutil.GenerateWireguardKeypair()
		if err != nil {
			t.Fatal(err)
		}
		devices[i] = map[string]any{
			"email": "multi", "publicKey": pub, "keepAlive": "25",
			"allowedIPs": []string{fmt.Sprintf("10.0.0.%d/32", 10+i)},
		}
		if err := c.api.AddUser("wireguard", "wg-in", devices[i]); err != nil || !c.alive() {
			t.Fatalf("add device %d: err=%v alive=%v", i+1, err, c.alive())
		}
	}
	if got, want := e2eInboundEmails(t, c, "wg-in"), []string{"multi", "multi", "multi", "other"}; !slices.Equal(got, want) {
		t.Fatalf("peers after adding three devices = %v, want %v", got, want)
	}

	if err := c.api.RemoveWireguardUsers("wg-in", "multi"); err != nil || !c.alive() {
		t.Fatalf("remove the client's peers: err=%v alive=%v", err, c.alive())
	}
	if got, want := e2eInboundEmails(t, c, "wg-in"), []string{"other"}; !slices.Equal(got, want) {
		t.Fatalf("peers after removing the client = %v, want %v", got, want)
	}

	// Re-enabling a device re-adds the peer it had before.
	if err := c.api.AddUser("wireguard", "wg-in", devices[1]); err != nil || !c.alive() {
		t.Fatalf("re-add a removed device: err=%v alive=%v", err, c.alive())
	}
	if got, want := e2eInboundEmails(t, c, "wg-in"), []string{"multi", "other"}; !slices.Equal(got, want) {
		t.Fatalf("peers after re-adding one device = %v, want %v", got, want)
	}
}

func TestXrayAPI_E2E_ReadinessChecksWireGuardAndSOCKS(t *testing.T) {
	serverKey, _, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	peers := make([]map[string]any, 2)
	for i := range peers {
		_, key, err := wgutil.GenerateWireguardKeypair()
		if err != nil {
			t.Fatal(err)
		}
		peers[i] = map[string]any{"email": "same", "publicKey": key, "allowedIPs": []string{fmt.Sprintf("10.0.0.%d/32", i+2)}}
	}
	inbounds := []map[string]any{
		{
			"listen": "127.0.0.1", "port": freePort(t), "tag": "wg", "protocol": "wireguard",
			"settings": map[string]any{"secretKey": serverKey, "peers": peers},
		},
		{
			"listen": "127.0.0.1", "port": freePort(t), "tag": "socks", "protocol": "socks",
			"settings": map[string]any{"auth": "noauth"},
		},
	}
	core := startE2ECore(t, []any{inbounds[0], inbounds[1]})
	raw, err := json.Marshal(map[string]any{"inbounds": append([]map[string]any{{"tag": "api", "listen": "127.0.0.1", "port": core.port, "protocol": "tunnel", "settings": map[string]any{"rewriteAddress": "127.0.0.1"}}}, inbounds...)})
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	targets, err := readinessTargets(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := probeReady(ctx, *core.api.HandlerServiceClient, targets); err != nil {
		t.Fatalf("pinned core did not verify: %v", err)
	}
}

func e2eWireguardPeers(t *testing.T, c *e2eCore, tag string) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), handlerRPCTimeout)
	defer cancel()
	resp, err := (*c.api.HandlerServiceClient).GetInboundUsers(ctx, &command.GetInboundUserRequest{Tag: tag})
	if err != nil {
		t.Fatalf("list peers of %s: %v", tag, err)
	}
	peers := make(map[string]string, len(resp.GetUsers()))
	for _, u := range resp.GetUsers() {
		account, err := u.GetAccount().GetInstance()
		if err != nil {
			t.Fatal(err)
		}
		peers[account.(*wireguard.PeerConfig).GetPublicKey()] = u.GetEmail()
	}
	return peers
}

// Disabling one device must take exactly its peer out of the core. The core removes
// by email, which the client's other devices share, so the removal goes by key.
func TestXrayAPI_E2E_WireguardPeerRemovedByKey(t *testing.T) {
	serverKey, _, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	c := startE2ECore(t, []any{map[string]any{
		"listen": "127.0.0.1", "port": freePort(t), "protocol": "wireguard", "tag": "wg-in",
		"settings": map[string]any{"secretKey": serverKey, "mtu": 1420, "peers": []any{}},
	}})

	keys := make([]string, 4)
	want := make(map[string]string, len(keys))
	for i := range keys {
		_, pub, err := wgutil.GenerateWireguardKeypair()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = pub
		email := "multi"
		if i == 3 {
			email = "other"
		}
		user := map[string]any{"email": email, "publicKey": pub, "allowedIPs": []string{fmt.Sprintf("10.0.0.%d/32", 10+i)}}
		if err := c.api.AddUser("wireguard", "wg-in", user); err != nil {
			t.Fatalf("add peer %d: %v", i, err)
		}
		hexKey, err := wgutil.KeyToHex(pub)
		if err != nil {
			t.Fatal(err)
		}
		want[hexKey] = email
	}

	if err := c.api.RemoveWireguardPeer("wg-in", keys[1]); err != nil || !c.alive() {
		t.Fatalf("remove one device: err=%v alive=%v", err, c.alive())
	}
	gone, _ := wgutil.KeyToHex(keys[1])
	delete(want, gone)
	if got := e2eWireguardPeers(t, c, "wg-in"); !maps.Equal(got, want) {
		t.Fatalf("peers after removing one device = %v, want %v", got, want)
	}

	// The reconcile repeats the removal once the peer is already gone.
	if err := c.api.RemoveWireguardPeer("wg-in", keys[1]); err != nil || !c.alive() {
		t.Fatalf("repeat the removal: err=%v alive=%v", err, c.alive())
	}
	if got := e2eWireguardPeers(t, c, "wg-in"); !maps.Equal(got, want) {
		t.Fatalf("peers after repeating the removal = %v, want %v", got, want)
	}
}

// The batch workers share one gRPC channel into a real core: a registration that is lost,
// doubled or left behind there is invisible to a fake handler service.
func TestXrayAPI_E2E_BatchUsers(t *testing.T) {
	c := startE2ECore(t, []any{
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "vless", "tag": "batch-vless",
			"settings": map[string]any{"clients": []any{}, "decryption": "none"},
		},
		map[string]any{
			"listen": "127.0.0.1", "port": freePort(t), "protocol": "shadowsocks", "tag": "batch-ss",
			"settings": map[string]any{
				"method": "aes-256-gcm", "network": "tcp,udp",
				"clients": []any{map[string]any{"method": "aes-256-gcm", "password": "seed-pw", "email": "seed-ss"}},
			},
		},
	})

	const total = 200
	adds := make([]UserAddOp, total)
	var all, even, odd []string
	for i := range adds {
		email := fmt.Sprintf("user-%03d@e2e", i)
		adds[i] = UserAddOp{Replace: true, User: panelUser(email, map[string]any{
			"id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
		})}
		all = append(all, email)
		if i%2 == 0 {
			even = append(even, email)
		} else {
			odd = append(odd, email)
		}
	}
	for i, err := range c.api.AddUsers("vless", "batch-vless", adds, 4) {
		if err != nil {
			t.Fatalf("AddUsers[%d]: %v", i, err)
		}
	}
	if got := e2eInboundEmails(t, c, "batch-vless"); !slices.Equal(got, all) {
		t.Fatalf("core holds %d vless users after the batch add, want the %d sent", len(got), total)
	}

	removals := append(slices.Clone(even), "ghost@e2e")
	errs := c.api.RemoveUsers("batch-vless", removals, 4)
	for i, err := range errs[:len(even)] {
		if err != nil {
			t.Fatalf("RemoveUsers[%s]: %v", removals[i], err)
		}
	}
	if ghost := errs[len(even)]; ghost == nil || !IsMissingHandlerErr(ghost) {
		t.Fatalf("removing an absent user in a batch = %v, want its own missing-user error", ghost)
	}
	if got := e2eInboundEmails(t, c, "batch-vless"); !slices.Equal(got, odd) {
		t.Fatalf("after removing every even user the core holds %d users, want exactly the %d odd ones", len(got), len(odd))
	}

	// Legacy shadowsocks accepts a second registration of one email; Replace is what prevents it.
	ssAdd := func(email string, replace bool) error {
		user := map[string]any{"email": email, "password": "pw", "cipher": "aes-256-gcm"}
		return c.api.AddUsers("shadowsocks", "batch-ss", []UserAddOp{{User: user, Replace: replace}}, 4)[0]
	}
	for range 2 {
		if err := ssAdd("replaced-ss", true); err != nil {
			t.Fatalf("AddUsers(replace): %v", err)
		}
		if err := ssAdd("stacked-ss", false); err != nil {
			t.Fatalf("AddUsers(no replace): %v", err)
		}
	}
	want := []string{"replaced-ss", "seed-ss", "stacked-ss", "stacked-ss"}
	if got := e2eInboundEmails(t, c, "batch-ss"); !slices.Equal(got, want) {
		t.Fatalf("legacy shadowsocks registrations = %v, want %v", got, want)
	}
	if !c.alive() {
		t.Fatal("the core died during the batch")
	}
}
