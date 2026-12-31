package service

import (
	"context"
	"encoding/binary"
	"fmt"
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
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// answerNames makes every name that this panel looks up resolve to these addresses.
func answerNames(t *testing.T, addresses ...string) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		packet := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(packet)
			if err != nil {
				return
			}
			var message dnsmessage.Message
			if message.Unpack(packet[:n]) != nil || len(message.Questions) != 1 {
				continue
			}
			question := message.Questions[0]
			message.Response, message.Additionals = true, nil
			for _, address := range addresses {
				ip := netip.MustParseAddr(address)
				header := dnsmessage.ResourceHeader{Name: question.Name, Class: question.Class}
				switch {
				case ip.Is4() && question.Type == dnsmessage.TypeA:
					message.Answers = append(message.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AResource{A: ip.As4()}})
				case ip.Is6() && question.Type == dnsmessage.TypeAAAA:
					message.Answers = append(message.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AAAAResource{AAAA: ip.As16()}})
				}
			}
			if reply, err := message.Pack(); err == nil {
				_, _ = conn.WriteTo(reply, from)
			}
		}
	}()
	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		// Without its own resolver a dialer reads the default one, also after the test has put it back.
		return (&net.Dialer{Resolver: &net.Resolver{}}).DialContext(ctx, "udp", conn.LocalAddr().String())
	}}
	t.Cleanup(func() { net.DefaultResolver = previous })
}

// farServer is a SOCKS server elsewhere; whatever it is asked for, it connects to target.
type farServer struct {
	target string
	port   int
	mu     sync.Mutex
	asked  []string
}

func startFarServer(t *testing.T, target string) *farServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	server := &farServer{target: target, port: listener.Addr().(*net.TCPAddr).Port}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	return server
}

func (f *farServer) serve(conn net.Conn) {
	defer conn.Close()
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil {
		return
	}
	_, _ = io.CopyN(io.Discard, conn, int64(head[1]))
	_, _ = conn.Write([]byte{5, 0})
	request := make([]byte, 4)
	if _, err := io.ReadFull(conn, request); err != nil {
		return
	}
	length := map[byte]int{1: net.IPv4len, 4: net.IPv6len}[request[3]]
	if request[3] == 3 {
		if _, err := io.ReadFull(conn, head[:1]); err != nil {
			return
		}
		length = int(head[0])
	}
	address := make([]byte, length+2)
	if _, err := io.ReadFull(conn, address); err != nil {
		return
	}
	host := string(address[:length])
	if request[3] != 3 {
		host = net.IP(address[:length]).String()
	}
	f.mu.Lock()
	f.asked = append(f.asked, net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(address[length:])))))
	f.mu.Unlock()
	upstream, err := net.Dial("tcp", f.target)
	if err != nil {
		return
	}
	defer upstream.Close()
	_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	go func() { _, _ = io.Copy(upstream, conn) }()
	_, _ = io.Copy(conn, upstream)
}

func (f *farServer) drain() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	asked := f.asked
	f.asked = nil
	return asked
}

// runPinnedCore runs a real core with the panel pinned to "exit".
func runPinnedCore(t *testing.T, outbounds, balancers string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}
	cfg := &xray.Config{
		LogConfig:       json_util.RawMessage(`{"loglevel":"none"}`),
		OutboundConfigs: json_util.RawMessage("[" + outbounds + "]"),
		RouterConfig:    json_util.RawMessage(`{"rules":[],"balancers":[` + balancers + `]}`),
	}
	if strings.Contains(balancers, "leastPing") {
		// It watches nothing, so that no member of a balancer counts as alive.
		cfg.Observatory = json_util.RawMessage(`{"subjectSelector":["none-"],"probeUrl":"http://127.0.0.1:1/","probeInterval":"1h"}`)
	}
	injectPanelEgress(cfg, "exit")
	if len(cfg.InboundConfigs) != 2 {
		t.Fatalf("the panel's bridges were not added: %+v", cfg.InboundConfigs)
	}
	for i := range cfg.InboundConfigs {
		cfg.InboundConfigs[i].Port = freeLoopbackPort(t)
	}
	startIsolationInstance(t, cfg)

	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("0.0.0", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	process := xray.NewTestProcess(&xray.Config{}, filepath.Join(dir, "core.json"))
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Stop() })
	process.SetConfig(cfg)
	t.Cleanup(SetXrayProcessForTest(process))
	storeTemplate(t, outbounds, balancers)
	if err := (&SettingService{}).SetPanelOutbound("exit"); err != nil {
		t.Fatal(err)
	}
}

