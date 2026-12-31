package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	allowAll  = `"settings":{"finalRules":[{"action":"allow"}]}`
	directOut = `{"protocol":"freedom","tag":"direct",` + allowAll + `}`
	proxyOn   = `{"protocol":"freedom","tag":"proxy",` + allowAll + `}`
	proxyOff  = `{"protocol":"freedom","tag":"proxy","enabled":false,` + allowAll + `}`
)

// egressTarget counts what reaches it, so a refused request can be told from a failed one.
func egressTarget(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
	}))
	t.Cleanup(server.Close)
	return server.URL, &hits
}

func storeTemplate(t *testing.T, outbounds, balancers string) {
	t.Helper()
	storeTemplateOnPort(t, 62789, outbounds, balancers)
}

func storeTemplateOnPort(t *testing.T, apiPort int, outbounds, balancers string) {
	t.Helper()
	cfg := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(xrayTemplateConfig), &cfg); err != nil {
		t.Fatalf("parse default template: %v", err)
	}
	delete(cfg, "metrics")
	cfg["inbounds"] = fmt.Appendf(nil, `[{"listen":"127.0.0.1","port":%d,"protocol":"tunnel","settings":{"rewriteAddress":"127.0.0.1"},"tag":"api"}]`, apiPort)
	cfg["outbounds"] = json.RawMessage("[" + outbounds + "]")
	cfg["routing"] = json.RawMessage(`{"domainStrategy":"AsIs","rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}],"balancers":[` + balancers + `]}`)
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", string(raw)); err != nil {
		t.Fatalf("store template: %v", err)
	}
}

func egressNode(t *testing.T, target, tag string) *model.Node {
	t.Helper()
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	node := &model.Node{
		Name: "tokyo", Scheme: "http", Address: parsed.Hostname(), Port: port, BasePath: "/",
		AllowPrivateAddress: true, ApiToken: "token", OutboundTag: tag,
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := (&NodeService{}).SetEnable(node.Id, true); err != nil {
		t.Fatalf("enable node: %v", err)
	}
	return node
}

// pinnedRequests are the panel's ways to reach something through a pinned outbound.
func pinnedRequests(target string, node *model.Node, manager *runtime.Manager) map[string]func() error {
	get := func(client *http.Client) error {
		resp, err := client.Get(target)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
	return map[string]func() error{
		"panel request": func() error {
			return get((&SettingService{}).NewProxiedHTTPClient(5 * time.Second))
		},
		"node probe": func() error {
			_, err := (&NodeService{}).Probe(context.Background(), node)
			return err
		},
		"node probe through a temporary bridge": func() error {
			_, err := (&NodeService{}).ProbeCandidate(context.Background(), node)
			return err
		},
		"node inbound list": func() error {
			_, err := (&NodeService{}).GetRemoteInboundOptions(context.Background(), node)
			return err
		},
		"node remote": func() error {
			rt, err := manager.RuntimeFor(&node.Id)
			if err != nil {
				return err
			}
			_, err = rt.(*runtime.Remote).ListInboundOptions(context.Background())
			return err
		},
	}
}

func useEgressManager(t *testing.T) *runtime.Manager {
	t.Helper()
	manager := runtime.NewManager(runtime.LocalDeps{})
	manager.SetNodeEgressResolver(&SettingService{})
	previous := runtime.GetManager()
	runtime.SetManager(manager)
	t.Cleanup(func() { runtime.SetManager(previous) })
	return manager
}

func wantRefused(t *testing.T, when string, requests map[string]func() error, hits *atomic.Int64) {
	t.Helper()
	for name, request := range requests {
		before := hits.Load()
		if err := request(); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%s: %s = %v, want a refusal", when, name, err)
		}
		if got := hits.Load() - before; got != 0 {
			t.Errorf("%s: %s reached the destination %d times", when, name, got)
		}
	}
}

func wantArrives(t *testing.T, when string, requests map[string]func() error, hits *atomic.Int64) {
	t.Helper()
	for name, request := range requests {
		before := hits.Load()
		err := request()
		if hits.Load() == before {
			t.Errorf("%s: %s never reached the destination: %v", when, name, err)
		}
	}
}

func TestPinToLostTargetIsNeverDialedDirectly(t *testing.T) {
	tests := []struct {
		name, outbounds, balancers, pin string
	}{
		{name: "disabled outbound", outbounds: directOut + "," + proxyOff, pin: "proxy"},
		{name: "disabled outbound with a case-folded tag", outbounds: directOut + "," + strings.Replace(proxyOff, `"tag":"proxy"`, `"tag":"other","Tag":"proxy"`, 1), pin: "proxy"},
		{
			name:      "outbound chained through it",
			outbounds: directOut + "," + proxyOff + `,{"protocol":"freedom","tag":"exit","streamSettings":{"sockopt":{"dialerProxy":"proxy"}}}`,
			pin:       "exit",
		},
		{
			name:      "balancer sharing its tag with a running outbound",
			outbounds: directOut + "," + proxyOff,
			balancers: `{"tag":"direct","selector":["proxy"]}`,
			pin:       "direct",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			target, hits := egressTarget(t)
			manager := useEgressManager(t)
			storeTemplate(t, tt.outbounds, tt.balancers)
			if err := (&SettingService{}).SetPanelOutbound(tt.pin); err != nil {
				t.Fatalf("pin panel: %v", err)
			}
			node := egressNode(t, target, tt.pin)
			requests := pinnedRequests(target, node, manager)
			wantRefused(t, "core stopped", requests, hits)

			telegram := &model.Inbound{
				Enable: true, Port: 23452, Protocol: model.MTProto, Tag: "telegram",
				Settings: fmt.Sprintf(`{"routeThroughXray":true,"routeXrayPort":50123,"outboundTag":%q}`, tt.pin),
			}
			if err := database.GetDB().Create(telegram).Error; err != nil {
				t.Fatalf("create MTProto inbound: %v", err)
			}
			cfg, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatalf("GetXrayConfig: %v", err)
			}
			for _, bridge := range []string{PanelEgressInboundTag, NodeEgressInboundTag(node.Id), telegram.Tag} {
				if slices.ContainsFunc(cfg.InboundConfigs, func(in xray.InboundConfig) bool { return in.Tag == bridge }) {
					t.Errorf("the config still opens the %q bridge", bridge)
				}
			}

			storeTemplate(t, directOut+","+strings.ReplaceAll(tt.outbounds, `"enabled":false,`, ""), tt.balancers)
			wantArrives(t, "enabled again", map[string]func() error{"panel request": requests["panel request"]}, hits)
		})
	}
}

