package xray

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"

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

func startReadinessTestProcess(t *testing.T, cfg *Config) *Process {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", bin)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(filepath.Join(bin, GetBinaryName()), []byte(testxray.CoreScript("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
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
	process := startReadinessTestProcess(t, readinessTestConfig(t, server.Port))
	if err := process.CheckReady(context.Background(), 2*time.Second); err != nil {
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
	process := startReadinessTestProcess(t, readinessTestConfig(t, server.Port))
	err := process.CheckReady(context.Background(), 2*time.Second)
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
	err = process.CheckReady(context.Background(), 2*time.Second)
	if err == nil {
		t.Fatal("a foreign gRPC service satisfied Xray readiness")
	}
}

func TestReadinessTargetsCoverEveryHandlerAndCredential(t *testing.T) {
	cfg := &Config{InboundConfigs: []InboundConfig{
		{Tag: "relay", Protocol: "socks", Settings: []byte(`{"auth":"password"}`)},
		{Tag: "first", Protocol: "vless", Settings: []byte(`{"clients":[{"email":"a@test","id":"11111111-1111-4111-8111-111111111111"}]}`)},
		{Tag: "second", Protocol: "trojan", Settings: []byte(`{"clients":[{"email":"b@test","password":"secret"}]}`)},
		{Tag: "api", Protocol: "tunnel"},
	}}
	targets := readinessTargets(cfg)
	if len(targets) != 2 || targets[0].tag != "first" || targets[1].tag != "second" {
		t.Fatalf("readiness targets = %+v", targets)
	}
	if targets[0].users["a@test"] != "11111111-1111-4111-8111-111111111111" || targets[1].users["b@test"] != "secret" {
		t.Fatalf("readiness credentials = %+v", targets)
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
	process := startReadinessTestProcess(t, cfg)
	if err := process.CheckReady(context.Background(), time.Second); !errors.Is(err, errForeignControlAPI) {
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
	process := startReadinessTestProcess(t, readinessTestConfig(t, server.Port))
	if err := process.CheckReady(context.Background(), time.Second); !errors.Is(err, errForeignControlAPI) {
		t.Fatalf("rotated credential error = %v, want a foreign control API", err)
	}
}

func TestCheckReadyUsesGeneralControlAPIForNoUserHandlers(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	server := testxray.StartHandlerAPI(t, 0, nil)
	process := startReadinessTestProcess(t, &Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: server.Port, Protocol: "tunnel"},
		{Tag: "relay", Port: 12347, Protocol: "socks", Settings: []byte(`{"auth":"noauth"}`)},
	}})
	if err := process.CheckReady(context.Background(), time.Second); err != nil {
		t.Fatalf("general control API probe failed: %v", err)
	}
}
