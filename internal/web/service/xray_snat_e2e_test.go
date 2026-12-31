//go:build linux

package service

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Run under scripts/test/xray-readiness-snat.sh, which owns the network namespace.
func TestManagedXrayVerifiedStartupWithLoopbackSNAT(t *testing.T) {
	mode := os.Getenv("XUI_TEST_XRAY_LOOPBACK_SNAT")
	if mode == "" {
		t.Skip("requires the isolated loopback SNAT fixture")
	}
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Fatal("XRAY_E2E_BINARY is required for this fixture")
	}
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(bin, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}

	const apiPort = 38190
	core := xray.NewProcess(&xray.Config{
		LogConfig:       []byte(`{"loglevel":"warning"}`),
		API:             []byte(`{"tag":"api","services":["StatsService","HandlerService"]}`),
		Stats:           []byte(`{}`),
		RouterConfig:    []byte(`{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct"}]`),
		InboundConfigs: []xray.InboundConfig{
			{Listen: []byte(`"127.0.0.1"`), Port: apiPort, Tag: "api", Protocol: "dokodemo-door", Settings: []byte(`{"address":"127.0.0.1"}`)},
		},
	})
	if err := core.StartFenced(nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Stop() })
	if mode == "redirected" {
		testRedirectedXrayPeer(t, core, apiPort)
		return
	}
	start := time.Now()
	_, _, err := (&XrayService{}).verifyXrayStartup(t.Context(), core, true)
	if mode == "snat-without-net-admin" {
		if !errors.Is(err, xray.ErrSocketOwnershipUnavailable) {
			t.Fatalf("SNAT without conntrack permissions = %v, want ownership evidence unavailable", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Xray readiness after child start: %s", time.Since(start))

	// The readiness client is closed on return. Exercise a new process-bound RPC connection.
	var api xray.XrayAPI
	if err := api.InitForProcess(apiPort, core); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	start = time.Now()
	if err := api.ProbeReadOnly(ctx, true, false, "api"); err != nil {
		t.Fatalf("fresh read-only stats RPC: %v", err)
	}
	if err := api.ProbeReadOnly(ctx, false, true, "api"); err != nil {
		t.Fatalf("read-only handler RPC: %v", err)
	}
	t.Logf("process-bound API redial and probe: %s", time.Since(start))
}

func testRedirectedXrayPeer(t *testing.T, core *xray.Process, apiPort int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	foreign, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 38191})
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Close()
	deadline, _ := ctx.Deadline()
	if err := foreign.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	// This socket reaches the expected core and becomes an unrelated ESTABLISHED candidate.
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 3)}}
	var unrelated net.Conn
	for unrelated == nil {
		unrelated, err = dialer.DialContext(ctx, "tcp4", "127.0.0.1:38190")
		if err != nil {
			select {
			case <-ctx.Done():
				t.Fatalf("wait for true Xray listener: %v", err)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	defer unrelated.Close()
	var api xray.XrayAPI
	if err := api.InitForProcess(apiPort, core); err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	probeCtx, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if err := api.ProbeReadOnly(probeCtx, true, false, "api"); !errors.Is(err, xray.ErrXrayEndpointOwnership) {
		t.Fatalf("redirected API probe = %v, want rejected ownership", err)
	}
	api.Close()

	conn, err := foreign.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if n, err := conn.Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("foreign API received bytes or was not closed: read=%d, err=%v", n, err)
	}
}
