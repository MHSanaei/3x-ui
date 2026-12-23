package tuic

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrUdpPayloadTooLarge = errors.New("tuic relay: UDP packet exceeds what Xray relays")
	errUdpRelayBusy       = errors.New("tuic relay: UDP packet dropped, Xray is not keeping up")
)

const (
	maxUdpDatagramSize = 65507
	// maxRelayUdpPayload is the largest packet Xray's Trojan inbound reads; a larger one ends the stream.
	maxRelayUdpPayload = 8192

	relayCommandTCP byte = 1
	relayCommandUDP byte = 3

	relayAddrIPv4   byte = 1
	relayAddrDomain byte = 3
	relayAddrIPv6   byte = 4

	maxQueuedUdpRelayPackets = 256
	maxQueuedUdpRelayBytes   = 256 << 10
)

func ValidateRelayEmail(email string) error {
	if len(email) == 0 || len(email) > 255 {
		return errors.New("TUIC client email must contain 1 to 255 UTF-8 bytes")
	}
	return nil
}

// Relay forwards decrypted TUIC traffic to an inbound's loopback Trojan inbound in Xray. Trojan,
// because Xray can add and remove its users while the other clients' connections stay up.
type Relay struct {
	Gate      *RelayGate
	InboundID int
	Addr      string // e.g. "127.0.0.1:63201"
}

// CountingConn wraps a net.Conn and tracks bytes read and written atomically.
type CountingConn struct {
	net.Conn
	bytesRead    *atomic.Int64
	bytesWritten *atomic.Int64
}

func (c *CountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.bytesRead != nil {
		c.bytesRead.Add(int64(n))
	}
	return n, err
}

func (c *CountingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 && c.bytesWritten != nil {
		c.bytesWritten.Add(int64(n))
	}
	return n, err
}

// DialTCP opens a stream to target through Xray on behalf of the client with this email.
func (r *Relay) DialTCP(ctx context.Context, email string, target *Address) (net.Conn, error) {
	return r.open(ctx, email, relayCommandTCP, target)
}