// The panel's own requests go on without the core, or nothing could repair it. A node would see this server's
// address, token and all, whenever the core restarts.
func TestNodeBehindAnOutboundWaitsForTheCore(t *testing.T) {
	initDisabledOutboundsDB(t)
	target, hits := egressTarget(t)
	manager := useEgressManager(t)
	storeTemplate(t, directOut+","+proxyOn, "")
	if err := (&SettingService{}).SetPanelOutbound("proxy"); err != nil {
		t.Fatal(err)
	}
	node := egressNode(t, target, "proxy")
	requests := pinnedRequests(target, node, manager)
	requests["certificate of the node"] = func() error {
		overTLS := *node
		overTLS.Scheme = "https"
		_, err := (&NodeService{}).FetchCertFingerprint(t.Context(), &overTLS)
		return err
	}
	wantArrives(t, "core stopped", map[string]func() error{"panel request": requests["panel request"]}, hits)
	delete(requests, "panel request")
	wantRefused(t, "core stopped", requests, hits)
	for name, request := range requests {
		if err := request(); !errors.Is(err, ErrNodeEgressDown) {
			t.Errorf("%s = %v, which does not say that it is the core here", name, err)
		}
	}
}

func TestLiveBalancerRetainsItsPinWhenSameNameOutboundIsDisabled(t *testing.T) {
	initDisabledOutboundsDB(t)
	const cfg = `{"outbounds":[` + directOut + `,` + proxyOff + `],"routing":{
		"Balancers":[{"Tag":"proxy","Selector":["direct"]}],
		"Rules":[{"ruleTag":"via-outbound","OutboundTag":"proxy","port":"443"},
			{"ruleTag":"via-balancer","BalancerTag":"proxy","port":"80"}]}}`
	storeTemplate(t, directOut+","+proxyOn, `{"tag":"proxy","selector":["direct"]}`)
	if err := (&SettingService{}).SetPanelOutbound("proxy"); err != nil {
		t.Fatal(err)
	}
	if err := (&XraySettingService{}).SaveXraySetting(cfg); err != nil {
		t.Fatalf("disabling only the same-name outbound broke the live balancer pin: %v", err)
	}
	// A restored template can retain case-folded fields verbatim.
	got := buildTargets(t, cfg)
	if !slices.Equal(got.outbounds, []string{"direct"}) || !slices.Equal(got.balancers, []string{"proxy"}) ||
		slices.Contains(got.rules, "via-outbound") || !slices.Contains(got.rules, "via-balancer") {
		t.Fatalf("incorrect projected targets: %+v", got)
	}
	if err := refuseLostEgress("proxy"); err != nil {
		t.Fatalf("the surviving balancer was refused: %v", err)
	}
	generated, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if generated.LostTargets["proxy"] || !strings.Contains(string(generated.RouterConfig), `"balancerTag":"proxy"`) ||
		!slices.ContainsFunc(generated.InboundConfigs, func(in xray.InboundConfig) bool { return in.Tag == PanelEgressInboundTag }) {
		t.Fatalf("injected egress did not keep the live balancer: %s", generated.RouterConfig)
	}
}

