package tuic

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/proxy/trojan"
)

// fakeRelay stands in for Xray's Trojan inbound, on the core's own wire codec: it admits one
// client, turns strangers away and echoes streams and packets.
type fakeRelay struct {
	listener net.Listener
	key      []byte
	mu       sync.Mutex
	sessions map[net.Conn]struct{}
}

func startFakeRelay(t *testing.T, email string) *fakeRelay {
	t.Helper()
	return startFakeRelayOn(t, "127.0.0.1:0", email)
}

func startFakeRelayOn(t *testing.T, addr, email string) *fakeRelay {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	relay := &fakeRelay{listener: listener, key: coreTrojanKey(t, RelayPassword(email)), sessions: make(map[net.Conn]struct{})}
	t.Cleanup(func() { _ = listener.Close(); relay.dropUDPSessions() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go relay.serve(conn)
		}
	}()
	return relay
}

func coreTrojanKey(t *testing.T, password string) []byte {
	t.Helper()
	account, err := (&trojan.Account{Password: password}).AsAccount()
	if err != nil {
		t.Fatal(err)
	}
	return account.(*trojan.MemoryAccount).Key
}

func (f *fakeRelay) addr() string { return f.listener.Addr().String() }

func (f *fakeRelay) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	if key, err := reader.Peek(len(f.key)); err != nil || !bytes.Equal(key, f.key) {
		return
	}
	request := &trojan.ConnReader{Reader: reader}
	if request.ParseHeader() != nil {
		return
	}
	if request.Target.Network == xnet.Network_TCP {
		_, _ = io.Copy(conn, reader)
		return
	}
	f.mu.Lock()
	f.sessions[conn] = struct{}{}
	f.mu.Unlock()
	packets, replies := &trojan.PacketReader{Reader: reader}, &trojan.PacketWriter{Writer: conn}
	for {
		packet, err := packets.ReadMultiBuffer()
		if err != nil || replies.WriteMultiBuffer(packet) != nil {
			return
		}
	}
}

func (f *fakeRelay) dropUDPSessions() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for conn := range f.sessions {
		_ = conn.Close()
		delete(f.sessions, conn)
	}
}

func relayTargets() []*Address {
	return []*Address{
		{Type: AddrTypeIPv4, IP: net.IPv4(1, 2, 3, 4), Port: 8080},
		{Type: AddrTypeIPv6, IP: net.ParseIP("2001:db8::1"), Port: 443},
		{Type: AddrTypeDomain, Host: strings.Repeat("a", 251) + ".com", Port: 53},
	}
}

func assertRelayDestination(t *testing.T, got xnet.Destination, want *Address) {
	t.Helper()
	host := want.Host
	if want.Type != AddrTypeDomain {
		host = want.IP.String()
	}
	if got.Address.String() != xnet.ParseAddress(host).String() || got.Port != xnet.Port(want.Port) {
		t.Fatalf("Xray read target %v, want %s:%d", got, host, want.Port)
	}
}

func TestXrayReadsTheRelaysStreamRequest(t *testing.T) {
	for _, target := range relayTargets() {
		request, err := relayRequest("relay-password", relayCommandTCP, target)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(request, coreTrojanKey(t, "relay-password")) {
			t.Fatal("the request does not open with the key Xray derives from the password")
		}
		stream := bytes.NewReader(append(request, "payload"...))
		parsed := &trojan.ConnReader{Reader: stream}
		if err := parsed.ParseHeader(); err != nil {
			t.Fatal(err)
		}
		if parsed.Target.Network != xnet.Network_TCP {
			t.Fatalf("network = %v, want TCP", parsed.Target.Network)
		}
		assertRelayDestination(t, parsed.Target, target)
		if rest, _ := io.ReadAll(stream); string(rest) != "payload" {
			t.Fatalf("payload after the request = %q", rest)
		}
	}
}

func TestXrayReadsTheRelaysPackets(t *testing.T) {
	payload := bytes.Repeat([]byte("p"), maxRelayUdpPayload)
	var stream bytes.Buffer
	for _, target := range relayTargets() {
		packet, err := relayPacket(target, payload)
		if err != nil {
			t.Fatal(err)
		}
		stream.Write(packet)
	}
	reader := &trojan.PacketReader{Reader: &stream}
	for _, target := range relayTargets() {
		packet, err := reader.ReadMultiBuffer()
		if err != nil {
			t.Fatalf("Xray refused a packet of the largest size the relay sends: %v", err)
		}
		assertRelayDestination(t, *packet[0].UDP, target)
		if got := packet.String(); got != string(payload) {
			t.Fatalf("payload of %d bytes arrived as %d", len(payload), len(got))
		}
	}
	if _, err := relayPacket(relayTargets()[0], append(payload, 'x')); !errors.Is(err, ErrUdpPayloadTooLarge) {
		t.Fatalf("packet that would end Xray's stream: error = %v, want %v", err, ErrUdpPayloadTooLarge)
	}
}

