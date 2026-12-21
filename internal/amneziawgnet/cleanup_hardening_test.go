package amneziawgnet

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
)

func TestSocks5EgressClosePromptsImmediateTCPTeardownWithSilentPeer(t *testing.T) {
	tun := newPairedTunnelForTest(t)
	fa := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFromSlice(tun.serverIP.AsSlice())}
	ln, err := gonet.ListenTCP(tun.server.Stack, fa, tunnelNetwork(tun.serverIP))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &socks5EgressServer{
		stacks: map[string]*Device{}, dns: map[string]string{}, tracked: map[net.Conn]struct{}{},
	}
	srv.SetStack("awg-close-test", tun.client)
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctl, err := (&net.Dialer{Timeout: egressTestDialTimeout}).DialContext(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", itoa(srv.Port())))
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	socksAuthUser(t, ctl, "awg-close-test")
	addr := tun.serverIP.As4()
	port := ln.Addr().(*net.TCPAddr).Port
	request := []byte{5, 1, 0, 1, addr[0], addr[1], addr[2], addr[3], byte(port >> 8), byte(port)}
	if _, err := ctl.Write(request); err != nil {
		t.Fatal(err)
	}
	var reply [10]byte
	if _, err := io.ReadFull(ctl, reply[:]); err != nil || reply[1] != 0 {
		t.Fatalf("CONNECT failed: %v (%v)", reply, err)
	}
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if _, err := ctl.Write([]byte("ready")); err != nil {
		t.Fatal(err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(egressTestDialTimeout))
	var marker [5]byte
	if _, err := io.ReadFull(peer, marker[:]); err != nil || string(marker[:]) != "ready" {
		t.Fatalf("relay did not reach silent peer: %q (%v)", marker, err)
	}
	_ = peer.SetReadDeadline(time.Time{})
	done := make(chan struct{})
	go func() { srv.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = peer.Close()
		tun.client.Close()
		<-done
		t.Fatal("egress Close waited for the silent tunnel peer")
	}
	srv.mu.Lock()
	n := len(srv.tracked)
	srv.mu.Unlock()
	if n != 0 {
		t.Fatalf("Close left %d tracked sockets", n)
	}
}

// A client that half-closes after its request must still get the reply: the egress
// relay used to tear the tunnel side down as soon as one direction finished.
func TestSocks5EgressHalfClosedClientStillGetsTheReply(t *testing.T) {
	tun := newPairedTunnelForTest(t)
	fa := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFromSlice(tun.serverIP.AsSlice())}
	ln, err := gonet.ListenTCP(tun.server.Stack, fa, tunnelNetwork(tun.serverIP))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		peer, err := ln.Accept()
		if err != nil {
			return
		}
		defer peer.Close()
		request, _ := io.ReadAll(peer)
		_, _ = peer.Write(append([]byte("reply:"), request...))
	}()
	srv := &socks5EgressServer{
		stacks: map[string]*Device{}, dns: map[string]string{}, tracked: map[net.Conn]struct{}{},
	}
	srv.SetStack("awg-halfclose-test", tun.client)
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctl, err := (&net.Dialer{Timeout: egressTestDialTimeout}).DialContext(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", itoa(srv.Port())))
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	socksAuthUser(t, ctl, "awg-halfclose-test")
	addr := tun.serverIP.As4()
	port := ln.Addr().(*net.TCPAddr).Port
	if _, err := ctl.Write([]byte{5, 1, 0, 1, addr[0], addr[1], addr[2], addr[3], byte(port >> 8), byte(port)}); err != nil {
		t.Fatal(err)
	}
	var reply [10]byte
	if _, err := io.ReadFull(ctl, reply[:]); err != nil || reply[1] != 0 {
		t.Fatalf("CONNECT failed: %v (%v)", reply, err)
	}
	if _, err := ctl.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if err := ctl.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = ctl.SetReadDeadline(time.Now().Add(egressTestDialTimeout))
	got, err := io.ReadAll(ctl)
	if err != nil || string(got) != "reply:ping" {
		t.Fatalf("reply after the half-close = %q, err %v; want %q", got, err, "reply:ping")
	}
}

func TestSocks5EgressCloseRacingDialDoesNotLeakTunnelConn(t *testing.T) {
	_, upstream := tcpPair(t)
	tunnelConn, peer := tcpPair(t)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &socks5EgressServer{
		listener: ln,
		closing:  make(chan struct{}),
		tracked:  map[net.Conn]struct{}{upstream: {}},
	}
	dialReady := make(chan struct{})
	releaseDial := make(chan struct{})
	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		close(dialReady)
		<-releaseDial
		srv.relayConnectedTCP(upstream, tunnelConn)
	}()
	<-dialReady
	done := make(chan struct{})
	go func() { srv.Close(); close(done) }()
	select {
	case <-srv.closing:
	case <-time.After(2 * time.Second):
		close(releaseDial)
		t.Fatal("Close did not signal shutdown")
	}
	close(releaseDial)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not release a handler finishing its dial after shutdown")
	}
	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	if _, err := peer.Read(b[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("freshly dialed socket was not closed: %v", err)
	}
	srv.mu.Lock()
	n := len(srv.tracked)
	srv.mu.Unlock()
	if n != 0 {
		t.Fatalf("late registration left %d tracked sockets", n)
	}
}

