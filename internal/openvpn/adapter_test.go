package openvpn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/hamedsanaei/openvpn-go/client"
	"github.com/hamedsanaei/openvpn-go/tunnel"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

var testPeer = netip.MustParseAddrPort("192.0.2.2:5353")

func tunnelGeneration(address string) client.TunnelGeneration {
	return client.TunnelGeneration{Control: client.ControlInfo{
		Tunnel:              tunnel.Configuration{IPv4: netip.MustParsePrefix(address)},
		MaxTunnelPacketSize: 1400,
	}}
}

func installGeneration(t *testing.T, adapter *packetAdapter, ctx context.Context, generation client.TunnelGeneration) func() {
	t.Helper()
	rollback, err := adapter.configure(ctx, generation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	return rollback
}

func dialTestUDP(t *testing.T, adapter *packetAdapter) net.Conn {
	t.Helper()
	conn, err := adapter.dialContext(t.Context(), "udp", testPeer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readIPPacket(t *testing.T, adapter *packetAdapter, dst []byte) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	n, err := adapter.ReadPacket(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPacketAdapterExchangesOwnedIPPackets(t *testing.T) {
	var adapter packetAdapter
	installGeneration(t, &adapter, t.Context(), tunnelGeneration("192.0.2.1/24"))
	conn := dialTestUDP(t, &adapter)
	if _, err := conn.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1400)
	n := readIPPacket(t, &adapter, buf)
	ip := header.IPv4(buf[:n])
	udp := header.UDP(ip.Payload())
	if ip.SourceAddress() != tcpip.AddrFrom4([4]byte{192, 0, 2, 1}) ||
		ip.DestinationAddress() != tcpip.AddrFromSlice(testPeer.Addr().AsSlice()) ||
		udp.DestinationPort() != testPeer.Port() || string(udp.Payload()) != "request" {
		t.Fatalf("unexpected tunnel packet: %x", buf[:n])
	}

	payload := []byte("response")
	reply := make([]byte, header.IPv4MinimumSize+header.UDPMinimumSize+len(payload))
	replyIP := header.IPv4(reply)
	replyIP.Encode(&header.IPv4Fields{
		TotalLength: uint16(len(reply)), TTL: 64, Protocol: uint8(header.UDPProtocolNumber),
		SrcAddr: ip.DestinationAddress(), DstAddr: ip.SourceAddress(),
	})
	replyIP.SetChecksum(^replyIP.CalculateChecksum())
	replyUDP := header.UDP(replyIP.Payload())
	replyUDP.Encode(&header.UDPFields{
		SrcPort: udp.DestinationPort(), DstPort: udp.SourcePort(),
		Length: uint16(header.UDPMinimumSize + len(payload)),
	})
	copy(replyUDP.Payload(), payload)
	if err := adapter.WritePacket(t.Context(), reply); err != nil {
		t.Fatal(err)
	}
	clear(reply)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	n, err := conn.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], payload) {
		t.Fatalf("read %q, err %v", buf[:n], err)
	}
}

func TestPacketAdapterRetiresGenerationWithoutAffectingAnotherAdapter(t *testing.T) {
	var adapter, independent packetAdapter
	generationCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	retire := installGeneration(t, &adapter, generationCtx, tunnelGeneration("192.0.2.1/24"))
	installGeneration(t, &independent, t.Context(), tunnelGeneration("192.0.2.5/24"))
	old := dialTestUDP(t, &adapter)
	other := dialTestUDP(t, &independent)
	if _, err := old.Write([]byte("discard this packet")); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.configure(t.Context(), tunnelGeneration("192.0.2.3/24")); err == nil {
		t.Fatal("replaced a generation before retirement")
	}

	cancel()
	if _, err := adapter.dialContext(t.Context(), "udp", testPeer); !errors.Is(err, errNotReady) {
		t.Fatalf("dial after generation cancellation: %v", err)
	}
	retire()
	if err := old.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Read(make([]byte, 1)); err == nil {
		t.Fatal("retired generation left its UDP socket open")
	} else if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		t.Fatalf("retired socket was still blocked: %v", err)
	}

	installGeneration(t, &adapter, t.Context(), tunnelGeneration("192.0.2.3/24"))
	retire()
	ctx, cancelRead := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancelRead()
	buf := make([]byte, 1400)
	if _, err := adapter.ReadPacket(ctx, buf); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("replacement generation inherited old packets or was retired: %v", err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Write([]byte("still independent")); err != nil {
		t.Fatal(err)
	}
	n := readIPPacket(t, &independent, buf)
	if got := header.IPv4(buf[:n]).SourceAddress(); got != tcpip.AddrFrom4([4]byte{192, 0, 2, 5}) {
		t.Fatalf("other adapter source = %v", got)
	}
}

func TestPacketAdapterBoundsPacketsAndSockets(t *testing.T) {
	var adapter packetAdapter
	installGeneration(t, &adapter, t.Context(), tunnelGeneration("192.0.2.1/24"))
	conn := dialTestUDP(t, &adapter)
	for range maxQueuedPackets + 3 {
		_, _ = conn.Write([]byte("queued"))
	}
	if _, err := adapter.ReadPacket(t.Context(), make([]byte, 1)); !errors.Is(err, io.ErrShortBuffer) {
		t.Fatalf("short read: %v", err)
	}
	buf := make([]byte, 1400)
	for range maxQueuedPackets - 1 {
		readIPPacket(t, &adapter, buf)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancel()
	if _, err := adapter.ReadPacket(ctx, buf); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("packet queue exceeded its bound: %v", err)
	}
	if err := adapter.WritePacket(t.Context(), make([]byte, 1401)); !errors.Is(err, tunnel.ErrMTUExceeded) {
		t.Fatalf("oversized write: %v", err)
	}
	if err := adapter.WritePacket(t.Context(), []byte{0x45}); !errors.Is(err, tunnel.ErrInvalidPacket) {
		t.Fatalf("truncated IP write: %v", err)
	}
	if err := adapter.WritePacket(ctx, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled write: %v", err)
	}

	for range maxSockets - 1 {
		dialTestUDP(t, &adapter)
	}
	if _, err := adapter.dialContext(t.Context(), "udp", testPeer); !errors.Is(err, errSocketLimit) {
		t.Fatalf("dial above socket limit: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	dialTestUDP(t, &adapter)
}

func TestPacketAdapterCloseUnblocksRead(t *testing.T) {
	var adapter packetAdapter
	installGeneration(t, &adapter, t.Context(), tunnelGeneration("192.0.2.1/24"))
	result := make(chan error, 1)
	go func() {
		_, err := adapter.ReadPacket(t.Context(), make([]byte, 1400))
		result <- err
	}()
	if err := adapter.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("read after closing: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock ReadPacket")
	}
}

func TestPacketAdapterRetirementCancelsAnInFlightTCPDial(t *testing.T) {
	var adapter packetAdapter
	installGeneration(t, &adapter, t.Context(), tunnelGeneration("192.0.2.1/24"))
	result := make(chan error, 1)
	go func() {
		conn, err := adapter.dialContext(t.Context(), "tcp", testPeer)
		if conn != nil {
			_ = conn.Close()
		}
		result <- err
	}()
	buf := make([]byte, 1400)
	n := readIPPacket(t, &adapter, buf)
	if ip := header.IPv4(buf[:n]); ip.Protocol() != uint8(header.TCPProtocolNumber) {
		t.Fatalf("expected the pending dial's TCP packet, got %x", buf[:n])
	}

	closed := make(chan error, 1)
	go func() { closed <- adapter.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not join the pending TCP dial")
	}
	if err := <-result; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("dial after retirement: %v", err)
	}
}

func TestPacketAdapterHonorsAuthenticatedIPv6Policy(t *testing.T) {
	var adapter packetAdapter
	generation := tunnelGeneration("192.0.2.1/24")
	generation.Control.Tunnel.IPv6 = netip.MustParsePrefix("2001:db8::1/64")
	peer := netip.MustParseAddrPort("[2001:db8::2]:5353")
	generation.Control.MaxTunnelPacketSize = 1200
	if _, err := adapter.configure(t.Context(), generation); err == nil {
		t.Fatal("accepted IPv6 with a tunnel MTU below 1280")
	}
	generation.Control.MaxTunnelPacketSize = 1400
	cleanup := installGeneration(t, &adapter, t.Context(), generation)
	conn, err := adapter.dialContext(t.Context(), "udp", peer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Write([]byte("ipv6")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1400)
	n := readIPPacket(t, &adapter, buf)
	if header.IPVersion(buf[:n]) != 6 {
		t.Fatalf("expected an IPv6 packet, got %x", buf[:n])
	}

	cleanup()
	generation.Control.Tunnel.BlockIPv6 = true
	installGeneration(t, &adapter, t.Context(), generation)
	if _, err := adapter.dialContext(t.Context(), "udp", peer); !errors.Is(err, errAddressFamily) {
		t.Fatalf("dial of blocked IPv6 destination: %v", err)
	}
	if err := adapter.WritePacket(t.Context(), buf[:n]); !errors.Is(err, tunnel.ErrInvalidPacket) {
		t.Fatalf("inject blocked IPv6 packet: %v", err)
	}
}
