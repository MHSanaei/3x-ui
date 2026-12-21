package xray

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"golang.org/x/crypto/hkdf"
)

const ssCutoffTag = "ss-targeted-cutoff"

type ssTestClient struct {
	key  []byte
	addr string
	port int
}

func newSSTestClient(password, addr string, port int) *ssTestClient {
	sum := md5.Sum([]byte(password))
	key := make([]byte, 0, 32)
	key = append(key, sum[:]...)
	for len(key) < 32 {
		h := md5.New()
		h.Write(key[len(key)-16:])
		h.Write([]byte(password))
		key = append(key, h.Sum(nil)...)
	}
	return &ssTestClient{key: key[:32], addr: addr, port: port}
}

func ssSubkey(master, salt []byte) ([]byte, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha1.New, master, salt, []byte("ss-subkey")), key); err != nil {
		return nil, err
	}
	return key, nil
}

func ssAEAD(subkey []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(subkey)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func ssIncrementNonce(nonce *[12]byte) {
	for i := range nonce {
		nonce[i]++
		if nonce[i] != 0 {
			return
		}
	}
}

func ssAddressHeader(ip net.IP, port int) []byte {
	if ip4 := ip.To4(); ip4 != nil {
		header := make([]byte, 0, 1+4+2)
		header = append(header, 1)
		header = append(header, ip4...)
		return binary.BigEndian.AppendUint16(header, uint16(port))
	}
	ip16 := ip.To16()
	header := make([]byte, 0, 1+16+2)
	header = append(header, 4)
	header = append(header, ip16...)
	return binary.BigEndian.AppendUint16(header, uint16(port))
}

func stripSSAddressHeader(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, errors.New("empty shadowsocks payload")
	}
	var addrLen int
	switch payload[0] {
	case 1:
		addrLen = 1 + 4 + 2
	case 4:
		addrLen = 1 + 16 + 2
	case 3:
		if len(payload) < 2 {
			return nil, io.ErrUnexpectedEOF
		}
		addrLen = 1 + 1 + int(payload[1]) + 2
	default:
		return nil, fmt.Errorf("unexpected shadowsocks address type %d", payload[0])
	}
	if len(payload) < addrLen {
		return nil, io.ErrUnexpectedEOF
	}
	return payload[addrLen:], nil
}

type ssTCPStream struct {
	conn       net.Conn
	key        []byte
	writeAEAD  cipher.AEAD
	writeNonce [12]byte
	readAEAD   cipher.AEAD
	readNonce  [12]byte
	readSalt   bool
	readMu     sync.Mutex
	writeMu    sync.Mutex
}

