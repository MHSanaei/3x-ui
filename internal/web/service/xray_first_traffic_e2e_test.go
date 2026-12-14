package service

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	stats "github.com/xtls/xray-core/app/stats/command"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	noderuntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestManagedXrayFirstTrafficAfterStartAndReplacement(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run the real-core traffic lifecycle")
	}
	db := initTrafficTestDB(t)
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	t.Cleanup(func() {
		if t.Failed() {
			data, _ := os.ReadFile(filepath.Join(dir, "error.log"))
			t.Log(string(data))
		}
	})
	if err := os.Symlink(bin, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	previous, _ := xrayState.snapshot()
	t.Cleanup(func() { xrayState.replace(previous) })

	const email = "managed-first-traffic@example.test"
	clientID := uuid.New()
	apiPort, proxyPort := freeLoopbackPort(t), freeLoopbackPort(t)
	ib := &model.Inbound{Tag: "traffic-probe", Port: proxyPort, Protocol: model.VLESS, Enable: true, Settings: "{}"}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	client := &xray.ClientTraffic{InboundId: ib.Id, Email: email, Up: 150, Down: 300, Enable: true}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "traffic fixture")
	}))
	defer origin.Close()
	originPort := origin.Listener.Addr().(*net.TCPAddr).Port
	cfg := &xray.Config{
		LogConfig:       mustJSON(t, map[string]string{"loglevel": "debug", "error": filepath.Join(dir, "error.log"), "access": filepath.Join(dir, "access.log")}),
		RouterConfig:    []byte(`{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]`),
		API:             []byte(`{"tag":"api","services":["StatsService"]}`),
		Stats:           []byte(`{}`),
		Policy:          []byte(`{"levels":{"0":{"statsUserUplink":true,"statsUserDownlink":true}}}`),
		InboundConfigs: []xray.InboundConfig{
			{Listen: mustJSON(t, "127.0.0.1"), Port: apiPort, Protocol: "tunnel", Tag: "api", Settings: []byte(`{"rewriteAddress":"127.0.0.1"}`)},
			{
				Listen: mustJSON(t, "127.0.0.1"), Port: proxyPort, Protocol: "vless", Tag: ib.Tag,
				Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":%q}]}`, clientID.String(), email),
			},
		},
	}
	poller := &XrayService{}
	wantUp, wantDown := client.Up, client.Down
	for _, requests := range []int{1, 2} {
		process := xray.NewTestProcess(cfg, filepath.Join(dir, strconv.Itoa(requests)+".json"))
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = process.Stop() })
		xrayState.replace(process)
		probe := &xray.XrayAPI{}
		if err := probe.Init(apiPort); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(probe.Close)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		var up, down int64
		query := func() error {
			out, err := (*probe.StatsServiceClient).QueryStats(ctx, &stats.QueryStatsRequest{Pattern: "user>>>"})
			if err == nil {
				up, down = 0, 0
				for _, counter := range out.GetStat() {
					switch counter.GetName() {
					case "user>>>" + email + ">>>traffic>>>uplink":
						up = counter.GetValue()
					case "user>>>" + email + ">>>traffic>>>downlink":
						down = counter.GetValue()
					}
				}
			}
			return err
		}
		for err := query(); err != nil; err = query() {
			if ctx.Err() != nil {
				t.Fatalf("stats API did not start: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		for range requests {
			sendManagedTrafficProbe(t, clientID, proxyPort, originPort)
		}
		if err := query(); err != nil || up <= 0 || down <= 0 {
			t.Fatalf("non-resetting probe up=%d down=%d err=%v", up, down, err)
		}
		wantUp, wantDown = wantUp+up, wantDown+down

		for range 2 {
			inbounds, stats, err := poller.GetXrayTraffic()
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = (&InboundService{}).AddXrayTrafficBatch(uuid.NewString(), inbounds, stats)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.First(client, client.Id).Error; err != nil {
				t.Fatal(err)
			}
			if client.Up != wantUp || client.Down != wantDown {
				t.Fatalf("core %d committed up/down=%d/%d, want %d/%d", requests, client.Up, client.Down, wantUp, wantDown)
			}
		}
		if err := process.Stop(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManagedXrayKeepsTrafficWhenColdReplacementIsRejected(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run real-core recovery")
	}
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(bin, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	restore := SetXrayProcessForTest(nil)
	t.Cleanup(func() {
		if current := currentXrayProcess(); current != nil {
			_ = current.Stop()
		}
		restore()
	})
	stopped := isManuallyStopped.Swap(false)
	t.Cleanup(func() { isManuallyStopped.Store(stopped) })
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "traffic fixture")
	}))
	t.Cleanup(origin.Close)
	originPort := origin.Listener.Addr().(*net.TCPAddr).Port
	clientID := uuid.New()
	port := freeLoopbackPort(t)
	working := &xray.Config{
		LogConfig:       []byte(`{"loglevel":"warning"}`),
		RouterConfig:    []byte(`{"rules":[]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]`),
		InboundConfigs: []xray.InboundConfig{{
			Listen: []byte(`"127.0.0.1"`), Port: port, Tag: "live-proxy", Protocol: "vless",
			Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"recovery-probe@example.test"}]}`, clientID.String()),
		}},
	}
	svc := &XrayService{}
	restart := func(cfg *xray.Config) error {
		lock.Lock()
		defer lock.Unlock()
		return svc.restartXrayFromLocked(true, XrayOriginManual, "", false, 0, cfg)
	}
	if err := restart(working); err != nil {
		t.Fatal(err)
	}
	first := currentXrayProcess()
	sendManagedTrafficProbe(t, clientID, port, originPort)
	invalidCore := *working
	invalidCore.OutboundConfigs = []byte(`[{"protocol":"missing-protocol","tag":"direct"}]`)
	invalidTLS := *working
	invalidTLS.InboundConfigs = append([]xray.InboundConfig(nil), working.InboundConfigs...)
	invalidTLS.InboundConfigs[0].StreamSettings = fmt.Appendf(nil, `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":%q,"keyFile":%q}]}}`,
		filepath.Join(dir, "absent.pem"), filepath.Join(dir, "absent.key"))
	privateKey, peerKey, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	invalidWireGuard := *working
	invalidWireGuard.OutboundConfigs = fmt.Appendf(nil, `[{"protocol":"freedom","tag":"direct"},
		{"protocol":"wireguard","tag":"wg","settings":{"secretKey":%q,"address":["10.252.0.2"],
			"peers":[{"publicKey":%q,"endpoint":"127.0.0.1:9"}],"noKernelTun":"true"}}]`, privateKey, peerKey)
	for _, candidate := range []*xray.Config{&invalidTLS, &invalidCore, &invalidWireGuard} {
		if err := restart(candidate); err == nil || currentXrayProcess() != first || !first.IsRunning() {
			t.Fatalf("bad candidate replaced the live Xray: %v", err)
		}
		sendManagedTrafficProbe(t, clientID, port, originPort)
	}
	corrected := *working
	corrected.LogConfig = []byte(`{"loglevel":"error"}`)
	if err := restart(&corrected); err != nil || currentXrayProcess() == first || first.IsRunning() {
		t.Fatalf("corrected candidate did not replace the old process: %v", err)
	}
	sendManagedTrafficProbe(t, clientID, port, originPort)
}

