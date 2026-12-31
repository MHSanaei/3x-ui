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

// bridgeTo is the core's loopback SOCKS inbound. As the core does, it reports success first; then it drops the
// connection to a dead address, leaves one to a silent address open, and connects any other to target.
type bridgeTo struct {
	target string
	port   int
	dead   []string
	silent []string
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
	_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	if slices.Contains(b.dead, host) {
		return
	}
	if slices.Contains(b.silent, host) {
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	upstream, err := net.Dial("tcp", b.target)
	if err != nil {
		return
	}
	defer upstream.Close()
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

// overrideBalancer leaves the record that OverrideBalancer makes once the core has taken the target.
func overrideBalancer(t *testing.T, tag, target string) {
	t.Helper()
	lock.Lock()
	defer lock.Unlock()
	previous := balancerOverrides
	balancerOverrides = balancerOverrideSet{process: XrayProcess(), targets: map[string]string{tag: target}}
	t.Cleanup(func() {
		lock.Lock()
		defer lock.Unlock()
		balancerOverrides = previous
	})
}

// throughBridge is a subscription fetch through a pinned core; asked and host are what the core and the provider saw.
type throughBridge struct {
	outbounds, balancers, override string
	answers                        [][]string
	dead                           []string
	asked                          []string
	host                           string
}

func (f *throughBridge) refresh(t *testing.T, allowPrivate bool) error {
	t.Helper()
	initDisabledOutboundsDB(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.host = r.Host
		_, _ = io.WriteString(w, "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#B")
	}))
	t.Cleanup(provider.Close)
	bridge := startBridge(t, provider.Listener.Addr().String())
	bridge.dead = f.dead
	runPinnedCore(t, bridge, f.outbounds, f.balancers)
	overrideBalancer(t, "exit", f.override)
	answerNames(t, f.answers...)
	sub := &model.OutboundSubscription{Url: "http://sub.example.com/list", AllowPrivate: allowPrivate, TagPrefix: "p-"}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatal(err)
	}
	_, err := (&OutboundSubscriptionService{}).Refresh(sub.Id)
	f.asked = bridge.drain()
	return err
}