func (c *ssTestClient) dialSS(t *testing.T, targetIP net.IP, targetPort int) *ssTCPStream {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(c.port)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial shadowsocks inbound: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		t.Fatal(err)
	}
	subkey, err := ssSubkey(c.key, salt)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := ssAEAD(subkey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(salt); err != nil {
		t.Fatalf("write shadowsocks salt: %v", err)
	}
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	stream := &ssTCPStream{conn: conn, key: c.key, writeAEAD: aead}
	if _, err := stream.exchange(append(ssAddressHeader(targetIP, targetPort), []byte("hello")...), "hello"); err != nil {
		_ = conn.Close()
		t.Fatalf("initial shadowsocks exchange: %v", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	return stream
}

func (s *ssTCPStream) sealChunkLocked(payload []byte) []byte {
	var size [2]byte
	binary.BigEndian.PutUint16(size[:], uint16(len(payload)))
	lengthCipher := s.writeAEAD.Seal(nil, s.writeNonce[:], size[:], nil)
	ssIncrementNonce(&s.writeNonce)
	dataCipher := s.writeAEAD.Seal(nil, s.writeNonce[:], payload, nil)
	ssIncrementNonce(&s.writeNonce)
	return append(lengthCipher, dataCipher...)
}

func (s *ssTCPStream) writeChunk(payload []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.conn.Write(s.sealChunkLocked(payload))
	return err
}

func (s *ssTCPStream) initRead() error {
	if s.readSalt {
		return nil
	}
	salt := make([]byte, 32)
	if _, err := io.ReadFull(s.conn, salt); err != nil {
		return err
	}
	subkey, err := ssSubkey(s.key, salt)
	if err != nil {
		return err
	}
	aead, err := ssAEAD(subkey)
	if err != nil {
		return err
	}
	s.readAEAD = aead
	s.readSalt = true
	return nil
}

func (s *ssTCPStream) readChunk() ([]byte, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	if err := s.initRead(); err != nil {
		return nil, err
	}
	lengthCipher := make([]byte, 2+s.readAEAD.Overhead())
	if _, err := io.ReadFull(s.conn, lengthCipher); err != nil {
		return nil, err
	}
	lengthPlain, err := s.readAEAD.Open(nil, s.readNonce[:], lengthCipher, nil)
	if err != nil {
		return nil, fmt.Errorf("open shadowsocks chunk length: %w", err)
	}
	ssIncrementNonce(&s.readNonce)
	length := int(binary.BigEndian.Uint16(lengthPlain))
	dataCipher := make([]byte, length+s.readAEAD.Overhead())
	if _, err := io.ReadFull(s.conn, dataCipher); err != nil {
		return nil, err
	}
	dataPlain, err := s.readAEAD.Open(nil, s.readNonce[:], dataCipher, nil)
	if err != nil {
		return nil, fmt.Errorf("open shadowsocks chunk payload: %w", err)
	}
	ssIncrementNonce(&s.readNonce)
	return dataPlain, nil
}

func (s *ssTCPStream) exchange(payload []byte, want string) ([]byte, error) {
	if err := s.writeChunk(payload); err != nil {
		return nil, err
	}
	reply, err := s.readChunk()
	if err != nil {
		return nil, err
	}
	if string(reply) != want {
		return reply, fmt.Errorf("shadowsocks echo = %q, want %q", reply, want)
	}
	return reply, nil
}

func (s *ssTCPStream) sendAndExpect(payload []byte) error {
	_, err := s.exchange(payload, string(payload))
	return err
}

func (s *ssTCPStream) waitClosedOrSilent(timeout time.Duration, payload []byte, target *atomic.Int64) error {
	targetBefore := target.Load()
	_ = s.conn.SetWriteDeadline(time.Now().Add(timeout))
	writeErr := s.writeChunk(payload)
	_ = s.conn.SetWriteDeadline(time.Time{})
	if writeErr == nil {
		_ = s.conn.SetReadDeadline(time.Now().Add(timeout))
		_, readErr := s.readChunk()
		_ = s.conn.SetReadDeadline(time.Time{})
		if readErr == nil {
			return errors.New("established shadowsocks stream still exchanged payload after cutoff")
		}
	}
	time.Sleep(50 * time.Millisecond)
	if got := target.Load(); got != targetBefore {
		return fmt.Errorf("target received %d bytes after cutoff", got-targetBefore)
	}
	return nil
}

func (c *ssTestClient) dialUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: c.port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (c *ssTestClient) sendUDP(t *testing.T, conn *net.UDPConn, targetIP net.IP, targetPort int, payload []byte) error {
	t.Helper()
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		t.Fatal(err)
	}
	subkey, err := ssSubkey(c.key, salt)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := ssAEAD(subkey)
	if err != nil {
		t.Fatal(err)
	}
	var nonce [12]byte
	plain := append(ssAddressHeader(targetIP, targetPort), payload...)
	packet := append(salt, aead.Seal(nil, nonce[:], plain, nil)...)
	_, err = conn.Write(packet)
	return err
}

func (c *ssTestClient) recvUDP(conn *net.UDPConn, timeout time.Duration) ([]byte, error) {
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	defer conn.SetReadDeadline(time.Time{})
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	if n < 32+16 {
		return nil, errors.New("short shadowsocks UDP reply")
	}
	subkey, err := ssSubkey(c.key, buf[:32])
	if err != nil {
		return nil, err
	}
	aead, err := ssAEAD(subkey)
	if err != nil {
		return nil, err
	}
	var nonce [12]byte
	plain, err := aead.Open(nil, nonce[:], buf[32:n], nil)
	if err != nil {
		return nil, err
	}
	return stripSSAddressHeader(plain)
}

func (c *ssTestClient) udpExchange(t *testing.T, conn *net.UDPConn, targetIP net.IP, targetPort int, payload []byte) error {
	t.Helper()
	if err := c.sendUDP(t, conn, targetIP, targetPort, payload); err != nil {
		return err
	}
	reply, err := c.recvUDP(conn, 2*time.Second)
	if err != nil {
		return err
	}
	if string(reply) != string(payload) {
		return fmt.Errorf("shadowsocks UDP echo = %q, want %q", reply, payload)
	}
	return nil
}

func startTCPEcho(t *testing.T) (int, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var bytesSeen atomic.Int64
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				buf := make([]byte, 1024)
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						bytesSeen.Add(int64(n))
						if _, werr := conn.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, &bytesSeen
}

func startUDPEcho(t *testing.T) (int, *atomic.Int64) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	var bytesSeen atomic.Int64
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			bytesSeen.Add(int64(n))
			_, _ = conn.WriteToUDP(buf[:n], addr)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr).Port, &bytesSeen
}

