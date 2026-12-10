package xray

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/proxy/masque"
	"github.com/xtls/xray-core/proxy/wireguard"
	"google.golang.org/grpc"

	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
)

const readinessTestEmail = "ready@test"

func readinessTestConfig(t *testing.T, apiPort int) *Config {
	t.Helper()
	return &Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: apiPort, Protocol: "tunnel"},
		{Tag: "users", Port: 12345, Protocol: "vless", Settings: []byte(`{"clients":[{"email":"` + readinessTestEmail + `","id":"11111111-1111-4111-8111-111111111111"}]}`)},
	}}
}

func startReadinessTestProcess(t *testing.T, cfg *Config, fixture *testxray.HandlerServer) *Process {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", bin)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(filepath.Join(bin, GetBinaryName()), []byte(testxray.CoreScript("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	if fixture != nil {
		fixture.UseLaunchConfig(GetConfigPath())
	}
	process := NewProcess(cfg)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Stop() })
	return process
}

func TestCheckReadyAcceptsTheConfiguredHandlerRoster(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, map[string][]testxray.User{
		"users": {{Email: readinessTestEmail, Secret: "11111111-1111-4111-8111-111111111111"}},
	})
	process := startReadinessTestProcess(t, readinessTestConfig(t, server.Port), server)
	if err := process.CheckEffectiveReady(context.Background(), 2*time.Second, process.GetConfig()); err != nil {
		t.Fatalf("configured control API was not accepted: %v", err)
	}
}

func TestCheckReadyRejectsAHandlerWithAnotherRoster(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, map[string][]testxray.User{
		"users": {{Email: "foreign@test", Secret: "11111111-1111-4111-8111-111111111111"}},
	})
	process := startReadinessTestProcess(t, readinessTestConfig(t, server.Port), server)
	err := process.CheckEffectiveReady(context.Background(), 2*time.Second, process.GetConfig())
	if !errors.Is(err, errForeignControlAPI) {
		t.Fatalf("wrong roster error = %v, want a foreign control API", err)
	}
}

func TestCheckReadyPreservesCancellation(t *testing.T) {
	process := NewProcess(&Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: 1, Protocol: "tunnel"},
		{Tag: "users", Protocol: "vless", Settings: []byte(`{"clients":[{"email":"cancel@test","id":"11111111-1111-4111-8111-111111111111"}]}`)},
	}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := process.CheckReady(ctx, time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled readiness error = %v, want context.Canceled", err)
	}
}

func TestCheckReadyRejectsForeignControlAPI(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	defer server.Stop()
	go func() { _ = server.Serve(listener) }()
	defer listener.Close()

	cfg := &Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: listener.Addr().(*net.TCPAddr).Port, Protocol: "tunnel"},
		{Tag: "users", Port: 12345, Protocol: "vless", Settings: []byte(`{"clients":[{"email":"user@test","id":"11111111-1111-4111-8111-111111111111"}]}`)},
	}}
	process := NewProcess(cfg)
	err = process.CheckEffectiveReady(context.Background(), 2*time.Second, process.GetConfig())
	if err == nil {
		t.Fatal("a foreign gRPC service satisfied Xray readiness")
	}
}

func TestReadinessTargetsCoverEveryHandlerAndCredential(t *testing.T) {
	cfg := &Config{InboundConfigs: []InboundConfig{
		{Tag: "relay", Port: 12348, Protocol: "socks", Settings: []byte(`{"auth":"password"}`)},
		{Tag: "first", Protocol: "vless", Settings: []byte(`{"clients":[{"email":"a@test","id":"11111111-1111-4111-8111-111111111111"}]}`)},
		{Tag: "second", Protocol: "trojan", Settings: []byte(`{"clients":[{"email":"b@test","password":"secret"}]}`)},
		{Tag: "api", Port: 12349, Protocol: "tunnel"},
	}}
	targets, err := readinessTargets(cfg)
	if err != nil || len(targets) != 4 || targets[0].tag != "relay" || targets[3].tag != "api" {
		t.Fatalf("unexpected readiness targets: %v", err)
	}
	if targets[1].users[readinessIdentity{email: "a@test", secret: "11111111-1111-4111-8111-111111111111"}] != 1 ||
		targets[2].users[readinessIdentity{email: "b@test", secret: "secret"}] != 1 {
		t.Fatal("readiness did not record both credentials")
	}
}

func TestCheckReadyRequiresEveryHandlerRoster(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, map[string][]testxray.User{
		"first":  {{Email: "a@test", Secret: "11111111-1111-4111-8111-111111111111"}},
		"second": {{Email: "b@test", Secret: "22222222-2222-4222-8222-222222222222"}, {Email: "extra@test"}},
	})
	cfg := &Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: server.Port, Protocol: "tunnel"},
		{Tag: "first", Port: 12345, Protocol: "vless", Settings: []byte(`{"clients":[{"email":"a@test","id":"11111111-1111-4111-8111-111111111111"}]}`)},
		{Tag: "second", Port: 12346, Protocol: "vless", Settings: []byte(`{"clients":[{"email":"b@test","id":"22222222-2222-4222-8222-222222222222"}]}`)},
	}}
	process := startReadinessTestProcess(t, cfg, server)
	if err := process.CheckEffectiveReady(context.Background(), time.Second, process.GetConfig()); !errors.Is(err, errForeignControlAPI) {
		t.Fatalf("extra roster error = %v, want a foreign control API", err)
	}
}

func TestCheckReadyRejectsRotatedCredential(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, map[string][]testxray.User{
		"users": {{Email: readinessTestEmail, Secret: "99999999-9999-4999-8999-999999999999"}},
	})
	process := startReadinessTestProcess(t, readinessTestConfig(t, server.Port), server)
	if err := process.CheckEffectiveReady(context.Background(), time.Second, process.GetConfig()); !errors.Is(err, errForeignControlAPI) {
		t.Fatalf("rotated credential error = %v, want a foreign control API", err)
	}
}

