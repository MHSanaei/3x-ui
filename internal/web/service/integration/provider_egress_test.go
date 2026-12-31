package integration

import (
	"context"
	"encoding/binary"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	piaprotocol "github.com/mhsanaei/3x-ui/v3/internal/pia"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// addressLog holds the host:port of each connection or request, in order.
type addressLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *addressLog) add(address string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, address)
}

func (l *addressLog) drain() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	seen := l.seen
	l.seen = nil
	return seen
}

// relaySOCKS serves one CONNECT as the core's loopback bridge does.
func relaySOCKS(conn net.Conn, asked *addressLog) {
	defer conn.Close()
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil {
		return
	}
	if _, err := io.CopyN(io.Discard, conn, int64(greeting[1])); err != nil {
		return
	}
	_, _ = conn.Write([]byte{5, 0})
	request := make([]byte, 10)
	if _, err := io.ReadFull(conn, request); err != nil || request[3] != 1 {
		return
	}
	target := net.JoinHostPort(net.IP(request[4:8]).String(), strconv.Itoa(int(binary.BigEndian.Uint16(request[8:]))))
	asked.add(target)
	upstream, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer upstream.Close()
	_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	go func() { _, _ = io.Copy(upstream, conn) }()
	_, _ = io.Copy(conn, upstream)
}

// runCoreWithBridge makes the panel see a running core whose panel bridge is this SOCKS server.
func runCoreWithBridge(t *testing.T) *addressLog {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub xray binary is a shell script")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	asked := &addressLog{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go relaySOCKS(conn, asked)
		}
	}()

	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("0.0.0", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	core := xray.NewTestProcess(&xray.Config{}, filepath.Join(dir, "core.json"))
	if err := core.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Stop() })
	core.SetConfig(&xray.Config{InboundConfigs: []xray.InboundConfig{{
		Tag: service.PanelEgressInboundTag, Protocol: "socks", Port: listener.Addr().(*net.TCPAddr).Port,
	}}})
	t.Cleanup(service.SetXrayProcessForTest(core))
	return asked
}

// providerRequests are all the ways the panel talks to NordVPN and PIA, aimed at local servers.
func providerRequests(t *testing.T) (requests map[string]func() error, addressOf map[string]string, reached *addressLog) {
	t.Helper()
	reached = &addressLog{}
	answer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.add(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"nordlynx_private_key":"key","token":"tokentokentokentoken12"}`)
	})
	stubNordAPI(t, answer)
	nordAddress := strings.TrimPrefix(nordAPIBase, "http://")
	nord := &NordService{}

	account := httptest.NewServer(answer)
	t.Cleanup(account.Close)
	keys := httptest.NewTLSServer(answer)
	t.Cleanup(keys.Close)
	accountAddress, keysAddress := account.Listener.Addr().String(), keys.Listener.Addr().String()

	pia := NewPiaService()
	pia.Auth.(*piaprotocol.AuthClient).Endpoint = account.URL
	catalog := pia.Catalog.Source.(*piaprotocol.CatalogClient)
	catalog.Endpoint = account.URL
	registrar := pia.Registrar.(*piaprotocol.RegistrationClient)
	registrar.CAPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: keys.Certificate().Raw})
	registrar.Port = netip.MustParseAddrPort(keysAddress).Port()
	_, publicKey, err := wireguard.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}

	requests = map[string]func() error{
		"nord countries": func() error { _, err := nord.GetCountries(); return err },
		"nord servers":   func() error { _, err := nord.GetServers("225"); return err },
		"nord sign-in":   func() error { _, err := nord.GetCredentials("token"); return err },
		"pia sign-in":    func() error { _, err := pia.Login("p1234567", "password"); return err },
		"pia servers":    func() error { _, err := pia.GetCountries(); return err },
		"pia key": func() error {
			server := piaprotocol.WireGuardServer{Hostname: "example.com", IP: netip.MustParseAddr("127.0.0.1")}
			_, err := pia.Registrar.RegisterKey(context.Background(), server, "tokentokentokentoken12", publicKey)
			return err
		},
	}
	addressOf = map[string]string{
		"nord countries": nordAddress, "nord servers": nordAddress, "nord sign-in": nordAddress,
		"pia sign-in": accountAddress, "pia servers": accountAddress, "pia key": keysAddress,
	}
	return requests, addressOf, reached
}

func pinPanelTo(t *testing.T, tag, outbounds string) {
	t.Helper()
	template := `{"outbounds":[` + outbounds + `],"routing":{"rules":[]}}`
	if err := database.GetDB().Create(&model.Setting{Key: "xrayTemplateConfig", Value: template}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&service.SettingService{}).SetPanelOutbound(tag); err != nil {
		t.Fatal(err)
	}
}

func TestProviderRequestsGoThroughThePanelOutbound(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	requests, addressOf, reached := providerRequests(t)
	asked := runCoreWithBridge(t)
	pinPanelTo(t, "proxy", `{"protocol":"freedom","tag":"proxy"}`)

	for name, request := range requests {
		err := request()
		want := []string{addressOf[name]}
		if got := reached.drain(); !slices.Equal(got, want) {
			t.Errorf("%s reached %v, want %v (error: %v)", name, got, want, err)
		}
		if got := asked.drain(); !slices.Equal(got, want) {
			t.Errorf("%s asked the bridge for %v, want %v", name, got, want)
		}
	}
}

// Dialing directly would show the provider the address that the pinned outbound is there to hide.
func TestProviderRequestsAreRefusedWhileThePanelOutboundIsDisabled(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	requests, _, reached := providerRequests(t)
	pinPanelTo(t, "proxy", `{"protocol":"freedom","tag":"direct"},{"protocol":"freedom","tag":"proxy","enabled":false}`)

	for name, request := range requests {
		err := request()
		if err == nil || !strings.Contains(err.Error(), `outbound "proxy" is disabled`) {
			t.Errorf("%s = %v, want the disabled outbound named", name, err)
		}
		if got := reached.drain(); len(got) != 0 {
			t.Errorf("%s reached %v", name, got)
		}
	}
}