func TestUDPRelayHandleDoesNotLeakAfterClose(t *testing.T) {
	// Fake SOCKS5 UDP ASSOCIATE server that holds the reply until released,
	// letting us deterministically close UDPRelay while Handle is mid-dial.
	udpRelaySock, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	t.Cleanup(func() { _ = udpRelaySock.Close() })
	udpAddr := udpRelaySock.LocalAddr().(*net.UDPAddr)

	ctrlLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	t.Cleanup(func() { _ = ctrlLn.Close() })

	dialEntered := make(chan struct{})
	releaseReply := make(chan struct{})
	go func() {
		conn, aerr := ctrlLn.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		var greet [4]byte
		if _, err := io.ReadFull(conn, greet[:]); err != nil {
			return
		}
		_, _ = conn.Write([]byte{0x05, 0x00}) // no auth
		var req [10]byte
		if _, err := io.ReadFull(conn, req[:]); err != nil {
			return
		}
		close(dialEntered)
		<-releaseReply
		ip4 := udpAddr.IP.To4()
		var portBytes [2]byte
		binary.BigEndian.PutUint16(portBytes[:], uint16(udpAddr.Port))
		reply := []byte{0x05, 0x00, 0x00, 0x01, ip4[0], ip4[1], ip4[2], ip4[3], portBytes[0], portBytes[1]}
		_, _ = conn.Write(reply)
		_, _ = io.Copy(io.Discard, conn)
	}()

	relay := NewUDPRelay(SocksRelay{Addr: ctrlLn.Addr().String(), Password: "p"}, nil)
	src := netip.MustParseAddrPort("10.8.1.9:51820")
	dst := netip.MustParseAddrPort("1.1.1.1:53")

	handleDone := make(chan struct{})
	go func() {
		relay.Handle(src, dst, "peer@example.test", []byte("ping"))
		close(handleDone)
	}()

	select {
	case <-dialEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("SOCKS5 associate did not reach server")
	}

	// Close the relay while Handle is still waiting on the SOCKS5 reply.
	relay.Close()
	close(releaseReply)

	select {
	case <-handleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Handle did not return after Close")
	}

	relay.mu.Lock()
	leakedSessions := len(relay.sessions)
	relay.mu.Unlock()
	if leakedSessions != 0 {
		t.Fatalf("UDPRelay leaked %d session(s) after Close", leakedSessions)
	}
	// Verify the peer slot was released by acquiring all maxUDPSessionsPerPeer slots.
	for i := 0; i < maxUDPSessionsPerPeer; i++ {
		if !relay.slots.acquire("peer@example.test") {
			t.Fatalf("peer slot leaked after Close (acquired only %d/%d)", i, maxUDPSessionsPerPeer)
		}
	}
	for i := 0; i < maxUDPSessionsPerPeer; i++ {
		relay.slots.release("peer@example.test")
	}
}

func TestUDPEgressSessionsRejectsInsertAfterCloseAll(t *testing.T) {
	localIP := netip.MustParseAddr("10.200.0.1")
	tunDev, gstack, err := createNetTUNWithStack([]netip.Addr{localIP}, 1280)
	if err != nil {
		t.Fatalf("createNetTUNWithStack: %v", err)
	}
	t.Cleanup(func() { _ = tunDev.Close() })

	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	t.Cleanup(func() { _ = udpConn.Close() })

	dev := &Device{Stack: gstack, localAddrs: []netip.Addr{localIP}}
	sessions := &udpEgressSessions{m: map[netip.AddrPort]*egressUDPSession{}}
	sessions.closeAll()

	if got := sessions.getOrDial(dev, "test", udpConn, netip.MustParseAddrPort("127.0.0.1:1234"), netip.MustParseAddrPort("1.1.1.1:53")); got != nil {
		t.Fatalf("getOrDial after closeAll returned %v, want nil", got)
	}
	sessions.mu.Lock()
	n := len(sessions.m)
	sessions.mu.Unlock()
	if n != 0 {
		t.Fatalf("sessions map has %d entries after closeAll, want 0", n)
	}
}

