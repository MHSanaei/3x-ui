package openvpn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	statsapi "github.com/xtls/xray-core/app/stats/command"
	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/proxy/socks"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/proxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// TestOpenVPNRealPeer is run by the isolated fixture documented in docs.
func TestOpenVPNRealPeer(t *testing.T) {
	path := os.Getenv("XUI_OPENVPN_E2E_PROFILE")
	if path == "" {
		t.Skip("requires isolated OpenVPN peer fixture")
	}
	binary := os.Getenv("XRAY_E2E_BINARY")
	if binary == "" {
		t.Fatal("XRAY_E2E_BINARY is required for peer acceptance")
	}
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "1")
	tcp, err := net.Listen("tcp4", "10.71.96.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", "10.71.96.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	dns, err := net.ListenPacket("udp4", "10.71.96.1:1053")
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	observed := make(chan string, 32)
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				observed <- conn.RemoteAddr().(*net.TCPAddr).IP.String()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	go func() {
		var packet [2048]byte
		for {
			n, from, err := udp.ReadFrom(packet[:])
			if err != nil {
				return
			}
			observed <- from.(*net.UDPAddr).IP.String()
			_, _ = udp.WriteTo(packet[:n], from)
		}
	}()
	go func() {
		var data [512]byte
		discardFirst := true
		for {
			n, from, err := dns.ReadFrom(data[:])
			if err != nil {
				return
			}
			var packet dnsmessage.Message
			if packet.Unpack(data[:n]) != nil || len(packet.Questions) != 1 {
				continue
			}
			if discardFirst {
				discardFirst = false
				continue
			}
			question := packet.Questions[0]
			packet.Response = true
			if question.Type == dnsmessage.TypeA && question.Name.String() == "echo.openvpn.test." {
				packet.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 1},
					Body:   &dnsmessage.AResource{A: [4]byte{10, 71, 96, 1}},
				}}
			}
			if reply, err := packet.Pack(); err == nil {
				_, _ = dns.WriteTo(reply, from)
			}
		}
	}()

	var manager Manager
	t.Cleanup(manager.Close)
	entry := configuredOutbound{Tag: "test-vpn", Protocol: Protocol, Settings: Settings{Profile: string(text)}}
	failed := configuredOutbound{Tag: "failed-vpn", Protocol: Protocol, Settings: Settings{
		Profile: strings.Replace(string(text), "127.0.0.1 11946", "127.0.0.1 11947", 1) + "connect-retry-max 1\n",
	}}
	raw, _ := json.Marshal([]configuredOutbound{entry, failed})
	outbounds, plan, err := manager.Transform(raw)
	if err != nil {
		t.Fatal(err)
	}
	manager.Apply(plan)
	waitForPeer := func() {
		t.Helper()
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) {
			if manager.Statuses()[entry.Tag].State == "connected" {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("authenticated generation did not become ready: %+v", manager.Statuses()[entry.Tag])
	}
	waitForPeer()
	probeCtx, cancelProbe := context.WithTimeout(t.Context(), 6*time.Second)
	probe, probeErr := manager.live[entry.Tag].runtime.adapter.dialHost(probeCtx, "tcp", "echo.openvpn.test", uint16(tcp.Addr().(*net.TCPAddr).Port))
	cancelProbe()
	if probeErr != nil {
		t.Fatalf("authenticated Runtime direct DNS and TCP dial failed: %v", probeErr)
	}
	_ = probe.Close()
	select {
	case <-observed:
	case <-time.After(2 * time.Second):
		t.Fatal("peer did not observe authenticated direct TCP dial")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	address := listener.Addr().String()
	_ = listener.Close()
	statsListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	statsAddress := statsListener.Addr().String()
	_ = statsListener.Close()
	config := fmt.Sprintf(`{
		"log":{"loglevel":"info"},
		"inbounds":[{"tag":"fixture-in","listen":"127.0.0.1","port":%d,"protocol":"socks","settings":{"udp":true}}],
		"outbounds":%s,
		"routing":{"rules":[{"inboundTag":["fixture-in"],"balancerTag":"fixture-balancer"}],
			"balancers":[{"tag":"fixture-balancer","selector":["test-vpn"]}]},
		"stats":{},"policy":{"system":{"statsOutboundUplink":true,"statsOutboundDownlink":true}},
		"api":{"tag":"fixture-api","listen":%q,"services":["StatsService"]}
	}`, port, outbounds, statsAddress)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	core := exec.CommandContext(ctx, binary, "run", "-c", "stdin:")
	core.Stdin = strings.NewReader(config)
	logPath := filepath.Join(t.TempDir(), "xray.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	core.Stdout, core.Stderr = log, log
	if err := core.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = core.Wait()
		if t.Failed() {
			output, _ := os.ReadFile(logPath)
			lines := strings.Split(string(output), "\n")
			t.Log(strings.Join(lines[max(0, len(lines)-18):], "\n"))
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp4", address, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stock Xray did not bind the test inbound")
		}
		time.Sleep(25 * time.Millisecond)
	}
	socksClient, err := proxy.SOCKS5("tcp", address, nil, &net.Dialer{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	assertTunnelSource := func() {
		t.Helper()
		select {
		case addr := <-observed:
			if !strings.HasPrefix(addr, "10.71.96.") || addr == "10.71.96.1" {
				t.Fatal("peer did not observe a tunnel client address")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("peer did not observe traffic")
		}
	}
	exchange := func(payload []byte, repeats int) error {
		conn, err := socksClient.(proxy.ContextDialer).DialContext(ctx, "tcp",
			fmt.Sprintf("echo.openvpn.test:%d", tcp.Addr().(*net.TCPAddr).Port))
		if err != nil {
			return err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Minute))
		response := make([]byte, len(payload))
		for iteration := range repeats {
			if _, err := conn.Write(payload); err != nil {
				return err
			}
			if _, err := io.ReadFull(conn, response); err != nil || !bytes.Equal(response, payload) {
				return fmt.Errorf("TCP echo through authenticated tunnel failed after %d exchanges: %w", iteration, err)
			}
		}
		return nil
	}
	tcpExchange := func(payload []byte, repeats int) {
		t.Helper()
		if err := exchange(payload, repeats); err != nil {
			t.Fatal(err)
		}
		assertTunnelSource()
	}
	const streams, repeats = 4, 8192
	payload := bytes.Repeat([]byte("fixture"), 4681)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	finished := make(chan error, streams)
	for range streams {
		go func() { finished <- exchange(payload, repeats) }()
	}
	for range streams {
		if err := <-finished; err != nil {
			instance := manager.live[entry.Tag]
			stats := instance.runtime.client.Stats()
			t.Logf("failure status=%+v state=%s connections=%d reconnects=%d drops=%d replay/malformed=%d/%d",
				manager.Statuses()[entry.Tag], stats.State, stats.Connections, stats.Reconnects,
				stats.PacketDrops, stats.UnexpectedDataFormat, stats.MalformedHeader)
			select {
			case <-instance.done:
				t.Logf("Runtime.Run ended: %v", instance.err)
			default:
			}
			t.Fatal(err)
		}
		assertTunnelSource()
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	transferred := len(payload) * streams * repeats
	t.Logf("TCP echo %.2f MiB/s, %d streams, payload=%d bytes in %s, test-process heap before=%d after=%d bytes, allocated=%d bytes",
		float64(transferred)/(1024*1024)/elapsed.Seconds(), streams, transferred, elapsed,
		before.HeapAlloc, after.HeapAlloc, after.TotalAlloc-before.TotalAlloc)
	stats := manager.live[entry.Tag].runtime.client.Stats()
	t.Logf("OpenVPN observed packet drops=%d, oversized=%d, inbound queue drops=%d high water=%d",
		stats.PacketDrops, stats.OversizedPayloadDrops, stats.InboundQueue.Dropped, stats.InboundQueue.HighWater)

	api, err := grpc.NewClient(statsAddress, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	for _, direction := range []string{"uplink", "downlink"} {
		name := "outbound>>>test-vpn>>>traffic>>>" + direction
		counter, err := statsapi.NewStatsServiceClient(api).GetStats(ctx, &statsapi.GetStatsRequest{Name: name})
		if err != nil {
			t.Fatalf("Xray counter %s error: %v", name, err)
		}
		got := counter.GetStat().GetValue()
		if direction == "downlink" {
			if got != int64(transferred) {
				t.Fatalf("Xray counter %s = %d, want %d", name, got, transferred)
			}
			continue
		}
		// Each stream prefixes one Trojan request header before the TCP payload.
		if got < int64(transferred) || got > int64(transferred)+streams*256 {
			t.Fatalf("Xray counter %s = %d, want [%d, %d]", name, got, transferred, transferred+streams*256)
		}
	}

	control, err := net.DialTimeout("tcp4", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	_ = control.SetDeadline(time.Now().Add(5 * time.Second))
	request := &protocol.RequestHeader{
		Version: 5, Command: protocol.RequestCommandUDP,
		Address: xnet.ParseAddress("10.71.96.1"), Port: xnet.Port(udp.LocalAddr().(*net.UDPAddr).Port),
	}
	bind, err := socks.ClientHandshake(request, control, control)
	if err != nil || bind == nil {
		t.Fatalf("Xray UDP association: %v", err)
	}
	client, err := net.DialTimeout("udp4", fmt.Sprintf("127.0.0.1:%d", bind.Port), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	out, err := socks.EncodeUDPPacket(request, []byte("udp through actual peer"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if _, err := client.Write(out.Bytes()); err != nil {
		t.Fatal(err)
	}
	in := buf.New()
	defer in.Release()
	if _, err := in.ReadFrom(client); err != nil {
		t.Fatal(err)
	}
	if _, err := socks.DecodeUDPPacket(in); err != nil || string(in.Bytes()) != "udp through actual peer" {
		t.Fatalf("UDP echo through authenticated tunnel failed: %v", err)
	}
	assertTunnelSource()
	if err := manager.Reconnect(entry.Tag); err != nil {
		t.Fatal(err)
	}
	waitForPeer()
	tcpExchange([]byte("after managed reconnect"), 1)
	if state := manager.Statuses()[failed.Tag].State; state == "connected" {
		t.Fatal("the unavailable outbound became connected")
	}
}
