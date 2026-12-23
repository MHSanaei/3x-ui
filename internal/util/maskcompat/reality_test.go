package maskcompat

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/raw"
	"github.com/xtls/xray-core/transport/internet/stat"

	"github.com/mhsanaei/3x-ui/v3/internal/testport"
)

var tcpMaskSettings = map[string]string{
	"filter":         `{"blockedSourceIPs":["192.0.2.1"]}`,
	"proxy-protocol": `{"version":2}`,
	"sudoku":         `{"password":"mask"}`,
	"fragment":       `{"packets":"tlshello","lengths":["10-20"],"delays":["0"]}`,
	"header-custom":  `{"clients":[[{"packet":[1]}]],"servers":[[{"packet":[2]}]]}`,
	"xmc": `{"password":"mask","hostname":"example.com","profiles":[{"username":"player",` +
		`"uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","texturesValue":"dg==","texturesSignature":"cw=="}]}`,
}

func tcpMask(maskType string) map[string]any {
	return map[string]any{"type": maskType, "settings": json.RawMessage(tcpMaskSettings[maskType])}
}

func coreStream(t *testing.T, stream map[string]any) *internet.MemoryStreamConfig {
	t.Helper()
	encoded, err := json.Marshal(stream)
	if err != nil {
		t.Fatalf("encode stream: %v", err)
	}
	var sc conf.StreamConfig
	if err := json.Unmarshal(encoded, &sc); err != nil {
		t.Fatalf("decode stream: %v", err)
	}
	built, err := sc.Build()
	if err != nil {
		t.Fatalf("the core refuses the stream: %v", err)
	}
	mss, err := internet.ToMemoryStreamConfig(built)
	if err != nil {
		t.Fatalf("memory stream: %v", err)
	}
	return mss
}

// coreKeepsCloseWrite repeats reality.Server's assertion on a connection accepted through the mask.
func coreKeepsCloseWrite(t *testing.T, maskType string) bool {
	t.Helper()
	mss := coreStream(t, map[string]any{"finalmask": map[string]any{"tcp": []any{tcpMask(maskType)}}})
	listener, err := mss.ListenTCP(t.Context(), &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	defer conn.Close()
	if header, ok := conn.(interface{ Raw() net.Conn }); ok {
		conn = header.Raw()
	}
	_, ok := conn.(interface{ CloseWrite() error })
	return ok
}

// A mask the panel lets through and the core cannot run stops every inbound on the first connection;
// one it refuses for nothing is a filter an admin cannot have.
func TestRealityAcceptsTCPMaskMatchesTheCore(t *testing.T) {
	for maskType := range tcpMaskSettings {
		t.Run(maskType, func(t *testing.T) {
			panelAccepts := RealityAcceptsTCPMask(tcpMask(maskType))
			if coreRuns := coreKeepsCloseWrite(t, maskType); panelAccepts != coreRuns {
				t.Fatalf("panel accepts %v, the core runs it %v", panelAccepts, coreRuns)
			}
		})
	}
	for _, unknown := range []any{map[string]any{"type": "new-mask"}, map[string]any{}, "filter", nil} {
		if RealityAcceptsTCPMask(unknown) {
			t.Errorf("mask %v is unknown to the panel, yet accepted", unknown)
		}
	}
	if !RealityAcceptsTCPMask(map[string]any{"type": "Filter"}) {
		t.Error("the core reads a mask type in any case")
	}
}

// probeLog signals each handshake the core aborts: it probes a REALITY target with three clients
// that distrust the test certificate, and a real handshake waits 5s when it beats them.
type probeLog struct{ aborted chan struct{} }

func (p probeLog) Write(line []byte) (int, error) {
	if strings.Contains(string(line), "bad certificate") {
		p.aborted <- struct{}{}
	}
	return len(line), nil
}

// The masks RealityAcceptsTCPMask lets through, alone and stacked, carry a real REALITY session.
func TestRealityHandshakesThroughAcceptedTCPMasks(t *testing.T) {
	probes := probeLog{aborted: make(chan struct{}, 16)}
	target := httptest.NewUnstartedServer(http.NotFoundHandler())
	target.EnableHTTP2 = true
	target.Config.ErrorLog = log.New(probes, "", 0)
	target.StartTLS()
	defer target.Close()

	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	probed := false
	for _, stack := range [][]string{
		{"filter"},
		{"proxy-protocol"},
		{"sudoku"},
		{"filter", "sudoku", "proxy-protocol"},
		{"proxy-protocol", "sudoku", "filter"},
	} {
		t.Run(strings.Join(stack, "+"), func(t *testing.T) {
			var serverMasks, clientMasks []any
			for _, maskType := range stack {
				if !RealityAcceptsTCPMask(tcpMask(maskType)) {
					t.Fatalf("the panel refuses %s", maskType)
				}
				serverMasks = append(serverMasks, tcpMask(maskType))
				clientMasks = append(clientMasks, tcpMask(maskType))
			}
			server := coreStream(t, map[string]any{
				"network": "raw", "security": "reality", "finalmask": map[string]any{"tcp": serverMasks},
				"realitySettings": map[string]any{
					"target": target.Listener.Addr().String(), "serverNames": []string{"example.com"},
					"privateKey": base64.RawURLEncoding.EncodeToString(key.Bytes()), "shortIds": []string{""},
				},
			})
			client := coreStream(t, map[string]any{
				"network": "raw", "security": "reality", "finalmask": map[string]any{"tcp": clientMasks},
				"realitySettings": map[string]any{
					"serverName": "example.com", "fingerprint": "chrome",
					"password": base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
				},
			})

			port := xnet.Port(testport.TCP(t))
			listener, err := raw.ListenTCP(t.Context(), xnet.LocalHostIP, port, server, func(_ context.Context, conn stat.Connection) {
				defer conn.Close()
				_, _ = io.CopyN(conn, conn, 4)
			})
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer listener.Close()
			if !probed {
				for range 3 {
					<-probes.aborted
				}
				probed = true
			}

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			conn, err := raw.Dial(ctx, xnet.TCPDestination(xnet.LocalHostIP, port), client)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
			if _, err := conn.Write([]byte("ping")); err != nil {
				t.Fatalf("write: %v", err)
			}
			echo := make([]byte, 4)
			if _, err := io.ReadFull(conn, echo); err != nil || string(echo) != "ping" {
				t.Fatalf("echo = %q, %v; want ping", echo, err)
			}
		})
	}
}
