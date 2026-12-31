package openvpn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/hamedsanaei/openvpn-go/client"
	"github.com/hamedsanaei/openvpn-go/tunnel"
	xnet "github.com/xtls/xray-core/common/net"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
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
	// A real IPv4-only peer can emit unsolicited IPv6 neighbor discovery.
	discovery := make([]byte, header.IPv6MinimumSize+8)
	header.IPv6(discovery).Encode(&header.IPv6Fields{
		PayloadLength: 8, TransportProtocol: header.ICMPv6ProtocolNumber, HopLimit: 255,
		DstAddr: tcpip.AddrFrom16(netip.MustParseAddr("ff02::2").As16()),
	})
	discovery[header.IPv6MinimumSize] = 133
	if err := adapter.WritePacket(t.Context(), discovery); err != nil {
		t.Fatalf("unsolicited IPv6 on the IPv4-only tunnel stopped forwarding: %v", err)
	}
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

func TestPacketAdapterDiscardsOversizedEgressAndContinues(t *testing.T) {
	var adapter packetAdapter
	installGeneration(t, &adapter, t.Context(), tunnelGeneration("192.0.2.1/24"))
	conn := dialTestUDP(t, &adapter)

	// The raw stack path can enqueue a packet larger than the channel MTU.
	oversized := make([]byte, 1401)
	ip := header.IPv4(oversized)
	ip.Encode(&header.IPv4Fields{
		TotalLength: uint16(len(oversized)), TTL: 64,
		SrcAddr: tcpip.AddrFrom4([4]byte{192, 0, 2, 1}),
		DstAddr: tcpip.AddrFrom4(testPeer.Addr().As4()),
	})
	ip.SetChecksum(^ip.CalculateChecksum())
	if err := adapter.active.stack.WriteRawPacket(tunnelNIC, header.IPv4ProtocolNumber, buffer.MakeWithData(oversized)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("next packet")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	dst := make([]byte, len(oversized))
	if n, err := adapter.ReadPacket(ctx, dst); n != 0 || !errors.Is(err, io.ErrShortBuffer) {
		t.Fatalf("oversized egress read = (%d, %v), want (0, io.ErrShortBuffer)", n, err)
	}
	n := readIPPacket(t, &adapter, dst)
	if got := string(header.UDP(header.IPv4(dst[:n]).Payload()).Payload()); got != "next packet" {
		t.Fatalf("payload after discard = %q", got)
	}
}

func connectTestTCP(t *testing.T, adapter *packetAdapter) (net.Conn, net.Conn, func()) {
	t.Helper()
	var peer packetAdapter
	installGeneration(t, &peer, t.Context(), tunnelGeneration("192.0.2.2/24"))
	listener, err := gonet.ListenTCP(peer.active.stack, tcpip.FullAddress{
		NIC: tunnelNIC, Addr: tcpip.AddrFrom4(testPeer.Addr().As4()), Port: testPeer.Port(),
	}, header.IPv4ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	ctx, cancel := context.WithCancel(t.Context())
	var pumps sync.WaitGroup
	forward := func(from, to *packetAdapter) {
		var packet [1400]byte
		for {
			n, err := from.ReadPacket(ctx, packet[:])
			if err == nil {
				err = to.WritePacket(ctx, packet[:n])
			}
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("forward TCP packet: %v", err)
				}
				return
			}
		}
	}
	pumps.Go(func() { forward(adapter, &peer) })
	pumps.Go(func() { forward(&peer, adapter) })
	stop := func() {
		cancel()
		pumps.Wait()
	}
	t.Cleanup(stop)

	dialCtx, cancelDial := context.WithTimeout(ctx, 2*time.Second)
	defer cancelDial()
	stopAccept := context.AfterFunc(dialCtx, listener.Shutdown)
	defer stopAccept()
	local, err := adapter.dialContext(dialCtx, "tcp", testPeer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = local.Close() })
	remote, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	return local, remote, stop
}

func exchangeTestTCPData(t *testing.T, local, remote net.Conn, request, response string) {
	t.Helper()
	for _, conn := range []net.Conn{local, remote} {
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	transfer := func(from, to net.Conn, data string) {
		t.Helper()
		if _, err := io.WriteString(from, data); err != nil {
			t.Fatal(err)
		}
		received := make([]byte, len(data))
		if _, err := io.ReadFull(to, received); err != nil || string(received) != data {
			t.Fatalf("TCP read = (%q, %v), want %q", received, err, data)
		}
	}
	transfer(local, remote, request)
	transfer(remote, local, response)
}

func TestPacketAdapterExchangesTCPAcrossGenerationRetirement(t *testing.T) {
	var adapter, independent packetAdapter
	retire := installGeneration(t, &adapter, t.Context(), tunnelGeneration("192.0.2.1/24"))
	installGeneration(t, &independent, t.Context(), tunnelGeneration("192.0.2.5/24"))
	old, oldPeer, stopOld := connectTestTCP(t, &adapter)
	other, otherPeer, _ := connectTestTCP(t, &independent)
	exchangeTestTCPData(t, old, oldPeer, "original request", "original response")
	exchangeTestTCPData(t, other, otherPeer, "independent request", "independent response")

	stopOld()
	retire()
	if err := old.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, err := old.Read(make([]byte, 1))
	opErr, ok := errors.AsType[*net.OpError](err)
	if n != 0 || !ok || opErr.Op != "read" || opErr.Err.Error() != (&tcpip.ErrAborted{}).String() {
		t.Fatalf("retired TCP read = (%d, %v), want operation aborted", n, err)
	}
	exchangeTestTCPData(t, other, otherPeer, "after retirement", "still connected")

	installGeneration(t, &adapter, t.Context(), tunnelGeneration("192.0.2.3/24"))
	replacement, replacementPeer, _ := connectTestTCP(t, &adapter)
	exchangeTestTCPData(t, replacement, replacementPeer, "replacement request", "replacement response")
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

// xray-core prints an IPv6 address in brackets, which would send it to the tunnel's DNS as a name.
func TestBridgeDialsIPv6DestinationDirectly(t *testing.T) {
	runtime := &Runtime{}
	generation := tunnelGeneration("192.0.2.1/24")
	generation.Control.Tunnel.IPv6 = netip.MustParsePrefix("2001:db8::1/64")
	installGeneration(t, &runtime.adapter, t.Context(), generation)
	instance := &managedInstance{runtime: runtime, ctx: t.Context()}
	conn, err := instance.dial(xnet.UDPDestination(xnet.ParseAddress("2001:db8::2"), 5353))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if got := conn.RemoteAddr().String(); got != "[2001:db8::2]:5353" {
		t.Fatalf("dialled %s, want [2001:db8::2]:5353", got)
	}
}