const (
	plainFreedom = `{"protocol":"freedom","tag":"%s"}`
	poolBalancer = `{"tag":"exit","selector":["pool-"],"strategy":{"type":"leastPing"}}`
)

func TestSubscriptionFetchFollowsTheAddressRulesOfThePanelOutbound(t *testing.T) {
	const deadServer = `{"protocol":"socks","tag":"pool-1","settings":{"address":"127.0.0.1","port":1}}`
	for _, c := range []struct {
		title, outbounds, balancers string
		reached                     bool
	}{
		{"direct", fmt.Sprintf(plainFreedom, "exit"), "", false},
		{"direct with a domain strategy", `{"protocol":"freedom","tag":"exit","settings":{"domainStrategy":"UseIPv4"}}`, "", false},
		{"through another outbound", `{"protocol":"freedom","tag":"exit","streamSettings":{"sockopt":{"dialerProxy":"direct"}}},` + fmt.Sprintf(plainFreedom, "direct"), "", false},
		{"balancer that leaves it to the first outbound", fmt.Sprintf(plainFreedom, "direct") + "," + deadServer, poolBalancer, false},
		{"routed again", fmt.Sprintf(plainFreedom, "direct") + `,{"protocol":"loopback","tag":"exit","settings":{"inboundTag":"again"}}`, "", false},
		{"allowed by the outbound itself", `{"protocol":"freedom","tag":"exit","settings":{"finalRules":[{"action":"allow"}]}}`, "", true},
	} {
		t.Run(c.title, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "provider")
			}))
			t.Cleanup(provider.Close)
			runPinnedCore(t, c.outbounds, c.balancers)
			_, port, _ := net.SplitHostPort(provider.Listener.Addr().String())
			fetch := func(allowPrivate bool) (string, error) {
				client := (&OutboundSubscriptionService{}).subscriptionFetchClient(time.Second, false)
				defer client.CloseIdleConnections()
				ctx := netsafe.ContextWithAllowPrivate(t.Context(), allowPrivate)
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:"+port, nil)
				if err != nil {
					t.Fatal(err)
				}
				response, err := client.Do(request)
				if err != nil {
					return "", err
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				return string(body), err
			}

			if body, err := fetch(true); body != "provider" {
				t.Fatalf("with private addresses allowed: %q, %v; the outbound does not work", body, err)
			}
			if body, err := fetch(false); (body == "provider") != c.reached {
				t.Fatalf("fetch = %q, %v; want the provider reached: %v", body, err, c.reached)
			}
		})
	}
}

// The outbound looks a name up as it is set up to, so it must get the name and not an address found here.
func TestSubscriptionFetchLeavesTheAddressToThePanelOutbound(t *testing.T) {
	for _, c := range []struct {
		title, before, host, asked string
		allowPrivate               bool
	}{
		{"name", "", "sub.example.com", "sub.example.com:80", false},
		{"name, private addresses allowed", "", "sub.example.com", "sub.example.com:80", true},
		{"name, another outbound that connects by itself", fmt.Sprintf(plainFreedom, "direct") + ",", "sub.example.com", "sub.example.com:80", false},
		{"IPv4 address", "", "8.8.8.8", "8.8.8.8:80", false},
		{"IPv6 address", "", "[2001:4860:4860::8888]", "[2001:4860:4860::8888]:80", false},
	} {
		t.Run(c.title, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			var host string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				host = r.Host
				_, _ = io.WriteString(w, "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#B")
			}))
			t.Cleanup(provider.Close)
			far := startFarServer(t, provider.Listener.Addr().String())
			server := fmt.Sprintf(`{"protocol":"socks","tag":"pool-1","settings":{"address":"127.0.0.1","port":%d}}`, far.port)
			runPinnedCore(t, c.before+server, `{"tag":"exit","selector":["pool-"]}`)
			answerNames(t, "8.8.8.8")
			sub := &model.OutboundSubscription{Url: "http://" + c.host + "/list", AllowPrivate: c.allowPrivate, TagPrefix: "p-"}
			if err := database.GetDB().Create(sub).Error; err != nil {
				t.Fatal(err)
			}

			outbounds, err := (&OutboundSubscriptionService{}).Refresh(sub.Id)
			if err != nil || len(outbounds) != 1 || host != c.host {
				t.Fatalf("Refresh = %d outbounds, %v; provider asked as %q", len(outbounds), err, host)
			}
			if asked := far.drain(); !slices.Equal(asked, []string{c.asked}) {
				t.Fatalf("the server was asked for %q, want %q", asked, c.asked)
			}
		})
	}
}
