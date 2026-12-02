package service

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestScopedRegexpRoutingMatchesEmailAndHotAddedClients(t *testing.T) {
	binary := os.Getenv("XRAY_E2E_BINARY")
	if binary == "" {
		t.Skip("set XRAY_E2E_BINARY to run the real-core routing test")
	}
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	if err := os.Symlink(binary, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	previous, _ := xrayState.snapshot()
	t.Cleanup(func() { xrayState.replace(previous) })
	apiPort := freeLoopbackPort(t)
	inbound := model.Inbound{
		Id: 42, Port: freeLoopbackPort(t), Tag: "managed", Listen: "127.0.0.1", Protocol: model.VLESS,
		Settings: fmt.Sprintf(`{"decryption":"none","clients":[{"id":%q,"email":"alice"}]}`, uuid.NewString()),
	}
	scopedRelayPort := freeLoopbackPort(t)
	scopedRelayUser := xray.ScopedRelayEmail(73, "relay-ok-scoped")
	rawRelayPort := freeLoopbackPort(t)
	const rawRelayUser = "relay-ok-raw"
	config := &xray.Config{
		LogConfig: []byte(`{"loglevel":"warning"}`),
		TrafficRoutingTemplate: []byte(`{"rules":[
			{"type":"field","inboundTag":["api"],"outboundTag":"api"},
			{"type":"field","inboundTag":["scoped-relay"],"outboundTag":"loop-tagged"},
			{"type":"field","inboundTag":["raw-relay"],"outboundTag":"loop-untagged"},
			{"type":"field","ruleTag":"numeric","user":["regexp:42"],"outboundTag":"numeric"},
			{"type":"field","inboundTag":["second-pass"],"user":"regexp:^relay-ok-scoped$","outboundTag":"direct"},
			{"type":"field","user":"regexp:^relay-ok-raw$","outboundTag":"direct"},
			{"type":"field","inboundTag":["managed"],"user":["vip-exact-exception"],"outboundTag":"direct"},
			{"type":"field","inboundTag":["managed"],"user":"regexp:^only-managed-","outboundTag":"vip"},
			{"type":"field","ruleTag":"vip","user":"regexp:^vip-","outboundTag":"vip"}
		]}`),
		OutboundConfigs: []byte(`[
			{"protocol":"blackhole","tag":"numeric"}, {"protocol":"freedom","tag":"direct"}, {"protocol":"blackhole","tag":"vip"},
			{"protocol":"loopback","tag":"loop-tagged","settings":{"inboundTag":"second-pass"}},
			{"protocol":"loopback","tag":"loop-untagged","settings":{}}
		]`),
		API: []byte(`{"tag":"api","services":["HandlerService","RoutingService"]}`),
		InboundConfigs: []xray.InboundConfig{
			{Listen: []byte(`"127.0.0.1"`), Port: apiPort, Protocol: "tunnel", Tag: "api", Settings: []byte(`{"rewriteAddress":"127.0.0.1"}`)},
			*inbound.GenXrayRuntimeInboundConfig(),
			{Listen: []byte(`"127.0.0.1"`), Port: freeLoopbackPort(t), Protocol: "socks", Tag: "raw", Settings: []byte(`{"auth":"password","accounts":[{"user":"test42","pass":"placeholder"}]}`)},
			{Listen: []byte(`"127.0.0.1"`), Port: freeLoopbackPort(t), Protocol: "socks", Settings: []byte(`{"auth":"password","accounts":[{"user":"test42","pass":"placeholder"}]}`)},
			{Listen: []byte(`"127.0.0.1"`), Port: scopedRelayPort, Protocol: "socks", Tag: "scoped-relay", TrafficInboundID: 73,
				Settings: []byte(fmt.Sprintf(`{"auth":"password","accounts":[{"user":%q,"pass":"placeholder"}]}`, scopedRelayUser))},
			{Listen: []byte(`"127.0.0.1"`), Port: rawRelayPort, Protocol: "socks", Tag: "raw-relay",
				Settings: []byte(fmt.Sprintf(`{"auth":"password","users":[{"user":%q,"pass":"placeholder"}]}`, rawRelayUser))},
		},
	}
	config.ScopeTrafficRouting(config.TrafficRoutingTemplate)
	untaggedInbound := config.InboundConfigs[3].Tag
	if untaggedInbound == "" {
		t.Fatal("untagged inbound cannot match the core's inboundTag condition")
	}
	process := xray.NewTestProcess(config, filepath.Join(dir, "xray.json"))
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Stop() })
	xrayState.replace(process)
	svc := &XrayService{}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := svc.TestRoute(xray.RouteTestRequest{InboundTag: "raw", Email: "test42"})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Xray routing API did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	assertRoute := func(tag, email, outbound string) {
		t.Helper()
		route, err := svc.TestRoute(xray.RouteTestRequest{InboundTag: tag, Email: email})
		if err != nil || route.OutboundTag != outbound || route.Matched != (outbound != "") {
			t.Fatalf("route for %s on %s = %+v, want %q: %v", email, tag, route, outbound, err)
		}
	}
	assertRoute("managed", "alice", "")
	assertRoute("managed", "vip-not-added", "vip")
	assertRoute("managed", "only-managed-new", "vip")
	assertRoute("raw", "only-managed-new", "")
	assertRoute("managed", "vip-exact-exception", "direct")
	assertRoute("raw", "vip-exact-exception", "vip")
	assertRoute("raw", "test42", "numeric")
	assertRoute(untaggedInbound, "test42", "numeric")
	assertRoute("second-pass", xray.ScopedClientEmail(inbound.Id, "alice"), "")
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "routed through loopback")
	}))
	t.Cleanup(echo.Close)
	for port, user := range map[int]string{scopedRelayPort: scopedRelayUser, rawRelayPort: rawRelayUser} {
		proxy := &url.URL{Scheme: "socks5", Host: fmt.Sprintf("127.0.0.1:%d", port), User: url.UserPassword(user, "placeholder")}
		transport := &http.Transport{Proxy: http.ProxyURL(proxy)}
		t.Cleanup(transport.CloseIdleConnections)
		client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
		response, err := client.Get(echo.URL)
		if err != nil {
			t.Fatalf("SOCKS relay %d did not route through loopback: %v", port, err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || string(body) != "routed through loopback" {
			t.Fatalf("response through relay %d = %q: %v", port, body, err)
		}
	}
	local := runtime.NewLocal(svc.LocalRuntimeDeps())
	if err := local.AddUser(t.Context(), &inbound, map[string]any{"id": uuid.NewString(), "email": "vip-bob"}); err != nil {
		t.Fatal(err)
	}
	assertRoute("managed", "vip-bob", "vip")
	assertRoute("second-pass", xray.ScopedClientEmail(inbound.Id, "vip-bob"), "vip")
	assertRoute("raw", "vip-unscoped", "vip")
	assertRoute("", "vip-probe", "vip")
	assertRoute("managed", "alice", "")
	newInbound := model.Inbound{
		Id: 51, Port: freeLoopbackPort(t), Tag: "new-managed", Listen: "127.0.0.1", Protocol: model.VLESS,
		Settings: fmt.Sprintf(`{"decryption":"none","clients":[{"id":%q,"email":"vip-zara"}]}`, uuid.NewString()),
	}
	if err := local.AddInbound(t.Context(), &newInbound); err != nil {
		t.Fatal(err)
	}
	assertRoute("new-managed", "vip-zara", "vip")

	retryInbound := model.Inbound{
		Id: 52, Port: freeLoopbackPort(t), Tag: "retry-managed", Listen: "127.0.0.1", Protocol: model.VLESS,
		Settings: fmt.Sprintf(`{"decryption":"none","clients":[{"id":%q,"email":"plain"}]}`, uuid.NewString()),
	}
	previousConfig := process.GetConfig()
	startFailure := errors.New("test: temporary bind failure")
	change := runtime.TrafficRoutingChange{Inbound: retryInbound.GenXrayRuntimeInboundConfig()}
	var api xray.XrayAPI
	if err := api.Init(apiPort); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	if err := svc.applyWithTrafficRouting(&api, change, func() error { return startFailure }); !errors.Is(err, startFailure) {
		t.Fatalf("temporary startup error = %v", err)
	}
	if process.GetConfig() != previousConfig {
		t.Fatal("failed inbound was recorded in the running config")
	}
	if err := local.AddInbound(t.Context(), &retryInbound); err != nil {
		t.Fatalf("retry after temporary startup error: %v", err)
	}
}