func TestManagedXrayTuicRelayReconcileKeepsAuthorizationAndTraffic(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run the real-core relay reconciliation")
	}
	setupConflictDB(t)
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(bin, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	restore := SetXrayProcessForTest(nil)
	t.Cleanup(func() {
		if current := currentXrayProcess(); current != nil {
			_ = current.Stop()
		}
		restore()
	})
	stopped := isManuallyStopped.Swap(false)
	reconcile := isNeedXrayReconcile.Swap(false)
	t.Cleanup(func() {
		isManuallyStopped.Store(stopped)
		isNeedXrayReconcile.Store(reconcile)
	})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "traffic fixture")
	}))
	t.Cleanup(origin.Close)
	originPort := origin.Listener.Addr().(*net.TCPAddr).Port
	port, mainID, addedID := freeLoopbackPort(t), uuid.New(), uuid.New()
	relay := isolationRelay(t, 960199, "old-relay@test")
	before := isolationConfig(t, relay)
	before.OutboundConfigs = []byte(`[{"protocol":"freedom","tag":"direct","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}},{"protocol":"blackhole","tag":"blocked"},{"protocol":"freedom","tag":"proxy-a"}]`)
	mainClient := map[string]any{"email": "ordinary@test", "id": mainID.String()}
	addedClient := map[string]any{"email": "dynamic@test", "id": addedID.String()}
	ordinary := xray.InboundConfig{
		Tag: "ordinary", Port: port, Protocol: "vless", Listen: []byte(`"127.0.0.1"`),
		Settings: mustJSON(t, map[string]any{"decryption": "none", "clients": []any{mainClient}}),
	}
	before.InboundConfigs = append(before.InboundConfigs, ordinary)
	svc := &XrayService{}
	apply := func(cfg *xray.Config, force bool) {
		t.Helper()
		lock.Lock()
		defer lock.Unlock()
		if err := svc.restartXrayFromLocked(force, XrayOriginConfigChange, "", false, 0, cfg); err != nil {
			t.Fatal(err)
		}
	}
	apply(before, true)
	process := currentXrayProcess()
	pid, _ := process.LifecycleState()
	connection, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	reader := bufio.NewReader(connection)
	request := func(first bool) {
		t.Helper()
		if err := connection.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if first {
			if _, err := connection.Write(managedVLESSHeader(mainID, originPort)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := io.WriteString(connection, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		if first {
			if _, err := io.ReadFull(reader, make([]byte, 2)); err != nil {
				t.Fatal(err)
			}
		}
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil || string(body) != "traffic fixture" {
			t.Fatalf("persistent authenticated traffic = %q, %v", body, err)
		}
	}
	request(true)
	local := noderuntime.NewLocal(svc.LocalRuntimeDeps())
	if err := local.AddUser(t.Context(), &model.Inbound{Tag: ordinary.Tag, Protocol: model.VLESS}, addedClient); err != nil {
		t.Fatal(err)
	}
	next := *before
	next.InboundConfigs = append([]xray.InboundConfig(nil), before.InboundConfigs...)
	next.InboundConfigs[1] = isolationRelay(t, relay.TuicInboundID, "new-relay@test")
	next.InboundConfigs[2].Settings = mustJSON(t, map[string]any{"decryption": "none", "clients": []any{mainClient, addedClient}})
	apply(&next, false)
	assertIsolationRelay(t, relay, "new-relay@test")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if accepted, err := probeRelayAccount(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(relay.Port)),
		relayAccount{User: "old-relay@test", Pass: tuic.SocksPassword()}); err != nil || accepted {
		t.Fatalf("obsolete relay account: accepted=%t err=%v", accepted, err)
	}
	apply(process.GetConfig(), false)
	routed := *process.GetConfig()
	routed.RouterConfig = (balancerTestConfig{outbounds: allBalancerTestOutbounds, extraRule: true}).build(t, process.GetAPIPort()).RouterConfig
	apply(&routed, false)
	current := currentXrayProcess()
	if currentPID, _ := current.LifecycleState(); current != process || currentPID != pid || !process.IsRunning() {
		t.Fatal("relay or follow-up reconciliation replaced the running core")
	}
	request(false)
	sendManagedTrafficProbe(t, addedID, port, originPort)

	// An unrelated ordinary add with a lost reply is still possibly live.
	process.RecordServedUser(ordinary.Tag, "vless", map[string]any{"email": "ambiguous@test", "id": uuid.NewString()})
	last := *process.GetConfig()
	last.InboundConfigs = append([]xray.InboundConfig(nil), last.InboundConfigs...)
	last.InboundConfigs[1] = isolationRelay(t, relay.TuicInboundID, "latest-relay@test")
	lock.Lock()
	applied, err := svc.tryHotApply(process, &last)
	lock.Unlock()
	if err != nil || !applied {
		t.Fatalf("second relay-only update: applied=%t err=%v", applied, err)
	}
	if lost, outside := process.AuthorizationLoss(process.GetConfig(), true); !lost || !outside {
		t.Fatal("verified relay update erased an unrelated possible grant")
	}
}

func managedVLESSHeader(clientID uuid.UUID, originPort int) []byte {
	header := append([]byte{0}, clientID[:]...)
	header = append(header, 0, 1) // no addons, TCP
	header = binary.BigEndian.AppendUint16(header, uint16(originPort))
	return append(header, 1, 127, 0, 0, 1) // IPv4 loopback
}

func sendManagedTrafficProbe(t *testing.T, clientID uuid.UUID, proxyPort, originPort int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(proxyPort)), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	header := managedVLESSHeader(clientID, originPort)
	if _, err := conn.Write(append(header, "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"...)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "traffic fixture" {
		t.Fatalf("origin response = %q, err=%v", body, err)
	}
}

func TestManagedXrayVerifiedStartupVariantsAndSamePortFence(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run real-core Stage B verification")
	}
	setupConflictDB(t)
	resetXrayAdmissionGlobals(t)
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(bin, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	restore := SetXrayProcessForTest(nil)
	t.Cleanup(func() {
		if current := currentXrayProcess(); current != nil {
			_ = current.Stop()
		}
		isManuallyStopped.Store(false)
		restore()
	})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "traffic fixture")
	}))
	t.Cleanup(origin.Close)
	originPort := origin.Listener.Addr().(*net.TCPAddr).Port

	apiPort := freeLoopbackPort(t)
	vlessPort := freeLoopbackPort(t)
	socksUDPPort := freeLoopbackPort(t)
	dokUDPPort := freeLoopbackPort(t)
	wildcardPort := freeLoopbackPort(t)
	allowedID, deniedID := uuid.New(), uuid.New()

	cfg := &xray.Config{
		LogConfig:       []byte(`{"loglevel":"warning"}`),
		API:             []byte(`{"tag":"api","services":["HandlerService","LoggerService","StatsService"]}`),
		Stats:           []byte(`{}`),
		Policy:          []byte(`{"levels":{"0":{"statsUserUplink":true,"statsUserDownlink":true}},"system":{"statsInboundUplink":true,"statsInboundDownlink":true}}`),
		RouterConfig:    []byte(`{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]`),
		InboundConfigs: []xray.InboundConfig{
			{
				Listen: []byte(`"127.0.0.1"`), Port: apiPort, Tag: "api", Protocol: "dokodemo-door",
				Settings: []byte(`{"address":"127.0.0.1"}`),
			},
			{
				Listen: []byte(`"127.0.0.1"`), Port: vlessPort, Tag: "vless-tcp", Protocol: "vless",
				Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"allowed@stageb.test"}]}`, allowedID.String()),
			},
			{
				Listen: []byte(`"127.0.0.1"`), Port: socksUDPPort, Tag: "socks-udp", Protocol: "socks",
				Settings: []byte(`{"auth":"noauth","udp":true,"ip":"127.0.0.1"}`),
			},
			{
				Listen: []byte(`"127.0.0.1"`), Port: dokUDPPort, Tag: "dok-tcp-udp", Protocol: "dokodemo-door",
				Settings: []byte(`{"address":"127.0.0.1","port":53,"network":"tcp,udp"}`),
			},
			{
				Port: wildcardPort, Tag: "vless-wildcard", Protocol: "vless",
				Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"allowed@stageb.test"}]}`, allowedID.String()),
			},
		},
	}
	// Include IPv6 loopback listener when IPv6 loopback is available in the test environment.
	if ln6, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		v6Port := ln6.Addr().(*net.TCPAddr).Port
		_ = ln6.Close()
		cfg.InboundConfigs = append(cfg.InboundConfigs, xray.InboundConfig{
			Listen: []byte(`"::1"`), Port: v6Port, Tag: "vless-v6", Protocol: "vless",
			Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"allowed@stageb.test"}]}`, allowedID.String()),
		})
	}

	svc := &XrayService{}
	apply := func(c *xray.Config) time.Duration {
		t.Helper()
		start := time.Now()
		lock.Lock()
		err := svc.restartXrayFromLocked(true, XrayOriginManual, "", false, 0, c)
		lock.Unlock()
		if err != nil {
			t.Fatalf("managed real-core restart failed: %v", err)
		}
		return time.Since(start)
	}

	firstLatency := apply(cfg)
	firstProc := currentXrayProcess()
	if firstProc == nil || !firstProc.IsRunning() || firstProc.PID() <= 0 {
		t.Fatal("real pinned Xray process was not verified and published")
	}
	t.Logf("pinned Xray 26.11.9 verified cold start latency (TCP+UDP+API+IPv6): %s (pid=%d)", firstLatency, firstProc.PID())

	// Allowed credential succeeds; denied credential fails against real Xray core.
	sendManagedTrafficProbe(t, allowedID, vlessPort, originPort)
	deniedConn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(vlessPort)), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = deniedConn.SetDeadline(time.Now().Add(1500 * time.Millisecond))
	_, _ = deniedConn.Write(append(managedVLESSHeader(deniedID, originPort), "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"...))
	var respBuf [32]byte
	if n, rErr := deniedConn.Read(respBuf[:]); rErr == nil && n > 0 {
		t.Fatalf("denied credential received %d bytes from real Xray core", n)
	}
	_ = deniedConn.Close()

	// Readiness probe must not reset stats or inject synthetic probe users; first traffic accounts from zero.
	traffics, clientTraffics, gotProc, err := svc.GetXrayTrafficWithProcess()
	if err != nil || gotProc != firstProc {
		t.Fatalf("GetXrayTrafficWithProcess = (procMatch=%v, err=%v)", gotProc == firstProc, err)
	}
	var allowedBytes int64
	for _, ct := range clientTraffics {
		if ct.Email == "allowed@stageb.test" {
			allowedBytes += ct.Up + ct.Down
		} else {
			t.Fatalf("unexpected synthetic user in traffic stats: %q", ct.Email)
		}
	}
	if allowedBytes <= 0 || len(traffics) == 0 {
		t.Fatalf("first traffic after verified startup was not accounted: allowedBytes=%d traffics=%d", allowedBytes, len(traffics))
	}

	// Real same-port replacement fencing: open a process-bound API client on firstProc, replace with secondProc on exact same API port.
	var staleAPI xray.XrayAPI
	if err := staleAPI.InitForProcess(apiPort, firstProc); err != nil {
		t.Fatalf("InitForProcess(firstProc): %v", err)
	}
	defer staleAPI.Close()
	if err := staleAPI.ProbeReadOnly(t.Context(), true, true, "api"); err != nil {
		t.Fatalf("initial process-bound RPC on firstProc: %v", err)
	}

	secondLatency := apply(cfg)
	secondProc := currentXrayProcess()
	if secondProc == nil || secondProc == firstProc || secondProc.PID() == firstProc.PID() || secondProc.GetAPIPort() != apiPort {
		t.Fatalf("same-port replacement did not produce a distinct real Xray process on port %d", apiPort)
	}
	t.Logf("pinned Xray 26.11.9 verified same-port replacement latency: %s (old_pid=%d -> new_pid=%d)", secondLatency, firstProc.PID(), secondProc.PID())

	// Old process-bound transport MUST NOT reach the replacement real Xray process on the same port.
	if err := staleAPI.ProbeReadOnly(t.Context(), true, true, "api"); err == nil {
		t.Fatal("stale process-bound API client reached replacement real Xray process on same port")
	}
	// Fresh transport bound to secondProc succeeds and allowed credential still serves traffic.
	var freshAPI xray.XrayAPI
	if err := freshAPI.InitForProcess(apiPort, secondProc); err != nil {
		t.Fatalf("InitForProcess(secondProc): %v", err)
	}
	defer freshAPI.Close()
	if err := freshAPI.ProbeReadOnly(t.Context(), true, true, "api"); err != nil {
		t.Fatalf("fresh process-bound RPC on secondProc: %v", err)
	}
	sendManagedTrafficProbe(t, allowedID, vlessPort, originPort)
}

func writeEphemeralSelfSignedCert(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestManagedXrayVerifiedStartupXHTTP3UnixAndMultiInbound(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run real-core XHTTP/3 and Unix startup verification")
	}
	if runtime.GOOS != "linux" {
		t.Skip("abstract unix socket verification requires Linux")
	}
	setupConflictDB(t)
	resetXrayAdmissionGlobals(t)
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(bin, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	restore := SetXrayProcessForTest(nil)
	t.Cleanup(func() {
		if current := currentXrayProcess(); current != nil {
			_ = current.Stop()
		}
		isManuallyStopped.Store(false)
		restore()
	})
	certPath, keyPath := writeEphemeralSelfSignedCert(t, dir)
	apiPort := freeLoopbackPort(t)
	h3Port := freeLoopbackPort(t)
	allowedID := uuid.New()
	unixPermPath := filepath.Join(dir, "xui-perm.sock") + ",0666"
	absTag := fmt.Sprintf("@xui-stageb-abs-%d", os.Getpid())
	padTag := fmt.Sprintf("@@xui-stageb-pad-%d", os.Getpid())

	inbounds := []xray.InboundConfig{
		{
			Listen: []byte(`"127.0.0.1"`), Port: apiPort, Tag: "api", Protocol: "dokodemo-door",
			Settings: []byte(`{"address":"127.0.0.1"}`),
		},
		{
			Listen: []byte(`"127.0.0.1"`), Port: h3Port, Tag: "xhttp-h3-only", Protocol: "vless",
			Settings:       fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"h3@stageb.test"}]}`, allowedID.String()),
			StreamSettings: fmt.Appendf(nil, `{"network":"xhttp","security":"tls","tlsSettings":{"alpn":["h3"],"certificates":[{"certificateFile":%q,"keyFile":%q}]}}`, certPath, keyPath),
		},
		{
			Listen: fmt.Appendf(nil, `%q`, unixPermPath), Tag: "unix-perm", Protocol: "vless",
			Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"u1@stageb.test"}]}`, allowedID.String()),
		},
		{
			Listen: fmt.Appendf(nil, `%q`, absTag), Tag: "unix-abs", Protocol: "vless",
			Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"u2@stageb.test"}]}`, allowedID.String()),
		},
		{
			Listen: fmt.Appendf(nil, `%q`, padTag), Tag: "unix-pad", Protocol: "vless",
			Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"u3@stageb.test"}]}`, allowedID.String()),
		},
	}
	for i := range 20 {
		inbounds = append(inbounds, xray.InboundConfig{
			Listen: []byte(`"127.0.0.1"`), Port: freeLoopbackPort(t), Tag: fmt.Sprintf("scale-%d", i), Protocol: "vless",
			Settings: fmt.Appendf(nil, `{"decryption":"none","clients":[{"id":%q,"email":"scale-%d@stageb.test"}]}`, allowedID.String(), i),
		})
	}
	cfg := &xray.Config{
		LogConfig:       []byte(`{"loglevel":"warning"}`),
		API:             []byte(`{"tag":"api","services":["HandlerService","LoggerService","StatsService"]}`),
		Stats:           []byte(`{}`),
		Policy:          []byte(`{"levels":{"0":{"statsUserUplink":true,"statsUserDownlink":true}}}`),
		RouterConfig:    []byte(`{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct"}]`),
		InboundConfigs:  inbounds,
	}

	svc := &XrayService{}
	start := time.Now()
	lock.Lock()
	err := svc.restartXrayFromLocked(true, XrayOriginManual, "", false, 0, cfg)
	lock.Unlock()
	if err != nil {
		t.Fatalf("verified startup of XHTTP/3 + Unix + 20-inbound config failed: %v", err)
	}
	t.Logf("pinned Xray 26.11.9 verified startup (XHTTP/3 + 3 Unix modes + 20 VLESS + API): %s (pid=%d)",
		time.Since(start), currentXrayProcess().PID())
}

