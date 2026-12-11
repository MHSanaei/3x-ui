package xray

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func probePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func probeKeys(t *testing.T, bin string) (string, string) {
	t.Helper()
	out, err := exec.Command(bin, "x25519").CombinedOutput()
	if err != nil {
		t.Fatalf("x25519: %v\n%s", err, out)
	}
	var priv, pub string
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "PrivateKey:"):
			priv = strings.TrimSpace(strings.TrimPrefix(line, "PrivateKey:"))
		case strings.HasPrefix(line, "Password (PublicKey):"):
			pub = strings.TrimSpace(strings.TrimPrefix(line, "Password (PublicKey):"))
		}
	}
	if priv == "" || pub == "" {
		t.Fatalf("cannot parse x25519 output: %s", out)
	}
	return priv, pub
}

func probeStartCore(t *testing.T, bin string, cfg map[string]any, waitPort int) *exec.Cmd {
	t.Helper()
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-c", path)
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		if t.Failed() {
			t.Logf("core logs:\n%s", logs.String())
		}
	})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(waitPort)), 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return cmd
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("core did not open %d\n%s", waitPort, logs.String())
	return nil
}

func probeSOCKSConnect(t *testing.T, socksPort int, host string, port int) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)), 3*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return nil, err
	}
	var greeting [2]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil {
		return nil, err
	}
	if greeting != [2]byte{5, 0} {
		return nil, fmt.Errorf("socks greeting %v", greeting)
	}
	req := []byte{5, 1, 0, 1, 127, 0, 0, 1}
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := conn.Write(req); err != nil {
		return nil, err
	}
	var reply [10]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return nil, err
	}
	if reply[1] != 0 {
		return nil, fmt.Errorf("socks connect code %d", reply[1])
	}
	return conn, nil
}

func probePayload(t *testing.T) (int, *atomic.Int32) {
	t.Helper()
	app, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	var hits atomic.Int32
	go func() {
		for {
			conn, err := app.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				req, _ := bufio.NewReader(c).ReadString('\n')
				if strings.Contains(req, "GET /probe") {
					hits.Add(1)
					_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello")
				}
			}(conn)
		}
	}()
	return app.Addr().(*net.TCPAddr).Port, &hits
}

func probeCoreConfig(ssPort int, method, password, network, dest, serverName, priv, shortID string, clients []any) map[string]any {
	settings := map[string]any{"method": method, "password": password, "network": network}
	if clients != nil {
		settings["clients"] = clients
	}
	return map[string]any{
		"log": map[string]any{"loglevel": "warning"},
		"inbounds": []any{map[string]any{
			"tag": "ss-probe-in", "listen": "127.0.0.1", "port": ssPort,
			"protocol": "shadowsocks",
			"settings": settings,
			"streamSettings": map[string]any{
				"network": "tcp", "security": "reality",
				"realitySettings": map[string]any{
					"show": false, "dest": dest, "xver": 0,
					"serverNames": []string{serverName}, "privateKey": priv, "shortIds": []string{shortID},
				},
			},
		}},
		// Xray blocks private targets for Shadowsocks inbounds by default; the
		// disposable fixture needs the local application destination reachable.
		"outbounds": []any{map[string]any{"protocol": "freedom", "tag": "direct", "settings": map[string]any{"finalRules": []any{map[string]any{"action": "allow", "ip": []string{"127.0.0.1"}}}}}},
	}
}

func probeClientConfig(socksPort, ssPort int, method, password, publicKey, serverName, shortID string, udp bool) map[string]any {
	return map[string]any{
		"log": map[string]any{"loglevel": "warning"},
		"inbounds": []any{map[string]any{
			"tag": "socks-in", "listen": "127.0.0.1", "port": socksPort,
			"protocol": "socks", "settings": map[string]any{"auth": "noauth", "udp": udp},
		}},
		"outbounds": []any{map[string]any{
			"protocol": "shadowsocks", "tag": "ss-out",
			"settings": map[string]any{"servers": []any{map[string]any{
				"address": "127.0.0.1", "port": ssPort, "method": method, "password": password,
			}}},
			"streamSettings": map[string]any{
				"network": "tcp", "security": "reality",
				"realitySettings": map[string]any{
					"serverName": serverName, "fingerprint": "chrome",
					"publicKey": publicKey, "shortId": shortID, "spiderX": "/",
				},
			},
		}},
	}
}