func readUserCounter(t *testing.T, c *e2eCore, email, direction string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	name := fmt.Sprintf("user>>>%s>>>traffic>>>%s", email, direction)
	resp, err := (*c.api.StatsServiceClient).GetStats(ctx, &statsService.GetStatsRequest{Name: name})
	if err != nil {
		t.Fatalf("GetStats(%s): %v", name, err)
	}
	return resp.GetStat().GetValue()
}

// TestXrayE2E_ShadowsocksTargetedCutoff pins real-core RemoveUser semantics:
// stock asserts legacy behavior, XRAY_E2E_TARGETED_CUTOFF=1 requires cutoff.
func TestXrayE2E_ShadowsocksTargetedCutoff(t *testing.T) {
	if os.Getenv("XRAY_E2E_BINARY") == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray binary to run this test")
	}
	requireTargeted := os.Getenv("XRAY_E2E_TARGETED_CUTOFF") == "1"
	if os.Getenv("XRAY_E2E_TARGETED_CUTOFF") == "" {
		t.Log("XRAY_E2E_TARGETED_CUTOFF unset: asserting stock legacy behavior")
	}

	const (
		passwordA = "cutoff-account-a"
		emailA    = "cutoff-a@example.test"
		passwordB = "cutoff-account-b"
		emailB    = "cutoff-b@example.test"
	)
	tcpEchoPort, tcpEchoBytes := startTCPEcho(t)
	udpEchoPort, udpEchoBytes := startUDPEcho(t)
	inboundPort := freePort(t)
	core := startE2ECore(t, []any{
		map[string]any{
			"listen": "127.0.0.1", "port": inboundPort, "protocol": "shadowsocks", "tag": ssCutoffTag,
			"settings": map[string]any{
				"method": "aes-256-gcm", "network": "tcp,udp",
				"clients": []any{
					map[string]any{"method": "aes-256-gcm", "password": passwordA, "email": emailA},
					map[string]any{"method": "aes-256-gcm", "password": passwordB, "email": emailB},
				},
			},
			"streamSettings": map[string]any{
				"network":  "tcp",
				"security": "none",
				"tcpSettings": map[string]any{
					"acceptProxyProtocol": false,
					"header":              map[string]any{"type": "none"},
				},
			},
		},
	}, func(config map[string]any) {
		outbound := config["outbounds"].([]any)[0].(map[string]any)
		outbound["settings"] = map[string]any{"finalRules": []any{
			map[string]any{"action": "allow", "ip": []string{"127.0.0.1/32"}},
		}}
	})
	pid := core.cmd.Process.Pid
	if runtime.GOOS == "linux" {
		identity := runningExecutableIdentity(pid)
		wantFileDigest := executableDigestFromFile(core.cmd.Path)
		if identity == "" || identity != wantFileDigest {
			t.Fatalf("running core executable identity = %q, want launched binary digest %q", identity, wantFileDigest)
		}
		if requireTargeted {
			wantExpected := os.Getenv("XRAY_E2E_EXPECT_EXECUTABLE_SHA256")
			if wantExpected == "" {
				t.Fatal("XRAY_E2E_TARGETED_CUTOFF=1 requires XRAY_E2E_EXPECT_EXECUTABLE_SHA256")
			}
			if identity != wantExpected {
				t.Fatalf("running core executable identity = %q, want %q", identity, wantExpected)
			}
		}
		t.Logf("running core executable identity: %s", identity)
	}
	clientA := newSSTestClient(passwordA, "127.0.0.1", inboundPort)
	clientB := newSSTestClient(passwordB, "127.0.0.1", inboundPort)
	loopback := net.IPv4(127, 0, 0, 1)

	idleA := clientA.dialSS(t, loopback, tcpEchoPort)
	idleB := clientB.dialSS(t, loopback, tcpEchoPort)
	activeA := clientA.dialSS(t, loopback, tcpEchoPort)
	activeB := clientB.dialSS(t, loopback, tcpEchoPort)
	udpA := clientA.dialUDP(t)
	udpB := clientB.dialUDP(t)
	payloadA := []byte("account-a-before-cutoff")
	payloadB := []byte("control-b-before-cutoff")
	if err := idleA.sendAndExpect(payloadA); err != nil {
		t.Fatalf("account A idle TCP before cutoff: %v", err)
	}
	if err := idleB.sendAndExpect(payloadB); err != nil {
		t.Fatalf("control B idle TCP: %v", err)
	}
	if err := activeA.sendAndExpect(payloadA); err != nil {
		t.Fatalf("account A active TCP before cutoff: %v", err)
	}
	if err := activeB.sendAndExpect(payloadB); err != nil {
		t.Fatalf("control B active TCP: %v", err)
	}
	if err := clientA.udpExchange(t, udpA, loopback, udpEchoPort, payloadA); err != nil {
		t.Fatalf("account A UDP before cutoff: %v", err)
	}
	if err := clientB.udpExchange(t, udpB, loopback, udpEchoPort, payloadB); err != nil {
		t.Fatalf("control B UDP before cutoff: %v", err)
	}

	stopActiveA := make(chan struct{})
	activeADone := make(chan struct{})
	var activeAExchanges atomic.Int64
	go func() {
		defer close(activeADone)
		for {
			select {
			case <-stopActiveA:
				return
			default:
			}
			_ = activeA.conn.SetDeadline(time.Now().Add(2 * time.Second))
			if err := activeA.sendAndExpect([]byte("active")); err != nil {
				return
			}
			activeAExchanges.Add(1)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	stopAuth := make(chan struct{})
	authDone := make(chan struct{})
	var authMu sync.Mutex
	var authConns []*ssTCPStream
	var authEstablished atomic.Int64
	go func() {
		defer close(authDone)
		for {
			select {
			case <-stopAuth:
				return
			default:
			}
			conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(inboundPort)), time.Second)
			if err != nil {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			salt := make([]byte, 32)
			_, _ = rand.Read(salt)
			subkey, _ := ssSubkey(clientA.key, salt)
			aead, _ := ssAEAD(subkey)
			stream := &ssTCPStream{conn: conn, key: clientA.key, writeAEAD: aead}
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			_, _ = conn.Write(salt)
			_, err = stream.exchange(append(ssAddressHeader(loopback, tcpEchoPort), []byte("auth")...), "auth")
			if err != nil {
				_ = conn.Close()
				time.Sleep(20 * time.Millisecond)
				continue
			}
			_ = conn.SetDeadline(time.Time{})
			authEstablished.Add(1)
			authMu.Lock()
			authConns = append(authConns, stream)
			authMu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for authEstablished.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if authEstablished.Load() == 0 {
		close(stopActiveA)
		close(stopAuth)
		t.Fatal("concurrent authentication never established before removal")
	}

	if err := core.api.RemoveUser(ssCutoffTag, emailA); err != nil {
		close(stopActiveA)
		close(stopAuth)
		t.Fatalf("RemoveUser(%s): %v", emailA, err)
	}
	close(stopActiveA)
	select {
	case <-activeADone:
	case <-time.After(3 * time.Second):
		close(stopAuth)
		t.Fatal("continuously active stream did not stop during removal")
	}
	if activeAExchanges.Load() < 1 {
		t.Log("active stream completed no exchange before removal")
	}
	if core.cmd.Process.Pid != pid || !core.alive() {
		close(stopAuth)
		t.Fatal("RemoveUser replaced or killed the serving core")
	}

	// Fresh authentication must be denied immediately for both transports.
	if err := expectSSFreshTCPDenied(clientA, inboundPort, loopback, tcpEchoPort, []byte("denied-tcp"), tcpEchoBytes); err != nil {
		close(stopAuth)
		t.Fatalf("fresh TCP authentication after removal: %v", err)
	}
	freshUDP := clientA.dialUDP(t)
	udpBefore := udpEchoBytes.Load()
	if err := clientA.sendUDP(t, freshUDP, loopback, udpEchoPort, []byte("denied-udp")); err != nil {
		close(stopAuth)
		t.Fatalf("send fresh UDP after removal: %v", err)
	}
	if reply, err := clientA.recvUDP(freshUDP, 400*time.Millisecond); err == nil {
		close(stopAuth)
		t.Fatalf("fresh UDP authentication after removal passed payload %q", reply)
	}
	if udpEchoBytes.Load() != udpBefore {
		close(stopAuth)
		t.Fatalf("fresh UDP payload reached the target after removal")
	}

	// Healthy account B must continue on its existing sessions.
	if err := idleB.sendAndExpect([]byte("control-b-after-cutoff")); err != nil {
		close(stopAuth)
		t.Fatalf("control B idle TCP after cutoff: %v", err)
	}
	if err := activeB.sendAndExpect([]byte("control-b-active-after-cutoff")); err != nil {
		close(stopAuth)
		t.Fatalf("control B active TCP after cutoff: %v", err)
	}
	if err := clientB.udpExchange(t, udpB, loopback, udpEchoPort, []byte("control-b-udp-after-cutoff")); err != nil {
		close(stopAuth)
		t.Fatalf("control B UDP after cutoff: %v", err)
	}

	close(stopAuth)
	<-authDone
	authMu.Lock()
	oldConns := append([]*ssTCPStream(nil), authConns...)
	authMu.Unlock()

	if requireTargeted {
		// Existing A streams and all concurrent attempts must stop.
		if err := idleA.waitClosedOrSilent(2*time.Second, []byte("idle-after-cutoff"), tcpEchoBytes); err != nil {
			t.Fatalf("account A idle TCP: %v", err)
		}
		if err := activeA.waitClosedOrSilent(2*time.Second, []byte("active-after-cutoff"), tcpEchoBytes); err != nil {
			t.Fatalf("account A active TCP: %v", err)
		}
		for i, conn := range oldConns {
			if err := conn.waitClosedOrSilent(2*time.Second, []byte(fmt.Sprintf("concurrent-%d", i)), tcpEchoBytes); err != nil {
				t.Fatalf("concurrent auth stream %d after cutoff: %v", i, err)
			}
		}
		time.Sleep(100 * time.Millisecond)
		udpBefore = udpEchoBytes.Load()
		if err := clientA.sendUDP(t, udpA, loopback, udpEchoPort, []byte("cached-udp-after-cutoff")); err != nil {
			t.Fatalf("send cached UDP association after cutoff: %v", err)
		}
		if reply, err := clientA.recvUDP(udpA, 500*time.Millisecond); err == nil {
			t.Fatalf("cached UDP association passed payload after cutoff: %q", reply)
		}
		if udpEchoBytes.Load() != udpBefore {
			t.Fatalf("cached UDP payload reached the target after cutoff")
		}
		// No bytes attributed to A after the cutoff and before re-adding it.
		upAfterCutoff := readUserCounter(t, core, emailA, "uplink")
		downAfterCutoff := readUserCounter(t, core, emailA, "downlink")
		time.Sleep(250 * time.Millisecond)
		if got := readUserCounter(t, core, emailA, "uplink"); got != upAfterCutoff {
			t.Fatalf("account A uplink grew from %d to %d after cutoff", upAfterCutoff, got)
		}
		if got := readUserCounter(t, core, emailA, "downlink"); got != downAfterCutoff {
			t.Fatalf("account A downlink grew from %d to %d after cutoff", downAfterCutoff, got)
		}
	} else {
		// Stock core only drops the credential; established sessions remain live.
		if err := idleA.sendAndExpect([]byte("stock-idle-still-live")); err != nil {
			t.Fatalf("stock idle TCP did not retain legacy behavior: %v", err)
		}
		if err := activeA.sendAndExpect([]byte("stock-active-still-live")); err != nil {
			t.Fatalf("stock active TCP did not retain legacy behavior: %v", err)
		}
		if err := clientA.udpExchange(t, udpA, loopback, udpEchoPort, []byte("stock-udp-still-live")); err != nil {
			t.Fatalf("stock cached UDP association did not retain legacy behavior: %v", err)
		}
	}

	// Removing and immediately re-adding A must not revive its old sessions.
	if err := core.api.AddUser("shadowsocks", ssCutoffTag, panelUser(emailA, map[string]any{
		"password": passwordA, "cipher": "aes-256-gcm",
	})); err != nil {
		t.Fatalf("re-add account A: %v", err)
	}
	if requireTargeted {
		if err := idleA.waitClosedOrSilent(2*time.Second, []byte("old-idle-after-readd"), tcpEchoBytes); err != nil {
			t.Fatalf("account A old idle TCP revived after re-add: %v", err)
		}
		if err := activeA.waitClosedOrSilent(2*time.Second, []byte("old-active-after-readd"), tcpEchoBytes); err != nil {
			t.Fatalf("account A old active TCP revived after re-add: %v", err)
		}
		for i, conn := range oldConns {
			if err := conn.waitClosedOrSilent(2*time.Second, []byte(fmt.Sprintf("concurrent-readd-%d", i)), tcpEchoBytes); err != nil {
				t.Fatalf("account A concurrent old stream %d revived after re-add: %v", i, err)
			}
		}
		udpBefore = udpEchoBytes.Load()
		if err := clientA.sendUDP(t, udpA, loopback, udpEchoPort, []byte("old-udp-after-readd")); err != nil {
			t.Fatalf("send old UDP association after re-add: %v", err)
		}
		if reply, err := clientA.recvUDP(udpA, 500*time.Millisecond); err == nil {
			t.Fatalf("account A old UDP association revived after re-add: %q", reply)
		}
		if udpEchoBytes.Load() != udpBefore {
			t.Fatalf("old UDP payload reached the target after re-add")
		}
	}
	// A fresh login after re-add gets a new lifetime and works for both transports.
	readdedTCP := clientA.dialSS(t, loopback, tcpEchoPort)
	if err := readdedTCP.sendAndExpect([]byte("readded-tcp")); err != nil {
		t.Fatalf("fresh account A TCP after re-add: %v", err)
	}
	readdedUDP := clientA.dialUDP(t)
	if err := clientA.udpExchange(t, readdedUDP, loopback, udpEchoPort, []byte("readded-udp")); err != nil {
		t.Fatalf("fresh account A UDP after re-add: %v", err)
	}
	if core.cmd.Process.Pid != pid || !core.alive() {
		t.Fatal("targeted cutoff changed the serving core PID")
	}
	if upA, downA := readUserCounter(t, core, emailA, "uplink"), readUserCounter(t, core, emailA, "downlink"); upA <= 0 || downA <= 0 {
		t.Fatalf("account A accounting lost pre-cutoff traffic: up=%d down=%d", upA, downA)
	}
	if upB, downB := readUserCounter(t, core, emailB, "uplink"), readUserCounter(t, core, emailB, "downlink"); upB <= 0 || downB <= 0 {
		t.Fatalf("control B accounting missing: up=%d down=%d", upB, downB)
	}
}

func expectSSFreshTCPDenied(client *ssTestClient, port int, targetIP net.IP, targetPort int, payload []byte, target *atomic.Int64) error {
	targetBefore := target.Load()
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return nil
	}
	defer conn.Close()
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	subkey, err := ssSubkey(client.key, salt)
	if err != nil {
		return err
	}
	aead, err := ssAEAD(subkey)
	if err != nil {
		return err
	}
	stream := &ssTCPStream{conn: conn, key: client.key, writeAEAD: aead}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write(salt); err != nil {
		return nil
	}
	stream.writeMu.Lock()
	frame := stream.sealChunkLocked(append(ssAddressHeader(targetIP, targetPort), payload...))
	stream.writeMu.Unlock()
	if _, err := conn.Write(frame); err != nil {
		return nil
	}
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if reply, err := stream.readChunk(); err == nil {
		return fmt.Errorf("denied account received echo %q", reply)
	}
	time.Sleep(50 * time.Millisecond)
	if got := target.Load(); got != targetBefore {
		return fmt.Errorf("denied account payload reached target (%d bytes)", got-targetBefore)
	}
	return nil
}
