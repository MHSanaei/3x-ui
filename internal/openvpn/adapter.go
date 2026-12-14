package openvpn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"

	"github.com/hamedsanaei/openvpn-go/client"
	"github.com/hamedsanaei/openvpn-go/tunnel"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const tunnelNIC tcpip.NICID = 1

const (
	maxQueuedPackets = 64
	maxSockets       = 64
)

var (
	errNotReady      = errors.New("OpenVPN tunnel is not ready")
	errSocketLimit   = errors.New("OpenVPN tunnel socket limit reached")
	errAddressFamily = errors.New("OpenVPN tunnel has no address for the requested family")
)

type packetAdapter struct {
	mu     sync.Mutex
	active *generationStack
	closed bool
}

var _ tunnel.PacketConn = (*packetAdapter)(nil)

type generationStack struct {
	stack     *stack.Stack
	link      *channel.Endpoint
	ctx       context.Context
	cancel    context.CancelFunc
	mtu       int
	ipv4      bool
	ipv6      bool
	blockIPv6 bool
	dns       []netip.AddrPort
	retired   bool // Guarded by packetAdapter.mu.
	dials     sync.WaitGroup
	destroyed sync.Once
	sockets   chan struct{}
}

func (a *packetAdapter) configure(ctx context.Context, generation client.TunnelGeneration) (func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.closed {
		return nil, net.ErrClosed
	}
	if a.active != nil {
		return nil, errors.New("previous OpenVPN tunnel generation is still active")
	}

	active, err := newGenerationStack(ctx, generation.Control)
	if err != nil {
		return nil, err
	}
	a.active = active
	return func() { a.retire(active) }, nil
}

func newGenerationStack(ctx context.Context, info client.ControlInfo) (*generationStack, error) {
	v4, v6 := info.Tunnel.IPv4, info.Tunnel.IPv6
	if info.Tunnel.BlockIPv6 {
		v6 = netip.Prefix{}
	}
	if !v4.IsValid() && !v6.IsValid() {
		return nil, errors.New("OpenVPN peer did not supply a usable tunnel address")
	}
	if v4.IsValid() && (!v4.Addr().Is4() || v4.Addr().IsUnspecified() || v4.Addr().IsMulticast()) ||
		v6.IsValid() && (!v6.Addr().Is6() || v6.Addr().Is4In6() || v6.Addr().IsUnspecified() || v6.Addr().IsMulticast()) {
		return nil, errors.New("invalid OpenVPN tunnel address")
	}

	mtu := info.MaxTunnelPacketSize
	if mtu == 0 || !tunnel.ValidMTU(mtu) || v6.IsValid() && mtu < 1280 {
		return nil, errors.New("invalid OpenVPN tunnel packet limit")
	}
	dns, err := tunnelDNS(info.Tunnel.DNS(), v4.IsValid(), v6.IsValid())
	if err != nil {
		return nil, errors.Join(errDNSPolicy, err)
	}

	protocols := make([]stack.NetworkProtocolFactory, 0, 2)
	if v4.IsValid() {
		protocols = append(protocols, ipv4.NewProtocol)
	}
	if v6.IsValid() {
		protocols = append(protocols, ipv6.NewProtocol)
	}
	ctx, cancel := context.WithCancel(ctx)
	g := &generationStack{
		stack: stack.New(stack.Options{
			NetworkProtocols:   protocols,
			TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
		}),
		link:      channel.New(maxQueuedPackets, uint32(mtu), ""),
		ctx:       ctx,
		cancel:    cancel,
		mtu:       mtu,
		ipv4:      v4.IsValid(),
		ipv6:      v6.IsValid(),
		blockIPv6: info.Tunnel.BlockIPv6,
		dns:       dns,
		sockets:   make(chan struct{}, maxSockets),
	}
	if err := g.setAddresses(v4, v6); err != nil {
		g.destroy()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		g.destroy()
		return nil, err
	}
	return g, nil
}

func (g *generationStack) setAddresses(v4, v6 netip.Prefix) error {
	if err := g.stack.CreateNIC(tunnelNIC, g.link); err != nil {
		return fmt.Errorf("create OpenVPN tunnel NIC: %s", err.String())
	}
	routes := make([]tcpip.Route, 0, 2)
	for _, family := range []struct {
		prefix   netip.Prefix
		protocol tcpip.NetworkProtocolNumber
		all      tcpip.Subnet
	}{
		{v4, ipv4.ProtocolNumber, header.IPv4EmptySubnet},
		{v6, ipv6.ProtocolNumber, header.IPv6EmptySubnet},
	} {
		if !family.prefix.IsValid() {
			continue
		}
		address := tcpip.ProtocolAddress{
			Protocol: family.protocol,
			AddressWithPrefix: tcpip.AddressWithPrefix{
				Address:   tcpip.AddrFromSlice(family.prefix.Addr().AsSlice()),
				PrefixLen: family.prefix.Bits(),
			},
		}
		if err := g.stack.AddProtocolAddress(tunnelNIC, address, stack.AddressProperties{}); err != nil {
			return fmt.Errorf("set OpenVPN tunnel address: %s", err.String())
		}
		routes = append(routes, tcpip.Route{Destination: family.all, NIC: tunnelNIC})
	}
	g.stack.SetRouteTable(routes)
	return nil
}

func (a *packetAdapter) retire(g *generationStack) {
	a.mu.Lock()
	g.retired = true
	g.cancel()
	a.mu.Unlock()

	g.destroy()

	a.mu.Lock()
	if a.active == g {
		a.active = nil
	}
	a.mu.Unlock()
}

func (g *generationStack) destroy() {
	g.destroyed.Do(func() {
		g.cancel()
		g.link.Close()
		g.dials.Wait()
		g.stack.Destroy()
	})
}