func TestShadowsocksRealityTCP(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY")
	}
	priv, pub := probeKeys(t, bin)
	tlsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "target")
	}))
	defer tlsTarget.Close()
	dest := tlsTarget.Listener.Addr().String()

	key128Server, key128User := ssKey(16, 1), ssKey(16, 9)
	key256Server, key256User := ssKey(32, 1), ssKey(32, 9)
	for _, tc := range []struct {
		name, method, serverPass, clientPass string
		clients                              []any
	}{
		{"legacy-aes-256-gcm", "aes-256-gcm", "probe-pass", "probe-pass", nil},
		{"ss2022-128", "2022-blake3-aes-128-gcm", key128Server, key128Server + ":" + key128User, []any{map[string]any{"password": key128User, "email": "probe"}}},
		{"ss2022-256", "2022-blake3-aes-256-gcm", key256Server, key256Server + ":" + key256User, []any{map[string]any{"password": key256User, "email": "probe"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ssPort := probePort(t)
			socksPort := probePort(t)
			probeStartCore(t, bin, probeCoreConfig(ssPort, tc.method, tc.serverPass, "tcp", dest, "example.com", priv, "abcd1234", tc.clients), ssPort)
			probeStartCore(t, bin, probeClientConfig(socksPort, ssPort, tc.method, tc.clientPass, pub, "example.com", "abcd1234", false), socksPort)
			appPort, _ := probePayload(t)
			conn, err := probeSOCKSConnect(t, socksPort, "127.0.0.1", appPort)
			if err != nil {
				t.Fatalf("socks connect: %v", err)
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, "GET /probe HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
			all, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !bytes.Contains(all, []byte("hello")) {
				t.Fatalf("payload not delivered: %q", all)
			}
		})
	}
}

func TestShadowsocksRealityRejectsBadCredentials(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY")
	}
	priv, pub := probeKeys(t, bin)
	_, wrongPub := probeKeys(t, bin)
	tlsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "target")
	}))
	defer tlsTarget.Close()
	dest := tlsTarget.Listener.Addr().String()

	for _, tc := range []struct{ name, pub, shortID, password string }{
		{"wrong reality public key", wrongPub, "abcd1234", "probe-pass"},
		{"wrong short id", pub, "ffffffff", "probe-pass"},
		{"wrong shadowsocks password", pub, "abcd1234", "wrong-pass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ssPort, socksPort := probePort(t), probePort(t)
			probeStartCore(t, bin, probeCoreConfig(ssPort, "aes-256-gcm", "probe-pass", "tcp", dest, "example.com", priv, "abcd1234", nil), ssPort)
			probeStartCore(t, bin, probeClientConfig(socksPort, ssPort, "aes-256-gcm", tc.password, tc.pub, "example.com", tc.shortID, false), socksPort)
			appPort, hits := probePayload(t)
			conn, err := probeSOCKSConnect(t, socksPort, "127.0.0.1", appPort)
			if err == nil {
				_, _ = io.WriteString(conn, "GET /probe HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
				_ = conn.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
				_, _ = io.ReadAll(conn)
				_ = conn.Close()
			}
			time.Sleep(300 * time.Millisecond)
			if got := hits.Load(); got != 0 {
				t.Fatalf("unauthenticated payload reached the destination: %d", got)
			}
		})
	}
}

func probeUDPRelay(t *testing.T, socksPort int) (*net.UDPAddr, func()) {
	t.Helper()
	ctrl, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	var greeting [2]byte
	if _, err := io.ReadFull(ctrl, greeting[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Write([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	var reply [10]byte
	if _, err := io.ReadFull(ctrl, reply[:]); err != nil {
		t.Fatal(err)
	}
	if reply[1] != 0 {
		t.Fatalf("udp associate code %d", reply[1])
	}
	relay := &net.UDPAddr{IP: net.IPv4(reply[4], reply[5], reply[6], reply[7]), Port: int(binary.BigEndian.Uint16(reply[8:10]))}
	return relay, func() { _ = ctrl.Close() }
}

func TestShadowsocksRealityUDP(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY")
	}
	priv, pub := probeKeys(t, bin)
	tlsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "target")
	}))
	defer tlsTarget.Close()
	dest := tlsTarget.Listener.Addr().String()

	for _, tc := range []struct {
		name, network string
		wantReach     bool
	}{
		{"tcp-only rejects native udp", "tcp", false},
		{"tcp-udp bypasses reality", "tcp,udp", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			echo, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer echo.Close()
			var hits atomic.Int32
			go func() {
				buf := make([]byte, 2048)
				for {
					n, addr, err := echo.ReadFromUDP(buf)
					if err != nil {
						return
					}
					hits.Add(1)
					_, _ = echo.WriteToUDP(buf[:n], addr)
				}
			}()

			ssPort, socksPort := probePort(t), probePort(t)
			probeStartCore(t, bin, probeCoreConfig(ssPort, "aes-256-gcm", "probe-pass", tc.network, dest, "example.com", priv, "abcd1234", nil), ssPort)
			probeStartCore(t, bin, probeClientConfig(socksPort, ssPort, "aes-256-gcm", "probe-pass", pub, "example.com", "abcd1234", true), socksPort)

			relay, closeRelay := probeUDPRelay(t, socksPort)
			defer closeRelay()
			conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			payload := []byte("probe-udp")
			header := []byte{0, 0, 0, 1, 127, 0, 0, 1}
			header = binary.BigEndian.AppendUint16(header, uint16(echo.LocalAddr().(*net.UDPAddr).Port))
			if _, err := conn.WriteToUDP(append(header, payload...), relay); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
			buf := make([]byte, 2048)
			_, _, _ = conn.ReadFromUDP(buf)
			time.Sleep(200 * time.Millisecond)
			reached := hits.Load() > 0
			if reached != tc.wantReach {
				t.Fatalf("native UDP reached=%t, want %t (network %q)", reached, tc.wantReach, tc.network)
			}
		})
	}
}
