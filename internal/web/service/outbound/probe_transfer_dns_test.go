package outbound

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestTransferDNSDoesNotGiveTheSOCKSClientADirectRoute(t *testing.T) {
	var cfg *xray.Config
	withStubProcess(t, func(c *xray.Config, _ string) batchProcess {
		cfg = c
		return &stubProcess{cfg: c, startErr: io.ErrUnexpectedEOF}
	})
	const tag = "transfer-dns"
	outbounds := []any{map[string]any{"protocol": "socks", "tag": tag}}
	dns := json_util.RawMessage(`{"tag":"test-in-0","servers":["192.0.2.1",{"address":"192.0.2.2","tag":"test-in-0"}]}`)
	ProbeTransfers(t.Context(), []string{tag}, outbounds, dns)
	if cfg == nil {
		t.Fatal("no scheduled batch")
	}
	var parsed struct {
		DNS struct {
			Tag     string
			Servers []json.RawMessage
		}
		Outbounds []struct{ Tag, Protocol string }
		Routing   struct {
			Rules []struct {
				InboundTag  []string
				OutboundTag string
			}
		}
	}
	if err := json.Unmarshal([]byte(mustJSON(t, cfg)), &parsed); err != nil {
		t.Fatal(err)
	}
	var server struct{ Tag string }
	if len(parsed.DNS.Servers) != 2 || json.Unmarshal(parsed.DNS.Servers[1], &server) != nil {
		t.Fatalf("resolver list changed: %s", cfg.DNSConfig)
	}
	if len(parsed.Outbounds) == 0 || parsed.Outbounds[0].Protocol != "blackhole" {
		t.Fatal("unmatched traffic no longer blocked")
	}
	protocols := map[string]string{}
	for _, out := range parsed.Outbounds {
		if _, duplicate := protocols[out.Tag]; duplicate {
			t.Fatalf("duplicate outbound %q", out.Tag)
		}
		protocols[out.Tag] = out.Protocol
	}
	routes := map[string]string{}
	for _, rule := range parsed.Routing.Rules {
		if len(rule.InboundTag) == 0 {
			t.Fatal("unrestricted route")
		}
		for _, in := range rule.InboundTag {
			routes[in] = rule.OutboundTag
		}
	}
	if got := routes[cfg.InboundConfigs[0].Tag]; got != tag || protocols[got] != "socks" {
		t.Fatalf("SOCKS route = %q, want %q", got, tag)
	}
	if server.Tag == "" {
		server.Tag = parsed.DNS.Tag
	}
	for _, name := range []string{parsed.DNS.Tag, server.Tag} {
		if name == "" || protocols[routes[name]] != "freedom" {
			t.Fatalf("DNS tag %q has no dedicated resolver route: %s", name, cfg.RouterConfig)
		}
	}
}

func TestTransferBatchReportsCoreExitAfterReadiness(t *testing.T) {
	var proc *stubProcess
	withStubProcess(t, func(cfg *xray.Config, _ string) batchProcess {
		proc = &stubProcess{cfg: cfg}
		return proc
	})
	item := &httpBatchItem{tag: "edge", outbound: map[string]any{"tag": "edge", "protocol": "socks"}, result: &TestOutboundResult{}}
	_, err := new(OutboundService).runProbeBatch([]*httpBatchItem{item}, nil, nil, true, func(*httpBatchItem, int, *url.Userinfo) { _ = proc.Stop() })
	if !errors.Is(err, ErrTransferCoreExited) {
		t.Fatalf("unexpected result after tester exit: %v", err)
	}
}

func TestTransferResolvesProxyThroughPanelDNSWithRealXray(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run the local DNS and SOCKS test")
	}
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	if err := os.Symlink(bin, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	dns, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	var resolved atomic.Bool
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := dns.ReadFrom(buf)
			if err != nil {
				return
			}
			var query dnsmessage.Message
			if query.Unpack(buf[:n]) != nil || len(query.Questions) != 1 {
				continue
			}
			q := query.Questions[0]
			if q.Name.String() != "relay.invalid." || q.Type != dnsmessage.TypeA {
				continue
			}
			resolved.Store(true)
			query.Response = true
			query.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 10},
				Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
			}}
			if answer, err := query.Pack(); err == nil {
				_, _ = dns.WriteTo(answer, addr)
			}
		}
	}()
	upstream, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	go serveStubSocks(upstream)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer target.Close()
	for _, tag := range []string{"", "test-in-0"} {
		t.Run("server tag="+tag, func(t *testing.T) {
			resolved.Store(false)
			resolver := json_util.RawMessage(fmt.Sprintf(`{"servers":[{"address":"127.0.0.1","port":%d,"tag":%q}],"queryStrategy":"UseIPv4"}`, dns.LocalAddr().(*net.UDPAddr).Port, tag))
			item := &httpBatchItem{tag: "edge", result: &TestOutboundResult{}}
			outbounds := []any{map[string]any{"protocol": "blackhole"}, map[string]any{
				"tag": item.tag, "protocol": "socks",
				"settings":       map[string]any{"address": "relay.invalid", "port": upstream.Addr().(*net.TCPAddr).Port},
				"streamSettings": map[string]any{"sockopt": map[string]any{"domainStrategy": "ForceIPv4"}},
			}}
			_, err := new(OutboundService).runProbeBatch([]*httpBatchItem{item}, outbounds, probeDNS(resolver), true, func(it *httpBatchItem, port int, auth *url.Userinfo) {
				probeThroughSocks(port, target.URL, 2*time.Second, true, it.result, auth)
			})
			if err != nil || !resolved.Load() || item.result.HTTPStatus != http.StatusNoContent {
				t.Fatalf("proxy lookup observed=%v, error %v, result %+v", resolved.Load(), err, item.result)
			}
		})
	}
}