func TestSubscriptionFetchThroughThePanelOutbound(t *testing.T) {
	const (
		here     = `{"protocol":"Freedom","tag":"%s"}`
		far      = `{"protocol":"vless","tag":"%s","settings":{"address":"8.8.4.4","port":443,"id":"00000000-0000-4000-8000-000000000000","encryption":"none"}}`
		balancer = `{"tag":"exit","selector":["pool-"],"fallbackTag":"%s"}`
		rules    = `{"protocol":"Freedom","tag":"%s","settings":{%s}}`
		via      = `{"protocol":"freedom","tag":"exit","streamSettings":{"sockopt":{"dialerProxy":"%s"}}}`
		again    = `{"protocol":"loopback","tag":"exit","settings":{"inboundTag":"again"}}`
		template = `"finalRules":[{"action":"block","ip":["geoip:private"]},{"action":"allow"}]`
		name     = "sub.example.com:80"
		address  = "8.8.8.8:80"
	)
	public, private := []string{"8.8.8.8"}, []string{"10.0.0.7"}
	for _, c := range []struct {
		title        string
		outbounds    string
		balancers    string
		override     string
		allowPrivate bool
		answers      [][]string
		asked        []string
	}{
		{"dialed here", fmt.Sprintf(here, "exit"), "", "", false, [][]string{public}, []string{"8.8.8.8:80"}},
		{"dialed here, two answers", fmt.Sprintf(here, "exit"), "", "", false, [][]string{{"10.0.0.7", "8.8.8.8"}}, []string{"8.8.8.8:80"}},
		{"dialed here, another answer", fmt.Sprintf(here, "exit"), "", "", false, [][]string{public, private}, nil},
		{"dialed here, private allowed", fmt.Sprintf(here, "exit"), "", "", true, [][]string{private}, []string{name}},
		{"dialed here, private allowed, name unknown to this host", fmt.Sprintf(here, "exit"), "", "", true, [][]string{nil}, []string{name}},
		{"dialed by a server", fmt.Sprintf(far, "exit"), "", "", false, [][]string{public}, []string{name}},
		{"balancer of servers", fmt.Sprintf(far, "pool-1") + "," + fmt.Sprintf(here, "direct"), fmt.Sprintf(balancer, ""), "", false, [][]string{public}, []string{name}},
		{"balancer that may dial here", fmt.Sprintf(far, "pool-1") + "," + fmt.Sprintf(here, "pool-2"), fmt.Sprintf(balancer, ""), "", false, [][]string{public}, []string{"8.8.8.8:80"}},
		{"balancer that falls back here", fmt.Sprintf(far, "pool-1") + "," + fmt.Sprintf(here, "direct"), fmt.Sprintf(balancer, "direct"), "", false, [][]string{public}, []string{"8.8.8.8:80"}},
		{"balancer without a fallback, first outbound dials here", fmt.Sprintf(here, "direct") + "," + fmt.Sprintf(far, "pool-1"), fmt.Sprintf(balancer, ""), "", false, [][]string{public}, []string{address}},
		{"balancer without a fallback, first outbound has the rule", fmt.Sprintf(rules, "direct", template) + "," + fmt.Sprintf(far, "pool-1"), fmt.Sprintf(balancer, ""), "", false, [][]string{public}, []string{name}},
		{"balancer sent here", fmt.Sprintf(far, "pool-1") + "," + fmt.Sprintf(here, "direct"), fmt.Sprintf(balancer, ""), "direct", false, [][]string{public}, []string{address}},
		{"balancer sent to a server", fmt.Sprintf(far, "far") + "," + fmt.Sprintf(here, "pool-1"), fmt.Sprintf(balancer, ""), "far", false, [][]string{public}, []string{name}},
		{"own rule", fmt.Sprintf(rules, "exit", template), "", "", false, [][]string{public}, []string{name}},
		{"own rule under the newer key", fmt.Sprintf(rules, "exit", `"firewall":[{"action":"block","network":"udp"},{"action":"Block","network":"tcp,udp","ip":"geoip:private"}]`), "", "", false, [][]string{public}, []string{name}},
		{"newer key without a rule", fmt.Sprintf(rules, "exit", `"firewall":[],`+template), "", "", false, [][]string{public}, []string{address}},
		{"own rule for udp", fmt.Sprintf(rules, "exit", `"finalRules":[{"action":"block","network":"udp","ip":["geoip:private"]}]`), "", "", false, [][]string{public}, []string{address}},
		{"own rule for a port", fmt.Sprintf(rules, "exit", `"finalRules":[{"action":"block","port":"22","ip":["geoip:private"]}]`), "", "", false, [][]string{public}, []string{address}},
		{"own rule for other addresses", fmt.Sprintf(rules, "exit", `"finalRules":[{"action":"block","ip":["geoip:ir"]}]`), "", "", false, [][]string{public}, []string{address}},
		{"own rule after an exception", fmt.Sprintf(rules, "exit", `"finalRules":[{"action":"allow","ip":["10.0.0.0/8"]},{"action":"block","ip":["geoip:private"]}]`), "", "", false, [][]string{public}, []string{address}},
		{"through a server", fmt.Sprintf(via, "far") + "," + fmt.Sprintf(far, "far"), "", "", false, [][]string{public}, []string{name}},
		{"through one that dials here", fmt.Sprintf(via, "direct") + "," + fmt.Sprintf(here, "direct"), "", "", false, [][]string{public}, []string{address}},
		{"through one that is missing", fmt.Sprintf(via, "gone"), "", "", false, [][]string{public}, []string{address}},
		{"routed again, one dials here", again + "," + fmt.Sprintf(far, "far") + "," + fmt.Sprintf(here, "direct"), "", "", false, [][]string{public}, []string{address}},
		{"routed again, none dials here", again + "," + fmt.Sprintf(far, "far") + `,{"protocol":"blackhole","tag":"blocked"}`, "", "", false, [][]string{public}, []string{name}},
	} {
		t.Run(c.title, func(t *testing.T) {
			fetch := throughBridge{outbounds: c.outbounds, balancers: c.balancers, override: c.override, answers: c.answers}
			err := fetch.refresh(t, c.allowPrivate)
			if !slices.Equal(fetch.asked, c.asked) {
				t.Fatalf("the bridge was asked for %q, want %q (error: %v)", fetch.asked, c.asked, err)
			}
			if c.asked == nil {
				if err == nil || !strings.Contains(err.Error(), "blocked private/internal address") {
					t.Fatalf("Refresh = %v, want the address refused", err)
				}
				return
			}
			if err != nil || fetch.host != "sub.example.com" {
				t.Fatalf("Refresh = %v, provider asked as %q; want it asked by name", err, fetch.host)
			}
		})
	}
}

