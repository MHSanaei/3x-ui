package openvpn

import (
	"bufio"
	"context"
	"io"
	"net"
	"sync"
	"time"

	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/proxy/trojan"
)

func (m *Manager) serve(listener net.Listener, done chan<- struct{}) {
	defer close(done)
	var connections sync.WaitGroup
	defer connections.Wait()
	slots := make(chan struct{}, 128)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			connections.Go(func() {
				defer func() { <-slots }()
				m.serveBridge(conn)
			})
		default:
			_ = conn.Close()
		}
	}
}

func (m *Manager) serveBridge(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	reader := bufio.NewReaderSize(conn, 512)
	header, err := reader.Peek(59)
	if err != nil || header[56] != '\r' || header[57] != '\n' || (header[58] != 1 && header[58] != 3) {
		return
	}
	instance := m.admit(header[:56])
	if instance == nil {
		return
	}
	defer instance.users.Done()
	defer func() { <-instance.slots }()
	stop := context.AfterFunc(instance.ctx, func() { _ = conn.Close() })
	defer stop()

	stream := &trojan.ConnReader{Reader: reader}
	if err := stream.ParseHeader(); err != nil || stream.Target.Port == 0 {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	if stream.Target.Network == xnet.Network_UDP {
		instance.relayUDP(conn, reader)
		return
	}
	remote, err := instance.dial(stream.Target)
	if err != nil {
		return
	}
	defer remote.Close()
	var uplink sync.WaitGroup
	uplink.Go(func() { bridgeCopy(remote, conn, reader) })
	bridgeCopy(conn, remote, remote)
	uplink.Wait()
}

func bridgeCopy(to, from net.Conn, reader io.Reader) {
	if _, err := io.Copy(to, reader); err != nil {
		_ = to.Close()
		_ = from.Close()
		return
	}
	if half, ok := to.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
	} else {
		_ = to.Close()
	}
}

func (i *managedInstance) dial(destination xnet.Destination) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(i.ctx, 10*time.Second)
	defer cancel()
	host := destination.Address.String()
	// xray-core prints IPv6 in brackets, which dialHost would take for a name to look up.
	if destination.Address.Family().IsIP() {
		host = destination.Address.IP().String()
	}
	return i.runtime.adapter.dialHost(ctx, destination.Network.SystemString(), host, uint16(destination.Port))
}

type bridgeUDPFlow struct {
	conn net.Conn
	done chan struct{}
}

func (i *managedInstance) relayUDP(conn net.Conn, stream io.Reader) {
	reader := trojan.PacketReader{Reader: stream}
	writer := trojan.PacketWriter{Writer: conn}
	flows := make(map[string]*bridgeUDPFlow)
	var replies sync.WaitGroup
	var writeMu sync.Mutex
	defer func() {
		_ = conn.Close()
		for _, flow := range flows {
			_ = flow.conn.Close()
		}
		replies.Wait()
	}()

	var payload [buf.Size]byte
	for {
		_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
		packets, err := reader.ReadMultiBuffer()
		if err != nil {
			buf.ReleaseMulti(packets)
			return
		}
		if packets.IsEmpty() || packets[0].UDP == nil {
			buf.ReleaseMulti(packets)
			continue
		}
		dest := *packets[0].UDP
		n := packets.Copy(payload[:])
		buf.ReleaseMulti(packets)
		for tag, flow := range flows {
			select {
			case <-flow.done:
				delete(flows, tag)
			default:
			}
		}
		key := dest.NetAddr()
		flow := flows[key]
		if flow == nil {
			if len(flows) >= 8 {
				continue
			}
			remote, err := i.dial(dest)
			if err != nil {
				continue
			}
			flow = &bridgeUDPFlow{conn: remote, done: make(chan struct{})}
			flows[key] = flow
			replies.Go(func() { relayUDPReplies(conn, flow, dest, &writer, &writeMu) })
		}
		_ = flow.conn.SetDeadline(time.Now().Add(time.Minute))
		_, _ = flow.conn.Write(payload[:n])
	}
}

func relayUDPReplies(local net.Conn, flow *bridgeUDPFlow, dest xnet.Destination, writer *trojan.PacketWriter, mu *sync.Mutex) {
	defer close(flow.done)
	defer flow.conn.Close()
	// Leave room for the largest encapsulation header in Xray's packet writer.
	var response [buf.Size - 264]byte
	for {
		n, err := flow.conn.Read(response[:])
		if err != nil {
			return
		}
		if n == len(response) {
			continue
		}
		packet := buf.New()
		packet.UDP = &dest
		_, _ = packet.Write(response[:n])
		mu.Lock()
		_ = local.SetWriteDeadline(time.Now().Add(5 * time.Second))
		err = writer.WriteMultiBuffer(buf.MultiBuffer{packet})
		mu.Unlock()
		if err != nil {
			return
		}
	}
}
