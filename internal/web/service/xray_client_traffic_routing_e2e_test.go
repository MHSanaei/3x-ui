package service

import (
	"fmt"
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
	config := &xray.Config{
		LogConfig: []byte(`{"loglevel":"warning"}`),
		TrafficRoutingTemplate: []byte(`{"rules":[
			{"type":"field","inboundTag":["api"],"outboundTag":"api"},
			{"type":"field","ruleTag":"numeric","user":["regexp:42"],"outboundTag":"numeric"},
			{"type":"field","ruleTag":"vip","user":"regexp:^vip-","outboundTag":"vip"}
		]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"numeric"},{"protocol":"blackhole","tag":"vip"}]`),
		API:             []byte(`{"tag":"api","services":["HandlerService","RoutingService"]}`),
		InboundConfigs: []xray.InboundConfig{
			{Listen: []byte(`"127.0.0.1"`), Port: apiPort, Protocol: "tunnel", Tag: "api", Settings: []byte(`{"rewriteAddress":"127.0.0.1"}`)},
			*inbound.GenXrayRuntimeInboundConfig(),
			{Listen: []byte(`"127.0.0.1"`), Port: freeLoopbackPort(t), Protocol: "socks", Tag: "raw", Settings: []byte(`{"auth":"password","accounts":[{"user":"test42","pass":"placeholder"}]}`)},
			{Listen: []byte(`"127.0.0.1"`), Port: freeLoopbackPort(t), Protocol: "socks", Settings: []byte(`{"auth":"password","accounts":[{"user":"test42","pass":"placeholder"}]}`)},
		},
	}
	config.RouterConfig, _ = xray.ScopeRoutingUsers(config.TrafficRoutingTemplate, config.InboundConfigs)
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
	assertRoute("raw", "test42", "numeric")
	assertRoute(untaggedInbound, "test42", "numeric")
	local := runtime.NewLocal(svc.LocalRuntimeDeps())
	if err := local.AddUser(t.Context(), &inbound, map[string]any{"id": uuid.NewString(), "email": "vip-bob"}); err != nil {
		t.Fatal(err)
	}
	assertRoute("managed", "vip-bob", "vip")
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
}