func (a *packetAdapter) Close() error {
	a.mu.Lock()
	a.closed = true
	g := a.active
	a.mu.Unlock()
	if g != nil {
		a.retire(g)
	}
	return nil
}

// packetGeneration is called with a.mu held and outlives I/O until rollback.
func (a *packetAdapter) packetGeneration() (*generationStack, error) {
	if a.closed || a.active != nil && a.active.retired {
		return nil, net.ErrClosed
	}
	if a.active == nil {
		return nil, errNotReady
	}
	return a.active, nil
}

func (a *packetAdapter) ReadPacket(ctx context.Context, dest []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	a.mu.Lock()
	g, err := a.packetGeneration()
	a.mu.Unlock()
	if err != nil {
		return 0, err
	}

	packet := g.link.ReadContext(ctx)
	if packet != nil {
		defer packet.DecRef()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if packet == nil {
		return 0, net.ErrClosed
	}
	// The negotiated MTU caps the effective read buffer. RunConfigured
	// treats io.ErrShortBuffer as a recoverable local packet discard.
	if packet.Size() > min(g.mtu, len(dest)) {
		return 0, io.ErrShortBuffer
	}
	n := 0
	for _, part := range packet.AsSlices() {
		n += copy(dest[n:], part)
	}
	return n, nil
}

func (a *packetAdapter) WritePacket(ctx context.Context, packet []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	g, err := a.packetGeneration()
	if err != nil {
		return err
	}
	if len(packet) > g.mtu {
		return tunnel.ErrMTUExceeded
	}

	protocol, err := g.packetProtocol(packet)
	// A valid packet for an unassigned family is consumed by local policy,
	// like a packet delivered to a kernel interface without that family.
	if errors.Is(err, errAddressFamily) {
		return nil
	}
	if err != nil {
		return err
	}
	owned := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(packet)})
	defer owned.DecRef()
	g.link.InjectInbound(protocol, owned)
	return nil
}

func (g *generationStack) packetProtocol(packet []byte) (tcpip.NetworkProtocolNumber, error) {
	switch header.IPVersion(packet) {
	case 4:
		ip := header.IPv4(packet)
		if ip.IsValid(len(packet)) && int(ip.TotalLength()) == len(packet) {
			if !g.ipv4 {
				return 0, errAddressFamily
			}
			return ipv4.ProtocolNumber, nil
		}
	case 6:
		ip := header.IPv6(packet)
		if !g.blockIPv6 && ip.IsValid(len(packet)) && int(ip.PayloadLength())+header.IPv6MinimumSize == len(packet) {
			if !g.ipv6 {
				return 0, errAddressFamily
			}
			return ipv6.ProtocolNumber, nil
		}
	}
	return 0, tunnel.ErrInvalidPacket
}

func (a *packetAdapter) dialContext(ctx context.Context, network string, remote netip.AddrPort) (net.Conn, error) {
	return a.dialGeneration(ctx, nil, network, remote)
}

func (a *packetAdapter) dialGeneration(ctx context.Context, expected *generationStack, network string, remote netip.AddrPort) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if network != "tcp" && network != "udp" {
		return nil, net.UnknownNetworkError(network)
	}
	addr := remote.Addr().Unmap()
	if !addr.IsValid() || remote.Port() == 0 || addr.Zone() != "" || addr.IsUnspecified() || addr.IsMulticast() {
		return nil, errors.New("invalid numeric OpenVPN tunnel endpoint")
	}

	a.mu.Lock()
	g, err := a.packetGeneration()
	if err == nil && expected != nil && g != expected {
		err = errNotReady
	}
	if err == nil {
		err = g.admitDial(addr)
	}
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return g.dial(ctx, network, netip.AddrPortFrom(addr, remote.Port()))
}

// admitDial reserves a socket and registers a dial under packetAdapter.mu.
func (g *generationStack) admitDial(addr netip.Addr) error {
	if g.ctx.Err() != nil {
		return errNotReady
	}
	if addr.Is4() && !g.ipv4 || addr.Is6() && !g.ipv6 {
		return errAddressFamily
	}
	select {
	case g.sockets <- struct{}{}:
		g.dials.Add(1)
		return nil
	default:
		return errSocketLimit
	}
}

func (g *generationStack) dial(ctx context.Context, network string, remote netip.AddrPort) (net.Conn, error) {
	defer g.dials.Done()
	owned := false
	defer func() {
		if !owned {
			<-g.sockets
		}
	}()

	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(g.ctx, cancel)
	defer cancel()
	defer stop()

	protocol := ipv4.ProtocolNumber
	if remote.Addr().Is6() {
		protocol = ipv6.ProtocolNumber
	}
	addr := tcpip.FullAddress{
		NIC: tunnelNIC, Addr: tcpip.AddrFromSlice(remote.Addr().AsSlice()), Port: remote.Port(),
	}
	var conn net.Conn
	var err error
	if network == "tcp" {
		conn, err = gonet.DialContextTCP(dialCtx, g.stack, addr, protocol)
	} else {
		conn, err = gonet.DialUDP(g.stack, nil, &addr, protocol)
	}

	if ctx.Err() != nil || g.ctx.Err() != nil {
		if err == nil {
			_ = conn.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, net.ErrClosed
	}
	if err != nil {
		return nil, err
	}
	owned = true
	return &tunnelConn{Conn: conn, slots: g.sockets}, nil
}

type tunnelConn struct {
	net.Conn
	slots chan struct{}
	once  sync.Once
	err   error
}

func (c *tunnelConn) Close() error {
	c.once.Do(func() {
		c.err = c.Conn.Close()
		<-c.slots
	})
	return c.err
}

func (c *tunnelConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return c.Close()
}