// open sends the whole request in one write: Xray's Trojan inbound judges the first read alone.
func (r *Relay) open(ctx context.Context, email string, command byte, target *Address) (net.Conn, error) {
	request, err := relayRequest(RelayPassword(email), command, target)
	if err != nil {
		return nil, err
	}
	if r.Gate != nil {
		waiting, cancel := context.WithTimeout(ctx, relayOpenTimeout)
		release, err := r.Gate.acquire(waiting, r.InboundID, email)
		cancel()
		if err != nil {
			return nil, err
		}
		defer release()
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", r.Addr)
	if err != nil {
		return nil, fmt.Errorf("tuic relay: dial %s: %w", r.Addr, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write(request); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("tuic relay: send request: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func relayRequest(password string, command byte, target *Address) ([]byte, error) {
	key := sha256.Sum224([]byte(password))
	request := hex.AppendEncode(make([]byte, 0, 128), key[:])
	request = append(request, '\r', '\n', command)
	request, err := appendRelayAddress(request, target)
	if err != nil {
		return nil, err
	}
	return append(request, '\r', '\n'), nil
}

func appendRelayAddress(dst []byte, target *Address) ([]byte, error) {
	if target == nil {
		return nil, ErrInvalidAddr
	}
	switch target.Type {
	case AddrTypeIPv4:
		ip := target.IP.To4()
		if ip == nil {
			return nil, ErrInvalidAddr
		}
		dst = append(append(dst, relayAddrIPv4), ip...)
	case AddrTypeIPv6:
		ip := target.IP.To16()
		if ip == nil {
			return nil, ErrInvalidAddr
		}
		dst = append(append(dst, relayAddrIPv6), ip...)
	case AddrTypeDomain:
		if len(target.Host) == 0 || len(target.Host) > 255 {
			return nil, ErrInvalidAddr
		}
		dst = append(append(dst, relayAddrDomain, byte(len(target.Host))), target.Host...)
	default:
		return nil, ErrInvalidAddr
	}
	return binary.BigEndian.AppendUint16(dst, target.Port), nil
}

func readRelayAddress(r *bufio.Reader) (*Address, error) {
	kind, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	size := 0
	switch kind {
	case relayAddrIPv4:
		size = net.IPv4len
	case relayAddrIPv6:
		size = net.IPv6len
	case relayAddrDomain:
		length, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		size = int(length)
	default:
		return nil, fmt.Errorf("tuic relay: unsupported address type 0x%02x", kind)
	}
	raw := make([]byte, size+2)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, err
	}
	addr := &Address{Port: binary.BigEndian.Uint16(raw[size:])}
	switch kind {
	case relayAddrDomain:
		addr.Type, addr.Host = AddrTypeDomain, string(raw[:size])
	case relayAddrIPv4:
		addr.Type, addr.IP = AddrTypeIPv4, net.IP(raw[:size])
	case relayAddrIPv6:
		addr.Type, addr.IP = AddrTypeIPv6, net.IP(raw[:size])
	}
	if addr.IP != nil {
		addr.Host = addr.IP.String()
	}
	return addr, nil
}

// UDPSession carries one TUIC association's packets, each with its own address, over a stream to Xray.
type UDPSession struct {
	conn        net.Conn
	reader      *bufio.Reader
	queue       chan []byte
	queuedBytes atomic.Int64
	done        chan struct{}
	closed      atomic.Bool
	// onClose runs once when the session closes, releasing its place in a budget.
	onClose func()
}

// DialUDP opens a UDP session through Xray on behalf of the client with this email.
func (r *Relay) DialUDP(ctx context.Context, email string) (*UDPSession, error) {
	conn, err := r.open(ctx, email, relayCommandUDP, &Address{Type: AddrTypeIPv4, IP: net.IPv4zero})
	if err != nil {
		return nil, err
	}
	session := &UDPSession{
		conn:   conn,
		reader: bufio.NewReaderSize(conn, 16<<10),
		queue:  make(chan []byte, maxQueuedUdpRelayPackets),
		done:   make(chan struct{}),
	}
	go session.writePackets()
	return session, nil
}

// Send queues a packet for target. It drops one that does not fit, as UDP would, instead of
// waiting: the caller also serves the client's other associations.
func (s *UDPSession) Send(target *Address, payload []byte) (int, error) {
	if s.closed.Load() {
		return 0, net.ErrClosed
	}
	packet, err := relayPacket(target, payload)
	if err != nil {
		return 0, err
	}
	size := int64(len(packet))
	if s.queuedBytes.Add(size) > maxQueuedUdpRelayBytes {
		s.queuedBytes.Add(-size)
		return 0, errUdpRelayBusy
	}
	select {
	case s.queue <- packet:
		return len(packet), nil
	default:
		s.queuedBytes.Add(-size)
		return 0, errUdpRelayBusy
	}
}

func relayPacket(target *Address, payload []byte) ([]byte, error) {
	if len(payload) > maxRelayUdpPayload {
		return nil, ErrUdpPayloadTooLarge
	}
	packet, err := appendRelayAddress(make([]byte, 0, len(payload)+32), target)
	if err != nil {
		return nil, err
	}
	packet = binary.BigEndian.AppendUint16(packet, uint16(len(payload)))
	packet = append(packet, '\r', '\n')
	return append(packet, payload...), nil
}

// writePackets closes only the stream on a failed write, so that Receive reports the failure.
func (s *UDPSession) writePackets() {
	for {
		select {
		case <-s.done:
			return
		case packet := <-s.queue:
			_, err := s.conn.Write(packet)
			s.queuedBytes.Add(-int64(len(packet)))
			if err != nil {
				_ = s.conn.Close()
				return
			}
		}
	}
}

// Receive reads the next packet that fits buf and returns its source address and payload.
func (s *UDPSession) Receive(buf []byte) (*Address, []byte, error) {
	for {
		if s.closed.Load() {
			return nil, nil, net.ErrClosed
		}
		addr, err := readRelayAddress(s.reader)
		if err != nil {
			return nil, nil, err
		}
		var frame [4]byte
		if _, err := io.ReadFull(s.reader, frame[:]); err != nil {
			return nil, nil, err
		}
		if frame[2] != '\r' || frame[3] != '\n' {
			return nil, nil, errors.New("tuic relay: malformed UDP packet")
		}
		size := int(binary.BigEndian.Uint16(frame[:2]))
		if size > len(buf) {
			if _, err := s.reader.Discard(size); err != nil {
				return nil, nil, err
			}
			continue
		}
		if _, err := io.ReadFull(s.reader, buf[:size]); err != nil {
			return nil, nil, err
		}
		return addr, buf[:size], nil
	}
}

// Close closes the UDP session.
func (s *UDPSession) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	if s.onClose != nil {
		s.onClose()
	}
	close(s.done)
	return s.conn.Close()
}

// RelayRefusesStranger reports whether the relay at addr closes a request whose password no client
// has. It fails when nothing listens there or no verdict comes before ctx ends.
func RelayRefusesStranger(ctx context.Context, addr string) (bool, error) {
	request, err := relayRequest(rand.Text(), relayCommandTCP, &Address{Type: AddrTypeIPv4, IP: net.IPv4zero})
	if err != nil {
		return false, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return false, err
	}
	// A probe carries no data, and an abortive close leaves no TIME_WAIT behind.
	_ = conn.(*net.TCPConn).SetLinger(0)
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(request); err != nil {
		return false, err
	}
	_, err = conn.Read(make([]byte, 1))
	if err == nil {
		return false, nil
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return false, err
	}
	return true, nil
}

// halfCloseIdle bounds how long the surviving direction of a half-closed pair
// may sit idle, so a peer that vanished mid-transfer cannot pin it forever.
const halfCloseIdle = 2 * time.Minute

type closeWriter interface {
	CloseWrite() error
}

type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

type guardedReader struct {
	r     io.Reader
	dl    readDeadliner
	armed atomic.Bool
}

func newGuardedReader(r io.Reader) *guardedReader {
	gr := &guardedReader{r: r}
	if dl, ok := r.(readDeadliner); ok {
		gr.dl = dl
	}
	return gr
}

func (g *guardedReader) Read(p []byte) (int, error) {
	if g.armed.Load() && g.dl != nil {
		_ = g.dl.SetReadDeadline(time.Now().Add(halfCloseIdle))
	}
	return g.r.Read(p)
}

func (g *guardedReader) arm() {
	g.armed.Store(true)
	if g.dl != nil {
		_ = g.dl.SetReadDeadline(time.Now().Add(halfCloseIdle))
	}
}

// PipeBiDirectional pipes data between two connections and tracks byte counts in each direction.
func PipeBiDirectional(a, b io.ReadWriteCloser, upCounter, downCounter *atomic.Int64) {
	PipeBiDirectionalContext(context.Background(), a, b, upCounter, downCounter)
}

func PipeBiDirectionalContext(ctx context.Context, a, b io.ReadWriteCloser, upCounter, downCounter *atomic.Int64) {
	closeBoth := func() { _ = a.Close(); _ = b.Close() }
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	ga := newGuardedReader(a)
	gb := newGuardedReader(b)

	var wg sync.WaitGroup
	wg.Add(2)

	pipe := func(dst io.Writer, dstGuard *guardedReader, src *guardedReader, counter *atomic.Int64) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				if counter != nil {
					counter.Add(int64(n))
				}
				if _, werr := dst.Write(buf[:n]); werr != nil {
					closeBoth()
					break
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					closeBoth()
				}
				break
			}
		}
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else if closer, ok := dst.(io.Closer); ok {
			_ = closer.Close()
		}
		dstGuard.arm()
	}

	// a -> b (upload: client to upstream)
	go pipe(b, gb, ga, upCounter)
	// b -> a (download: upstream to client)
	go pipe(a, ga, gb, downCounter)

	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// RelayBasePort is the first loopback port used for a TUIC inbound's
