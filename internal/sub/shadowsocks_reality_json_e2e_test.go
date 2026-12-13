package sub

import (
	"bufio"
	"bytes"
	"encoding/base64"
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
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func ssRealityE2EKey(n int, seed byte) string {
	key := make([]byte, n)
	for i := range key {
		key[i] = seed + byte(i)
	}
	return base64.StdEncoding.EncodeToString(key)
}

func ssRealityE2EPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func ssRealityE2EKeys(t *testing.T, bin string) (string, string) {
	t.Helper()
	out, err := exec.Command(bin, "x25519").CombinedOutput()
	if err != nil {
		t.Fatalf("x25519: %v\n%s", err, out)
	}
	var privateKey, publicKey string
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "PrivateKey:"):
			privateKey = strings.TrimSpace(strings.TrimPrefix(line, "PrivateKey:"))
		case strings.HasPrefix(line, "Password (PublicKey):"):
			publicKey = strings.TrimSpace(strings.TrimPrefix(line, "Password (PublicKey):"))
		}
	}
	if privateKey == "" || publicKey == "" {
		t.Fatalf("cannot parse x25519 output: %s", out)
	}
	return privateKey, publicKey
}

func ssRealityE2EStart(t *testing.T, bin string, cfg map[string]any, waitPort int) {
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
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("xray logs:\n%s", logs.String())
		}
	})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(waitPort)), 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("xray did not open %d\n%s", waitPort, logs.String())
}

func ssRealityE2ESOCKSConnect(t *testing.T, socksPort, appPort int) (net.Conn, error) {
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
	req = binary.BigEndian.AppendUint16(req, uint16(appPort))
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

// TestShadowsocksRealityGeneratedJSONConnects consumes the real panel JSON
// subscription outbound with the pinned core, not a hand-built client config.
func TestShadowsocksRealityGeneratedJSONConnects(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray binary to run this test")
	}
	serverKey := ssRealityE2EKey(32, 1)
	userKey := ssRealityE2EKey(32, 9)
	otherKey := ssRealityE2EKey(32, 17)
	privateKey, publicKey := ssRealityE2EKeys(t, bin)
	tlsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "target")
	}))
	defer tlsTarget.Close()

	serverStream := fmt.Sprintf(`{"network":"tcp","security":"reality","realitySettings":{"show":false,"dest":%q,"xver":0,"serverNames":["example.com"],"privateKey":%q,"shortIds":["abcd1234"],"settings":{"publicKey":%q,"fingerprint":"chrome","spiderX":"/"}}}`, tlsTarget.Listener.Addr().String(), privateKey, publicKey)
	ssPort := ssRealityE2EPort(t)
	serverCfg := map[string]any{
		"log": map[string]any{"loglevel": "warning"},
		"inbounds": []any{map[string]any{
			"tag": "ss-reality-json-in", "listen": "127.0.0.1", "port": ssPort,
			"protocol": "shadowsocks",
			"settings": map[string]any{
				"method": "2022-blake3-aes-256-gcm", "password": serverKey, "network": "tcp",
				"clients": []any{
					map[string]any{"password": userKey, "email": "json-e2e@example.test"},
					map[string]any{"password": otherKey, "email": "other@example.test"},
				},
			},
			"streamSettings": json.RawMessage(serverStream),
		}},
		// The local app is private; Xray blocks private targets for Shadowsocks.
		"outbounds": []any{map[string]any{"protocol": "freedom", "tag": "direct", "settings": map[string]any{"finalRules": []any{map[string]any{"action": "allow", "ip": []string{"127.0.0.1"}}}}}},
	}
	ssRealityE2EStart(t, bin, serverCfg, ssPort)

	inbound := &model.Inbound{
		Listen: "127.0.0.1", Port: ssPort, Protocol: model.Shadowsocks,
		Settings:       fmt.Sprintf(`{"method":"2022-blake3-aes-256-gcm","password":%q}`, serverKey),
		StreamSettings: serverStream,
	}
	client := model.Client{Email: "json-e2e@example.test", Password: userKey}
	configs := NewSubJsonService("", "", "", "", nil).getConfig(&SubService{}, inbound, client, "127.0.0.1")
	if len(configs) != 1 {
		t.Fatalf("generated JSON configs = %d, want 1", len(configs))
	}
	if bytes.Contains(configs[0], []byte("privateKey")) {
		t.Fatalf("generated JSON leaked the REALITY private key: %s", configs[0])
	}
	if !bytes.Contains(configs[0], []byte(serverKey+":"+userKey)) {
		t.Fatalf("generated JSON lost the SS2022 server/client key order: %s", configs[0])
	}
	if bytes.Contains(configs[0], []byte(otherKey)) {
		t.Fatalf("generated JSON leaked another client's credential: %s", configs[0])
	}

	var clientCfg map[string]any
	if err := json.Unmarshal(configs[0], &clientCfg); err != nil {
		t.Fatal(err)
	}
	socksPort := ssRealityE2EPort(t)
	clientCfg["inbounds"] = []any{map[string]any{
		"tag": "socks-in", "listen": "127.0.0.1", "port": socksPort,
		"protocol": "socks", "settings": map[string]any{"auth": "noauth", "udp": false},
	}}
	ssRealityE2EStart(t, bin, clientCfg, socksPort)

	app, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	go func() {
		for {
			conn, err := app.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadString('\n')
				if strings.Contains(line, "GET /json-e2e") {
					_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello")
				}
			}(conn)
		}
	}()
	conn, err := ssRealityE2ESOCKSConnect(t, socksPort, app.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatalf("SOCKS connect: %v", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET /json-e2e HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	all, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(all, []byte("hello")) {
		t.Fatalf("generated JSON did not deliver the payload: %q", all)
	}
}