func TestRelayRefusesTargetsItCannotEncode(t *testing.T) {
	for name, target := range map[string]*Address{
		"nil":         nil,
		"no address":  {Type: AddrTypeNone},
		"short IPv4":  {Type: AddrTypeIPv4, IP: net.IP{1, 2}},
		"long domain": {Type: AddrTypeDomain, Host: strings.Repeat("a", 256)},
	} {
		if _, err := relayRequest("password", relayCommandTCP, target); !errors.Is(err, ErrInvalidAddr) {
			t.Errorf("%s: error = %v, want %v", name, err, ErrInvalidAddr)
		}
	}
}

func TestRelayReadsXraysPacketsAndSkipsOversizedOnes(t *testing.T) {
	near, far := net.Pipe()
	defer far.Close()
	session := &UDPSession{conn: near, reader: bufio.NewReader(near), done: make(chan struct{})}
	defer session.Close()
	go func() {
		writer := &trojan.PacketWriter{Writer: far}
		for i, target := range relayTargets() {
			dest := xnet.UDPDestination(xnet.ParseAddress(target.Host), xnet.Port(target.Port))
			if target.Type != AddrTypeDomain {
				dest.Address = xnet.IPAddress(target.IP)
			}
			for _, payload := range []string{strings.Repeat("x", 200), "answer " + string(rune('0'+i))} {
				b := buf.FromBytes([]byte(payload))
				b.UDP = &dest
				if writer.WriteMultiBuffer(buf.MultiBuffer{b}) != nil {
					return
				}
			}
		}
	}()
	for i, want := range relayTargets() {
		addr, payload, err := session.Receive(make([]byte, 100))
		if err != nil {
			t.Fatal(err)
		}
		if string(payload) != "answer "+string(rune('0'+i)) {
			t.Fatalf("payload = %q", payload)
		}
		if addr.Type != want.Type || addr.Port != want.Port || !addr.IP.Equal(want.IP) || (want.Type == AddrTypeDomain && addr.Host != want.Host) {
			t.Fatalf("source = %+v, want %+v", addr, want)
		}
	}
}