func TestUDPForwardListenerReadLoopDoesNotLeakSessionAfterClose(t *testing.T) {
	localIP := netip.MustParseAddr("10.200.0.1")
	tunDev, gstack, err := createNetTUNWithStack([]netip.Addr{localIP}, 1280)
	if err != nil {
		t.Fatalf("createNetTUNWithStack: %v", err)
	}
	t.Cleanup(func() { _ = tunDev.Close() })

	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	l := &udpForwardListener{
		pc:       pc,
		sessions: map[netip.AddrPort]*udpForwardSession{},
	}
	t.Cleanup(l.Close)

	slotsBefore := len(portForwardUDPSlots)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		l.readLoop(gstack, 1, portForwardKey{email: "alice", port: 5353}, func(string) (netip.Addr, bool) {
			// Close after ReadFrom returned a datagram but before session insert.
			l.Close()
			return netip.MustParseAddr("10.200.0.2"), true
		})
	}()

	client, err := net.DialUDP("udp", nil, pc.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatalf("write udp: %v", err)
	}

	select {
	case <-loopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("readLoop did not exit after Close")
	}

	l.mu.Lock()
	n := len(l.sessions)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("udpForwardListener leaked %d session(s) after Close", n)
	}
	if gotSlots := len(portForwardUDPSlots); gotSlots != slotsBefore {
		t.Fatalf("portForwardUDPSlots = %d, want %d (slot leaked after Close)", gotSlots, slotsBefore)
	}
}

func TestDiffV6AliasesPeerRenameAndTransferKeepLiveAlias(t *testing.T) {
	t.Run("peer rename with same IPv6 address is a no-op", func(t *testing.T) {
		oldInst := instV6(true, "eth0", "", peerWithIPs("alice@x", "fd86::2/128"))
		newInst := instV6(true, "eth0", "", peerWithIPs("alice-renamed@x", "fd86::2/128"))
		add, remove := diffV6Aliases(oldInst, newInst)
		if len(add) != 0 || len(remove) != 0 {
			t.Fatalf("expected no-op on peer rename with unchanged alias, got add=%v remove=%v", add, remove)
		}
	})

	t.Run("address transfer between peers does not delete live alias", func(t *testing.T) {
		oldInst := instV6(true, "eth0", "", peerWithIPs("alice@x", "fd86::2/128"), peerWithIPs("bob@x", "fd86::3/128"))
		newInst := instV6(true, "eth0", "", peerWithIPs("bob@x", "fd86::2/128"))
		add, remove := diffV6Aliases(oldInst, newInst)
		if len(add) != 0 {
			t.Fatalf("expected no adds when transferring existing alias, got %v", add)
		}
		if len(remove) != 1 || remove[0].Addr != "fd86::3" {
			t.Fatalf("expected only orphaned fd86::3 removed, got %v", remove)
		}
	})
}

func TestManagerRebuildFailureCleansUpOldV6Aliases(t *testing.T) {
	calls := withFakeRunIP(t, func(ctx context.Context, args ...string) (string, error) {
		return "", nil
	})
	priv, pub, err := wireguard.GenerateWireguardKeypair()
	if err != nil {
		t.Fatalf("generate keypair: %v", err)
	}
	_, peerPub, err := wireguard.GenerateWireguardKeypair()
	if err != nil {
		t.Fatalf("generate peer keypair: %v", err)
	}

	m := &Manager{ifaces: map[int]*managed{}}
	defer m.StopAll()

	inst := amneziawg.Instance{
		Id:                    9,
		InterfaceName:         "awgtest9",
		ListenPort:            0,
		PrivateKey:            priv,
		PublicKey:             pub,
		Address:               []string{"10.209.0.1/24", "fd86:ea04:1119::1/64"},
		MTU:                   1420,
		Obfuscation:           amneziawg.Obfuscation31{Jc: 4, Jmin: 40, Jmax: 70, S1: 20, S2: 30, S3: 20, S4: 20},
		IPv6Enabled:           true,
		IPv6ExternalInterface: "lo",
		Peers: []amneziawg.Peer{
			{Email: "alice", PublicKey: peerPub, AllowedIPs: []string{"10.209.0.2/32", "2001:db8:cafe::2/128"}},
		},
	}
	if err := m.Ensure(Desired{Instance: inst}); err != nil {
		t.Fatalf("initial Ensure: %v", err)
	}

	// Trigger a rebuild (different Address changes structFP) with an invalid
	// address so newUnconfiguredDevice fails. The old alias must be removed.
	broken := inst
	broken.Address = []string{"not-an-ip-prefix"}
	if err := m.Ensure(Desired{Instance: broken}); err == nil {
		t.Fatal("expected rebuild with invalid address to fail")
	}

	var deleted []string
	for _, c := range *calls {
		if len(c) >= 4 && c[2] == "del" {
			deleted = append(deleted, c[3])
		}
	}
	if len(deleted) != 1 || deleted[0] != "2001:db8:cafe::2/128" {
		t.Fatalf("deleted %v, want [2001:db8:cafe::2/128] after rebuild failure", deleted)
	}
}