func TestDisabledCaseFoldedTagStaysReservedForSubscriptionMerge(t *testing.T) {
	initDisabledOutboundsDB(t)
	const switched = `{"protocol":"freedom","Tag":"proxy","enabled":false}`
	const chain = `{"protocol":"freedom","Tag":"exit","streamSettings":{"sockopt":{"DialerProxy":"proxy"}}}`
	sub := &model.OutboundSubscription{
		Url: "https://provider.example/sub", Enabled: true,
		LastFetchedOutbounds: `[{"protocol":"freedom","tag":"proxy",` + allowAll + `}]`,
	}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatal(err)
	}
	template := `{"outbounds":[` + directOut + "," + switched + "," + chain + `],"routing":{
		"rules":[{"ruleTag":"chain","OutboundTag":"exit","port":"443"}]}}`
	got := buildTargets(t, template)
	if !slices.Equal(got.outbounds, []string{"direct", "proxy-1"}) || slices.Contains(got.rules, "chain") {
		t.Fatalf("a subscription took over a disabled tag or left a broken chain: %+v", got)
	}
	for _, tag := range []string{"proxy", "exit"} {
		if err := refuseLostEgress(tag); err == nil {
			t.Errorf("lost pin %q was not refused", tag)
		}
	}
}

func TestPinnedEgressUsesLiveSharedTagBalancerOnARealCore(t *testing.T) {
	if os.Getenv("XRAY_E2E_BINARY") == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray built from go.mod's xray-core")
	}
	prepareV6OnlyE2E(t)
	answering := func(name string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(name))
		}))
		t.Cleanup(server.Close)
		return server
	}
	destination, member := answering("destination"), answering("selected")
	selected := strings.Replace(`{"protocol":"freedom","tag":"selected",`+allowAll+`}`,
		`"settings":{`, `"settings":{"redirect":"`+member.Listener.Addr().String()+`",`, 1)
	const pool = `{"Tag":"proxy","Selector":["selected"]}`
	const disabled = `{"protocol":"freedom","Tag":"proxy","enabled":false,` + allowAll + `}`
	storeTemplateOnPort(t, freeLoopbackPort(t), directOut+","+selected+","+disabled, pool)
	if err := (&SettingService{}).SetPanelOutbound("proxy"); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatalf("start the pinned core: %v", err)
	}
	waitForBridge(t, destination.URL)
	resp, err := (&SettingService{}).NewProxiedHTTPClient(5 * time.Second).Get(destination.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "selected" {
		t.Fatalf("the request reached %q, %v; want what the balancer's member redirects to", body, err)
	}
}

func TestUnpinnedRequestsIgnoreADisabledOutbound(t *testing.T) {
	initDisabledOutboundsDB(t)
	target, hits := egressTarget(t)
	manager := useEgressManager(t)
	storeTemplate(t, directOut+","+proxyOff, "")
	wantArrives(t, "no pin", pinnedRequests(target, egressNode(t, target, ""), manager), hits)
}