// One client's packets arrive on a single QUIC reader, so a stalled association must not block it.
func TestStalledUDPSessionDropsPacketsInsteadOfBlocking(t *testing.T) {
	near, far := net.Pipe()
	defer far.Close()
	session := &UDPSession{conn: near, reader: bufio.NewReader(near), queue: make(chan []byte, maxQueuedUdpRelayPackets), done: make(chan struct{})}
	defer session.Close()
	go session.writePackets()
	target := relayTargets()[0]
	result := make(chan error, 1)
	go func() {
		for sent := 0; sent <= maxQueuedUdpRelayBytes+maxRelayUdpPayload; sent += maxRelayUdpPayload {
			if _, err := session.Send(target, make([]byte, maxRelayUdpPayload)); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	}()
	select {
	case err := <-result:
		if !errors.Is(err, errUdpRelayBusy) {
			t.Fatalf("a stalled session queued past its limit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send waited for a stalled relay")
	}
}

func TestRelayTellsAStrangerFromAnOpenServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if refused, err := RelayRefusesStranger(ctx, startFakeRelay(t, "user@test").addr()); err != nil || !refused {
		t.Fatalf("a relay that closes strangers: refused = %t, err = %v", refused, err)
	}
	open, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	go func() {
		if conn, err := open.Accept(); err == nil {
			_, _ = conn.Write([]byte("welcome"))
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
		}
	}()
	if refused, err := RelayRefusesStranger(ctx, open.Addr().String()); err != nil || refused {
		t.Fatalf("a server that answers strangers: refused = %t, err = %v", refused, err)
	}
	_ = open.Close()
	if _, err := RelayRefusesStranger(ctx, open.Addr().String()); err == nil {
		t.Fatal("a port nobody listens on was reported as a relay")
	}
}

func TestRelayCarriesStreamsAndPackets(t *testing.T) {
	relay := &Relay{Addr: startFakeRelay(t, "user@test.com").addr()}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := relay.DialTCP(ctx, "user@test.com", relayTargets()[0])
	if err != nil {
		t.Fatalf("DialTCP failed: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, len("ping"))
	if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "ping" {
		t.Fatalf("stream echo = %q, %v", reply, err)
	}

	session, err := relay.DialUDP(ctx, "user@test.com")
	if err != nil {
		t.Fatalf("DialUDP failed: %v", err)
	}
	defer session.Close()
	for _, target := range relayTargets() {
		if _, err := session.Send(target, []byte("dns packet payload")); err != nil {
			t.Fatal(err)
		}
		addr, payload, err := session.Receive(make([]byte, 2048))
		if err != nil || string(payload) != "dns packet payload" || addr.Port != target.Port {
			t.Fatalf("packet echo = %q from %+v, %v", payload, addr, err)
		}
	}
}

func TestCountingConn(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	var bytesRead atomic.Int64
	var bytesWritten atomic.Int64
	c := &CountingConn{
		Conn:         clientConn,
		bytesRead:    &bytesRead,
		bytesWritten: &bytesWritten,
	}

	go func() {
		buf := make([]byte, 100)
		n, _ := serverConn.Read(buf)
		_, _ = serverConn.Write(buf[:n])
	}()

	msg := []byte("hello counting conn")
	n, err := c.Write(msg)
	if err != nil || n != len(msg) {
		t.Fatalf("write failed: %v", err)
	}
	if bytesWritten.Load() != int64(len(msg)) {
		t.Fatalf("expected %d written, got %d", len(msg), bytesWritten.Load())
	}

	resp := make([]byte, 100)
	rn, err := c.Read(resp)
	if err != nil || rn != len(msg) {
		t.Fatalf("read failed: %v", err)
	}
	if bytesRead.Load() != int64(len(msg)) {
		t.Fatalf("expected %d read, got %d", len(msg), bytesRead.Load())
	}
}

func TestPipeBiDirectional(t *testing.T) {
	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()

	var up, down atomic.Int64

	done := make(chan struct{})
	go func() {
		PipeBiDirectional(a1, b1, &up, &down)
		close(done)
	}()

	// Send from a2 -> a1 -> b1 -> b2 (upload)
	testDataUp := []byte("upload stream test")
	go func() {
		_, _ = a2.Write(testDataUp)
	}()
	bufUp := make([]byte, len(testDataUp))
	_, err := io.ReadFull(b2, bufUp)
	if err != nil || !bytes.Equal(bufUp, testDataUp) {
		t.Fatalf("upload read failed: %v", err)
	}

	// Send from b2 -> b1 -> a1 -> a2 (download)
	testDataDown := []byte("download stream test")
	go func() {
		_, _ = b2.Write(testDataDown)
	}()
	bufDown := make([]byte, len(testDataDown))
	_, err = io.ReadFull(a2, bufDown)
	if err != nil || !bytes.Equal(bufDown, testDataDown) {
		t.Fatalf("download read failed: %v", err)
	}

	_ = a2.Close()
	_ = b2.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PipeBiDirectional timed out waiting to finish")
	}

	if up.Load() < int64(len(testDataUp)) {
		t.Fatalf("expected at least %d up, got %d", len(testDataUp), up.Load())
	}
	if down.Load() < int64(len(testDataDown)) {
		t.Fatalf("expected at least %d down, got %d", len(testDataDown), down.Load())
	}
}

func TestRelayPortForInboundKeepsEverySlotInsideTheWindow(t *testing.T) {
	for id := 1; id <= 3000; id++ {
		port := RelayPortForInbound(id)
		if port < 64001 || port > 65000 {
			t.Fatalf("id %d derived port %d outside window [64001, 65000]", id, port)
		}
	}
	if got := RelayPortForInbound(1); got != 64001 {
		t.Fatalf("expected 64001 for id 1, got %d", got)
	}
	if got := RelayPortForInbound(1000); got != 65000 {
		t.Fatalf("expected 65000 for id 1000, got %d", got)
	}
	if got := RelayPortForInbound(1001); got != 64001 {
		t.Fatalf("expected 64001 for id 1001, got %d", got)
	}
	if got := RelayPortForInbound(0); got != 64001 {
		t.Fatalf("expected 64001 for id 0, got %d", got)
	}
}