func TestSubscriptionFetchTriesTheAddressesThatTheOutboundWould(t *testing.T) {
	const (
		v4, other, v6 = "8.8.8.8", "8.8.4.4", "2001:4860:4860::8888"
		ask4, ask6    = v4 + ":80", "[" + v6 + "]:80"
	)
	for _, c := range []struct {
		title   string
		exit    string
		answers []string
		dead    []string
		asked   []string
		fails   string
	}{
		{"no strategy", ``, []string{v6, v4}, nil, []string{ask4}, ""},
		{"one address is dead", ``, []string{v4, other}, []string{v4}, []string{ask4, other + ":80"}, ""},
		{"one family is dead", ``, []string{v6, v4}, []string{v4}, []string{ask4, ask6}, ""},
		{"all are dead", ``, []string{v4, other}, []string{v4, other}, []string{ask4, other + ":80"}, "Get sub.example.com"},
		{"IPv6 in the settings", `,"settings":{"domainStrategy":"UseIPv6"}`, []string{v6, v4}, nil, []string{ask6}, ""},
		{"IPv6 and no other", `,"settings":{"domainStrategy":"UseIPv6"}`, []string{v6, v4}, []string{v6}, []string{ask6}, "Get sub.example.com"},
		{"IPv6 for a name without one", `,"settings":{"domainStrategy":"UseIPv6"}`, []string{v4}, nil, []string{ask4}, ""},
		{"forced IPv6 for a name without one", `,"settings":{"domainStrategy":"ForceIPv6"}`, []string{v4}, nil, nil, "no usable address"},
		{"IPv6 before IPv4 in the stream", `,"streamSettings":{"sockopt":{"domainStrategy":"ForceIPv6v4"}}`, []string{v6, v4}, []string{v6}, []string{ask6, ask4}, ""},
		{"the outbound's strategy before the settings", `,"targetStrategy":"UseIPv6","settings":{"domainStrategy":"UseIPv4"}`, []string{v6, v4}, nil, []string{ask6}, ""},
	} {
		t.Run(c.title, func(t *testing.T) {
			fetch := throughBridge{outbounds: `{"protocol":"freedom","tag":"exit"` + c.exit + `}`, answers: [][]string{c.answers}, dead: c.dead}
			err := fetch.refresh(t, false)
			if !slices.Equal(fetch.asked, c.asked) {
				t.Fatalf("the bridge was asked for %q, want %q (error: %v)", fetch.asked, c.asked, err)
			}
			if c.fails == "" && err != nil || c.fails != "" && (err == nil || !strings.Contains(err.Error(), c.fails)) {
				t.Fatalf("Refresh = %v, want %q", err, c.fails)
			}
		})
	}
}

// Of 4.2 seconds the first of two addresses may take 2.1 to answer; the time that its body takes is not limited.
func TestSubscriptionFetchSharesItsTimeBetweenAddresses(t *testing.T) {
	for _, c := range []struct {
		title  string
		silent []string
		pause  time.Duration
		asked  []string
	}{
		{"the first never answers", []string{"8.8.8.8"}, 0, []string{"8.8.8.8:80", "8.8.4.4:80"}},
		{"the first sends slowly", nil, 2300 * time.Millisecond, []string{"8.8.8.8:80"}},
	} {
		t.Run(c.title, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "a")
				w.(http.Flusher).Flush()
				time.Sleep(c.pause)
				_, _ = io.WriteString(w, "b")
			}))
			t.Cleanup(provider.Close)
			bridge := startBridge(t, provider.Listener.Addr().String())
			bridge.silent = c.silent
			runPinnedCore(t, bridge, `{"protocol":"freedom","tag":"exit"}`, "")
			answerNames(t, []string{"8.8.8.8", "8.8.4.4"})

			client := (&OutboundSubscriptionService{}).subscriptionFetchClient(4200*time.Millisecond, false)
			response, err := client.Get("http://sub.example.com/list")
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if body, err := io.ReadAll(response.Body); err != nil || string(body) != "ab" {
				t.Fatalf("body = %q, %v; want all of it", body, err)
			}
			if asked := bridge.drain(); !slices.Equal(asked, c.asked) {
				t.Fatalf("the bridge was asked for %q, want %q", asked, c.asked)
			}
		})
	}
}