// internal Xray relay inbound.
const RelayBasePort = 64000

// relayPortSlots is how many ids fit in the TUIC relay port window (64001..65000).
const relayPortSlots = 1000

// RelayPortForInbound derives one inbound's loopback relay port from its id,
// bounded within the dedicated range 64001..65000 so it never collides
// with AmneziaWG (65101..65535), API (62789), or node egress (62800..63800).
func RelayPortForInbound(inboundID int) int {
	if inboundID <= 0 {
		return RelayBasePort + 1
	}
	return RelayBasePort + 1 + (inboundID-1)%relayPortSlots
}

var relaySecret = sync.OnceValue(func() []byte {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return secret
})

// RelayPassword is the client's password on the relay inbound. Xray tells Trojan users apart by
// password alone, so each email gets its own, derived from a secret that lives in this process.
func RelayPassword(email string) string {
	mac := hmac.New(sha256.New, relaySecret())
	mac.Write([]byte(email))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// RelayClient is one user of the relay inbound, under the email Xray's routing rules match.
type RelayClient struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Level    uint32 `json:"level"`
}

// RelayInboundSettings gives each client email its own user, so that routing can tell them apart.
// The caller selects a policy level so relay traffic is not billed twice.
func RelayInboundSettings(emails []string, userLevel uint32) ([]byte, error) {
	clients := make([]RelayClient, 0, len(emails))
	for _, email := range emails {
		clients = append(clients, RelayClient{Email: email, Password: RelayPassword(email), Level: userLevel})
	}
	return json.Marshal(map[string][]RelayClient{"clients": clients})
}