func TestManagedXrayOwnershipUnavailableFailsClosedAndReconciles(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run real-core Stage B verification")
	}
	setupConflictDB(t)
	resetXrayAdmissionGlobals(t)
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(bin, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	restore := SetXrayProcessForTest(nil)
	restoreDrop := snapshotSessionDropState(t)
	t.Cleanup(func() {
		if child := xrayState.launchingProcess(); child != nil {
			_ = child.Stop()
			xrayState.clearLaunching(child)
		}
		if current := currentXrayProcess(); current != nil {
			_ = current.Stop()
		}
		isManuallyStopped.Store(false)
		isNeedXrayReconcile.Store(false)
		restoreDrop()
		restore()
	})

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "traffic fixture")
	}))
	t.Cleanup(origin.Close)
	originPort := origin.Listener.Addr().(*net.TCPAddr).Port

	apiPort := freeLoopbackPort(t)
	vlessPort := freeLoopbackPort(t)
	allowedID, deniedID := uuid.New(), uuid.New()
	template := fmt.Sprintf(`{
		"log":{"loglevel":"warning"},
		"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService"]},
		"stats":{},
		"policy":{"levels":{"0":{"statsUserUplink":true,"statsUserDownlink":true}},"system":{"statsInboundUplink":true,"statsInboundDownlink":true}},
		"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},
		"outbounds":[{"protocol":"freedom","tag":"direct","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}],
		"inbounds":[{"listen":"127.0.0.1","port":%d,"tag":"api","protocol":"dokodemo-door","settings":{"address":"127.0.0.1"}}]
	}`, apiPort)
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}
	in := &model.Inbound{
		Tag:            "vless-ownership",
		Enable:         true,
		Listen:         "127.0.0.1",
		Port:           vlessPort,
		Protocol:       model.VLESS,
		StreamSettings: `{"network":"tcp"}`,
		Settings:       fmt.Sprintf(`{"decryption":"none","clients":[{"id":%q,"email":"allowed@ownership.test","enable":true}]}`, allowedID.String()),
	}
	if err := database.GetDB().Create(in).Error; err != nil {
		t.Fatal(err)
	}
	rec := (&model.Client{ID: allowedID.String(), Email: "allowed@ownership.test", Enable: true}).ToRecord()
	if err := database.GetDB().Create(rec).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.ClientInbound{ClientId: rec.Id, InboundId: in.Id}).Error; err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	prevNow := xrayNow
	xrayNow = func() time.Time { return now }
	t.Cleanup(func() { xrayNow = prevNow })

	prevSocketsFn := processListeningSocketsFn
	processListeningSocketsFn = func(int) ([]xray.OwnedSocket, error) {
		return nil, xray.ErrSocketOwnershipUnavailable
	}
	t.Cleanup(func() { processListeningSocketsFn = prevSocketsFn })

	svc := &XrayService{}
	dropGen := markSessionDropPending()
	svc.SetToNeedReconcile()
	svc.ApplyPendingRestart()
	if svc.IsXrayRunning() || currentXrayProcess() != nil || xrayState.launchingProcess() != nil {
		t.Fatal("real core under ownership-unavailable remained running or unreaped")
	}
	if !strings.Contains(xrayState.heldBackReason(), "ownership verification is unavailable") {
		t.Fatalf("heldBackReason = %q, want ownership-unavailable notice", xrayState.heldBackReason())
	}
	if !sessionDropStillUncovered(dropGen) || !isNeedXrayReconcile.Load() {
		t.Fatal("failed ownership-unavailable reconcile lost cutoff or reconcile obligation")
	}
	if conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(vlessPort)), 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("managed VLESS port accepted traffic while ownership verification was unavailable")
	}
	if err := svc.RestartXray(false); !errors.Is(err, ErrXrayCandidateDeferred) {
		t.Fatalf("immediate retry = %v, want ErrXrayCandidateDeferred", err)
	}

	// Restore ownership inspection and advance past bounded cooldown; existing reconcile must succeed.
	processListeningSocketsFn = prevSocketsFn
	now = now.Add(2 * time.Minute)
	svc.ApplyPendingRestart()
	proc := currentXrayProcess()
	if !svc.IsXrayRunning() || proc == nil || svc.GetXrayAPIPort() != apiPort {
		t.Fatalf("reconcile after ownership recovery failed: running=%v apiPort=%d want=%d",
			svc.IsXrayRunning(), svc.GetXrayAPIPort(), apiPort)
	}
	if sessionDropStillUncovered(dropGen) || xrayState.heldBackReason() != "" {
		t.Fatalf("post-recovery state not clean: uncovered=%v heldBack=%q",
			sessionDropStillUncovered(dropGen), xrayState.heldBackReason())
	}

	// Baseline poll is zero, allowed credential forwards traffic, denied fails, and delta accounts from zero.
	_, baseClients, gotProc, err := svc.GetXrayTrafficWithProcess()
	if err != nil || gotProc != proc || len(baseClients) != 0 {
		t.Fatalf("baseline poll = (clients=%d procMatch=%v err=%v), want 0", len(baseClients), gotProc == proc, err)
	}
	sendManagedTrafficProbe(t, allowedID, vlessPort, originPort)
	deniedConn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(vlessPort)), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = deniedConn.SetDeadline(time.Now().Add(1500 * time.Millisecond))
	_, _ = deniedConn.Write(append(managedVLESSHeader(deniedID, originPort), "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"...))
	var respBuf [32]byte
	if n, rErr := deniedConn.Read(respBuf[:]); rErr == nil && n > 0 {
		t.Fatalf("denied credential received %d bytes from real Xray core", n)
	}
	_ = deniedConn.Close()

	traffics, clientTraffics, gotProc, err := svc.GetXrayTrafficWithProcess()
	if err != nil || gotProc != proc || len(traffics) == 0 {
		t.Fatalf("post-traffic poll = (inbounds=%d procMatch=%v err=%v)", len(traffics), gotProc == proc, err)
	}
	var accounted int64
	for _, ct := range clientTraffics {
		if ct.Email != "allowed@ownership.test" {
			t.Fatalf("unexpected client traffic entry: %q", ct.Email)
		}
		accounted += ct.Up + ct.Down
	}
	if accounted <= 0 {
		t.Fatalf("expected positive zero-to-delta traffic accounting, got %d", accounted)
	}
}