func TestCheckReadyRequiresNonUserHandlers(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, nil)
	process := startReadinessTestProcess(t, &Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: server.Port, Protocol: "tunnel"},
		{Tag: "relay", Port: 12347, Protocol: "socks", Settings: []byte(`{"auth":"noauth"}`)},
	}}, server)
	if err := process.CheckEffectiveReady(context.Background(), time.Second, process.GetConfig()); !errors.Is(err, errForeignControlAPI) {
		t.Fatalf("missing SOCKS handler: %v", err)
	}
	server.Set("relay")
	if err := process.CheckEffectiveReady(context.Background(), time.Second, process.GetConfig()); err != nil {
		t.Fatalf("registered SOCKS handler: %v", err)
	}
}

func TestCheckReadyRequiresMasqueAccount(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, nil)
	cfg := &Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: server.Port, Protocol: "tunnel"},
		{Tag: "masque", Protocol: "masque", Settings: []byte(`{"clients":[{"email":"m@x","pass":"fresh"}]}`)},
	}}
	process := startReadinessTestProcess(t, cfg, server)
	for _, password := range []string{"", "rotated", "corrupt", "fresh"} {
		user := testxray.User{Email: "m@x"}
		if password != "" {
			user.Account = serial.ToTypedMessage(&masque.Account{Password: password})
			if password == "corrupt" {
				user.Account = serial.ToTypedMessage(&masque.Account{Password: "fresh"})
				user.Account.Value = append(user.Account.Value, 0x80)
			}
		}
		server.Set("masque", user)
		err := process.CheckEffectiveReady(t.Context(), time.Second, process.GetConfig())
		if password == "fresh" && err != nil || password != "fresh" && !errors.Is(err, errForeignControlAPI) {
			t.Fatalf("unexpected MASQUE readiness: %v", err)
		}
	}
}

func TestCheckReadyRequiresEveryWireGuardDevice(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, nil)
	const first = "1111111111111111111111111111111111111111111111111111111111111111"
	const second = "2222222222222222222222222222222222222222222222222222222222222222"
	const psk = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cfg := &Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: server.Port, Protocol: "tunnel"},
		{Tag: "wg", Protocol: "wireguard", Settings: []byte(fmt.Sprintf(
			`{"peers":[{"email":"wg@x","publicKey":"%s","allowedIPs":["10.0.0.1/32"]},{"email":"wg@x","publicKey":"%s","preSharedKey":"%s","allowedIPs":["10.0.0.2/32"],"keepAlive":25}]}`, first, second, psk))},
	}}
	process := startReadinessTestProcess(t, cfg, server)
	asUser := func(key, ip, shared, keepalive string) testxray.User {
		return testxray.User{Email: "wg@x", Account: serial.ToTypedMessage(&wireguard.PeerConfig{
			PublicKey: key, AllowedIps: []string{ip}, PreSharedKey: shared, KeepAlive: keepalive,
		})}
	}
	a, b := asUser(first, "10.0.0.1/32", "", ""), asUser(second, "10.0.0.2/32", psk, "25")
	for _, roster := range [][]testxray.User{
		{a},
		{a, b, b},
		{a, asUser(first, "10.0.0.2/32", psk, "25")},
		{a, asUser(second, "10.0.0.2/32", "", "25")},
	} {
		server.Set("wg", roster...)
		if err := process.CheckEffectiveReady(t.Context(), time.Second, process.GetConfig()); !errors.Is(err, errForeignControlAPI) {
			t.Fatalf("incorrect device roster accepted: %v", err)
		}
	}
	server.Set("wg", b, a)
	if err := process.CheckEffectiveReady(t.Context(), time.Second, process.GetConfig()); err != nil {
		t.Fatalf("valid device roster rejected: %v", err)
	}
}

func TestCheckReadyRejectsForeignGenerationAndListenerDrift(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, map[string][]testxray.User{
		"users": {{Email: readinessTestEmail, Secret: "11111111-1111-4111-8111-111111111111"}},
		"relay": nil,
	})
	cfg := readinessTestConfig(t, server.Port)
	cfg.InboundConfigs = append(cfg.InboundConfigs, InboundConfig{Tag: "relay", Port: 12347, Protocol: "socks", Settings: []byte(`{"auth":"noauth"}`)})
	process := startReadinessTestProcess(t, cfg, nil)
	if err := process.CheckEffectiveReady(t.Context(), time.Second, process.GetConfig()); !errors.Is(err, errForeignControlAPI) {
		t.Fatalf("foreign generation: %v", err)
	}
	server.UseLaunchConfig(GetConfigPath())
	if err := process.CheckEffectiveReady(t.Context(), time.Second, process.GetConfig()); err != nil {
		t.Fatalf("expected ready child: %v", err)
	}
	if goruntime.GOOS == "linux" {
		err := process.CheckReady(t.Context(), 300*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "no matching live socket") {
			t.Fatalf("a live shell with metadata but no owned socket satisfied readiness: %v", err)
		}
	}

	server.Set("revoked")
	if err := process.CheckEffectiveReady(t.Context(), time.Second, process.GetConfig()); !errors.Is(err, errForeignControlAPI) {
		t.Fatalf("unexpected listener: %v", err)
	}
	server.Remove("revoked")
	server.OverrideListenerPort("relay", 12348)
	if err := process.CheckEffectiveReady(t.Context(), time.Second, process.GetConfig()); !errors.Is(err, errForeignControlAPI) {
		t.Fatalf("wrong relay port: %v", err)
	}
}