// The running core is behind the stored template between a save and its apply, in both directions.
func TestPinnedEgressAcrossSaveAndApplyOnARealCore(t *testing.T) {
	for _, name := range []string{"tag", "Tag"} {
		t.Run(name, func(t *testing.T) {
			rewrite := func(outbound string) string {
				return strings.Replace(outbound, `"tag":"proxy"`, strconv.Quote(name)+`:"proxy"`, 1)
			}
			testPinnedEgressAcrossSaveAndApply(t, rewrite(proxyOn), rewrite(proxyOff))
		})
	}
}

func testPinnedEgressAcrossSaveAndApply(t *testing.T, proxyOn, proxyOff string) {
	t.Helper()
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray built from go.mod's xray-core (go build github.com/xtls/xray-core/main)")
	}
	initDisabledOutboundsDB(t)
	binDir := t.TempDir()
	if err := os.Symlink(bin, filepath.Join(binDir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_BIN_FOLDER", binDir)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	target, hits := egressTarget(t)
	manager := useEgressManager(t)
	service := &XrayService{}
	t.Cleanup(func() { _ = service.StopXray() })

	apply := func(when string) {
		t.Helper()
		if err := service.RestartXray(true); err != nil {
			t.Fatalf("%s: restart xray: %v", when, err)
		}
	}
	// The outbound that is always off keeps the generated config identical once "proxy" is deleted.
	extra := `,{"protocol":"freedom","tag":"_egress_closed_",` + allowAll + `},{"protocol":"freedom","tag":"spare","enabled":false}`
	apiPort := freeLoopbackPort(t)
	store := func(outbounds string) {
		t.Helper()
		storeTemplateOnPort(t, apiPort, outbounds+extra, "")
	}
	store(directOut + "," + proxyOff)
	apply("disabled, before any pin")
	if err := (&SettingService{}).SetPanelOutbound("proxy"); err != nil {
		t.Fatalf("pin panel: %v", err)
	}
	node := egressNode(t, target, "proxy")
	requests := pinnedRequests(target, node, manager)
	wantRefused(t, "pinned, not applied", requests, hits)
	apply("pinned")
	wantRefused(t, "pinned and applied", requests, hits)

	store(directOut + "," + proxyOn)
	wantRefused(t, "enabled, not applied", requests, hits)
	apply("enabled")
	waitForBridge(t, target)
	wantArrives(t, "enabled and applied", requests, hits)

	store(directOut + "," + proxyOff)
	wantRefused(t, "disabled again, not applied", requests, hits)
	apply("disabled again")
	nodes, save := &NodeService{}, (&XraySettingService{}).SaveXraySetting
	if err := nodes.SetEnable(node.Id, false); err != nil {
		t.Fatalf("disable node: %v", err)
	}
	stored, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	withoutProxy := strings.Replace(stored, proxyOff+",", "", 1)
	if withoutProxy == stored {
		t.Fatalf("no proxy to delete in %s", stored)
	}
	if err := save(withoutProxy); err == nil || !strings.Contains(err.Error(), "the panel's own traffic") {
		t.Fatalf("deleting the pinned outbound = %v, want the panel pin named", err)
	}
	if err := (&SettingService{}).SetPanelOutbound("direct"); err != nil {
		t.Fatalf("move panel pin: %v", err)
	}
	if err := save(withoutProxy); err == nil || !strings.Contains(err.Error(), `node "tokyo"`) {
		t.Fatalf("deleting the pinned outbound = %v, want the disabled node named", err)
	}
	if err := nodes.SetEnable(node.Id, true); err != nil {
		t.Fatalf("enable node: %v", err)
	}
	apply("deletion refused")
	wantRefused(t, "node enabled after the refused deletion", map[string]func() error{
		"node probe": requests["node probe"], "node inbound list": requests["node inbound list"], "node remote": requests["node remote"],
	}, hits)
	if err := database.GetDB().Model(node).Update("outbound_tag", "direct").Error; err != nil {
		t.Fatalf("move node pin: %v", err)
	}
	if err := save(withoutProxy); err != nil {
		t.Fatalf("still refused with every pin moved: %v", err)
	}
	if err := database.GetDB().Model(node).Update("outbound_tag", "proxy").Error; err != nil {
		t.Fatal(err)
	}
	if err := (&SettingService{}).SetPanelOutbound("proxy"); err != nil {
		t.Fatal(err)
	}

	store(directOut + "," + proxyOff)
	if err := service.StopXray(); err != nil {
		t.Fatalf("stop xray: %v", err)
	}
	wantRefused(t, "core stopped", requests, hits)
}

func waitForBridge(t *testing.T, target string) {
	t.Helper()
	var err error
	for range 50 {
		var resp *http.Response
		if resp, err = (&SettingService{}).NewProxiedHTTPClient(2 * time.Second).Get(target); err == nil {
			_ = resp.Body.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the panel bridge never came up: %v", err)
}

func TestLostTargetsFollowASubscriptionChange(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut+","+proxyOff, `{"tag":"pool","selector":["proxy","sub-"]}`)
	sub := &model.OutboundSubscription{
		Url: "https://provider.example/sub", TagPrefix: "sub-", Enabled: true,
		LastFetchedOutbounds: `[{"protocol":"freedom","tag":"sub-1"}]`,
	}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	if err := refuseLostEgress("pool"); err != nil {
		t.Fatalf("a balancer with a subscription member is refused: %v", err)
	}
	if err := database.GetDB().Model(sub).Update("last_fetched_outbounds", "[]").Error; err != nil {
		t.Fatalf("empty subscription: %v", err)
	}
	(&XrayService{}).SetToNeedRestart()
	t.Cleanup(func() { (&XrayService{}).IsNeedRestartAndSetFalse() })
	if err := refuseLostEgress("pool"); err == nil {
		t.Fatal("the balancer lost its last member, but its pin is not refused")
	}
}

func TestConfigWithoutAnyOutboundIsNotBuilt(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, proxyOff, "")
	sub := &model.OutboundSubscription{
		Url: "https://provider.example/sub", TagPrefix: "sub-", Enabled: true,
		LastFetchedOutbounds: `[{"protocol":"freedom","tag":"sub-1"}]`,
	}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	service := &XrayService{}
	for _, step := range []struct {
		stored  string
		wantErr error
	}{
		{sub.LastFetchedOutbounds, nil},
		{"[]", errNoOutboundLeft},
		{sub.LastFetchedOutbounds, nil},
	} {
		if err := database.GetDB().Model(sub).Update("last_fetched_outbounds", step.stored).Error; err != nil {
			t.Fatalf("store fetched outbounds: %v", err)
		}
		if _, err := service.GetXrayConfig(); fmt.Sprint(err) != fmt.Sprint(step.wantErr) {
			t.Errorf("with fetched outbounds %s: err = %v, want %v", step.stored, err, step.wantErr)
		}
	}
}

// Reading the certificate directly would show this server's address to a node the operator
// reaches only through an outbound, and could pin a certificate only this path sees.
func TestCertificateIsNotReadPastALostOutbound(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut+","+proxyOff, "")
	var reached atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	t.Cleanup(server.Close)
	node := certificateNode(t, server.URL)
	node.OutboundTag = "proxy"

	fingerprint, err := (&NodeService{}).FetchCertFingerprint(t.Context(), node)
	if err == nil || fingerprint != "" || reached.Load() != 0 {
		t.Fatalf("fingerprint = %q, error = %v, direct requests = %d; want a refusal and no request", fingerprint, err, reached.Load())
	}
}

func TestCertificateIsReadThroughTheProxy(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	var tunnels atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tunnels.Add(1)
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		client, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(client, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(upstream, client); upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); client.Close() }()
	}))
	t.Cleanup(proxy.Close)

	got, err := fetchCertFingerprint(t.Context(), certificateNode(t, server.URL), proxy.URL)
	sum := sha256.Sum256(server.Certificate().Raw)
	if want := base64.StdEncoding.EncodeToString(sum[:]); err != nil || got != want || tunnels.Load() != 1 {
		t.Fatalf("fingerprint = %q (error %v) over %d tunnels, want %q over 1", got, err, tunnels.Load(), want)
	}
}

func certificateNode(t *testing.T, address string) *model.Node {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return &model.Node{Scheme: "https", Address: u.Hostname(), Port: port, AllowPrivateAddress: true}
}
