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

	"golang.org/x/net/dns/dnsmessage"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// answerNames makes every name resolve to answers[0] at the first lookup, answers[1] at the next,
// and so on; the last one stays.
func answerNames(t *testing.T, answers ...[]string) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		seen := map[dnsmessage.Type]int{}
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
			addresses := answers[min(seen[question.Type], len(answers)-1)]
			seen[question.Type]++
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
		return new(net.Dialer).DialContext(ctx, "udp", conn.LocalAddr().String())
	}}
	t.Cleanup(func() { net.DefaultResolver = previous })
}

// bridgeTo is the core's loopback SOCKS inbound; whatever it is asked for, it connects to target.
type bridgeTo struct {
	target string
	port   int
	mu     sync.Mutex
	asked  []string
}

func startBridge(t *testing.T, target string) *bridgeTo {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	bridge := &bridgeTo{target: target, port: listener.Addr().(*net.TCPAddr).Port}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go bridge.serve(conn)
		}
	}()
	return bridge
}

func (b *bridgeTo) serve(conn net.Conn) {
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
	b.mu.Lock()
	b.asked = append(b.asked, net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(address[length:])))))
	b.mu.Unlock()
	upstream, err := net.Dial("tcp", b.target)
	if err != nil {
		return
	}
	defer upstream.Close()
	_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	go func() { _, _ = io.Copy(upstream, conn) }()
	_, _ = io.Copy(conn, upstream)
}

func (b *bridgeTo) drain() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	asked := b.asked
	b.asked = nil
	return asked
}

// runPinnedCore is a running core that leads the panel's requests to "exit".
func runPinnedCore(t *testing.T, bridge *bridgeTo, outbounds, balancers string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("0.0.0", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &xray.Config{
		OutboundConfigs: []byte("[" + outbounds + "]"),
		RouterConfig:    []byte(`{"rules":[{"inboundTag":"other","outboundTag":"far"}],"balancers":[` + balancers + `]}`),
	}
	injectPanelEgress(cfg, "exit")
	if len(cfg.InboundConfigs) != 1 {
		t.Fatal("the panel's bridge was not added")
	}
	cfg.InboundConfigs[0].Port = bridge.port
	core := xray.NewTestProcess(&xray.Config{}, filepath.Join(dir, "core.json"))
	if err := core.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Stop() })
	core.SetConfig(cfg)
	t.Cleanup(SetXrayProcessForTest(core))
	storeTemplate(t, outbounds, balancers)
	if err := (&SettingService{}).SetPanelOutbound("exit"); err != nil {
		t.Fatal(err)
	}
}

func TestSubscriptionFetchThroughThePanelOutbound(t *testing.T) {
	const (
		here     = `{"protocol":"Freedom","tag":"%s"}`
		far      = `{"protocol":"vless","tag":"%s","settings":{"address":"8.8.4.4","port":443,"id":"00000000-0000-4000-8000-000000000000","encryption":"none"}}`
		balancer = `{"tag":"exit","selector":["pool-"],"fallbackTag":"%s"}`
		name     = "sub.example.com:80"
	)
	public, private := []string{"8.8.8.8"}, []string{"10.0.0.7"}
	for _, c := range []struct {
		title        string
		outbounds    string
		balancers    string
		allowPrivate bool
		answers      [][]string
		asked        []string
	}{
		{"dialed here", fmt.Sprintf(here, "exit"), "", false, [][]string{public}, []string{"8.8.8.8:80"}},
		{"dialed here, two answers", fmt.Sprintf(here, "exit"), "", false, [][]string{{"10.0.0.7", "8.8.8.8"}}, []string{"8.8.8.8:80"}},
		{"dialed here, another answer", fmt.Sprintf(here, "exit"), "", false, [][]string{public, private}, nil},
		{"dialed here, private allowed", fmt.Sprintf(here, "exit"), "", true, [][]string{private}, []string{name}},
		{"dialed by a server", fmt.Sprintf(far, "exit"), "", false, [][]string{public}, []string{name}},
		{"balancer of servers", fmt.Sprintf(far, "pool-1") + "," + fmt.Sprintf(here, "direct"), fmt.Sprintf(balancer, ""), false, [][]string{public}, []string{name}},
		{"balancer that may dial here", fmt.Sprintf(far, "pool-1") + "," + fmt.Sprintf(here, "pool-2"), fmt.Sprintf(balancer, ""), false, [][]string{public}, []string{"8.8.8.8:80"}},
		{"balancer that falls back here", fmt.Sprintf(far, "pool-1") + "," + fmt.Sprintf(here, "direct"), fmt.Sprintf(balancer, "direct"), false, [][]string{public}, []string{"8.8.8.8:80"}},
	} {
		t.Run(c.title, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			var host string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				host = r.Host
				_, _ = io.WriteString(w, "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#B")
			}))
			t.Cleanup(provider.Close)
			bridge := startBridge(t, provider.Listener.Addr().String())
			runPinnedCore(t, bridge, c.outbounds, c.balancers)
			answerNames(t, c.answers...)
			sub := &model.OutboundSubscription{Url: "http://sub.example.com/list", AllowPrivate: c.allowPrivate, TagPrefix: "p-"}
			if err := database.GetDB().Create(sub).Error; err != nil {
				t.Fatal(err)
			}

			_, err := (&OutboundSubscriptionService{}).Refresh(sub.Id)
			if asked := bridge.drain(); !slices.Equal(asked, c.asked) {
				t.Fatalf("the bridge was asked for %q, want %q (error: %v)", asked, c.asked, err)
			}
			if c.asked == nil {
				if err == nil || !strings.Contains(err.Error(), "blocked private/internal address") {
					t.Fatalf("Refresh = %v, want the address refused", err)
				}
				return
			}
			if err != nil || host != "sub.example.com" {
				t.Fatalf("Refresh = %v, provider asked as %q; want it asked by name", err, host)
			}
		})
	}
}
