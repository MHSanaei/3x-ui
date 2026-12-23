package service

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// prepareV6OnlyE2E installs the pinned core and a minimal API template for restart checks.
func prepareV6OnlyE2E(t *testing.T) *gorm.DB {
	t.Helper()
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to run real-core V6Only bind checks")
	}
	db := initTrafficTestDB(t)
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(bin, filepath.Join(dir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	before, beforeResult := xrayState.snapshot()
	isStopped := isManuallyStopped.Load()
	t.Cleanup(func() {
		if core := currentXrayProcess(); core != nil && core != before {
			_ = core.Stop()
		}
		xrayState.mu.Lock()
		xrayState.process, xrayState.result = before, beforeResult
		xrayState.mu.Unlock()
		isManuallyStopped.Store(isStopped)
	})
	config := fmt.Sprintf(`{
		"log":{"loglevel":"warning"},
		"api":{"tag":"api","services":["HandlerService","StatsService"]},
		"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"tunnel","tag":"api","settings":{"rewriteAddress":"127.0.0.1"}}],
		"outbounds":[{"protocol":"freedom","tag":"direct","settings":{}}],
		"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},
		"stats":{}
	}`, freeLoopbackPort(t))
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", config); err != nil {
		t.Fatal(err)
	}
	return db
}

// The pinned core, not a fake, decides whether a V6Only pair is bindable and
// must not replace the healthy core when the option stops taking effect.
func TestXrayE2EV6OnlyPairRefusesIneffectiveBeforeReplacingHealthyCore(t *testing.T) {
	db := prepareV6OnlyE2E(t)
	requireCoreV6OnlySupport(t, transportTCP)
	if err := effectiveV6Only([]byte(`{"network":"tcp","sockopt":{"v6only":true}}`), "::", transportTCP); err != nil {
		t.Fatalf("pinned core did not make sockopt.v6only effective: %v", err)
	}
	if err := effectiveV6Only([]byte(unavailableCongestionStream), "::", transportTCP); err == nil {
		t.Skipf("pinned core applies sockopt.v6only despite unavailable congestion on %s", runtime.GOOS)
	}
	port := freeLoopbackPort(t)
	seedInboundConflict(t, "v6-only", "::", port, model.VLESS,
		`{"network":"tcp","sockopt":{"v6only":true}}`, `{"clients":[],"decryption":"none"}`)
	seedInboundConflict(t, "v4-only", "127.0.0.1", port, model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)

	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatalf("start the pinned core with a supported V6Only pair: %v", err)
	}
	first := currentXrayProcess()
	if first == nil || !first.IsRunning() {
		t.Fatal("the pinned core did not start for the supported V6Only pair")
	}
	if err := verifyPostMoveCore(t.Context(), first); err != nil {
		t.Fatalf("verify the supported V6Only core: %v", err)
	}
	for _, address := range []string{
		fmt.Sprintf("127.0.0.1:%d", port),
		fmt.Sprintf("[::1]:%d", port),
	} {
		conn, err := net.DialTimeout("tcp", address, 2*time.Second)
		if err != nil {
			t.Fatalf("supported V6Only pair did not listen on %s: %v", address, err)
		}
		_ = conn.Close()
	}

	if err := db.Model(&model.Inbound{}).Where("tag = ?", "v6-only").
		Update("stream_settings", unavailableCongestionStream).Error; err != nil {
		t.Fatal(err)
	}
	err := svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") ||
		!strings.Contains(err.Error(), "sockopt.v6only") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a v6only refusal naming port %d", err, port)
	}
	if currentXrayProcess() != first || !first.IsRunning() {
		t.Fatal("the healthy previous core was replaced by an ineffective V6Only pair")
	}
	if err := verifyPostMoveCore(t.Context(), first); err != nil {
		t.Fatalf("healthy previous core stopped serving after refusal: %v", err)
	}
}

func TestXrayE2EV6OnlyWildcardRefusesUnavailableOptionBesideIPv4Holder(t *testing.T) {
	prepareV6OnlyE2E(t)
	if err := effectiveV6Only([]byte(unavailableCongestionStream), "0.0.0.0", transportTCP); err == nil {
		t.Skipf("pinned core applies sockopt.v6only despite unavailable congestion on %s", runtime.GOOS)
	}
	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatalf("start healthy pinned core: %v", err)
	}
	first := currentXrayProcess()
	if first == nil || !first.IsRunning() {
		t.Fatal("healthy pinned core did not start")
	}

	holder, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	port := holder.Addr().(*net.TCPAddr).Port
	seedInboundConflict(t, "v6-unavailable", "0.0.0.0", port, model.VLESS,
		unavailableCongestionStream, `{"clients":[],"decryption":"none"}`)

	err = svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") ||
		!strings.Contains(err.Error(), "another process holds it") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want the held-port refusal naming port %d", err, port)
	}
	if currentXrayProcess() != first || !first.IsRunning() {
		t.Fatal("the healthy previous core was replaced by a wildcard the IPv4 holder blocks")
	}
	if err := verifyPostMoveCore(t.Context(), first); err != nil {
		t.Fatalf("healthy previous core stopped serving after refusal: %v", err)
	}
}

func TestXrayE2EV6OnlyChangedOptionBesideIPv4HolderKeepsHealthyCore(t *testing.T) {
	db := prepareV6OnlyE2E(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SO_REUSEPORT sharing semantics")
	}
	requireCoreV6OnlySupport(t, transportTCP)
	if err := effectiveV6Only([]byte(`{"network":"tcp","sockopt":{"v6only":true}}`), "0.0.0.0", transportTCP); err != nil {
		t.Fatalf("pinned core did not make sockopt.v6only effective: %v", err)
	}
	if err := effectiveV6Only([]byte(unavailableCongestionStream), "0.0.0.0", transportTCP); err == nil {
		t.Skipf("pinned core applies sockopt.v6only despite unavailable congestion on %s", runtime.GOOS)
	}
	holder, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	port := holder.Addr().(*net.TCPAddr).Port
	seedInboundConflict(t, "v6-only", "0.0.0.0", port, model.VLESS,
		`{"network":"tcp","sockopt":{"v6only":true}}`, `{"clients":[],"decryption":"none"}`)

	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatalf("start the pinned core with a healthy V6Only socket beside an IPv4 holder: %v", err)
	}
	first := currentXrayProcess()
	if first == nil || !first.IsRunning() {
		t.Fatal("the pinned core did not start for the healthy V6Only socket")
	}
	if err := verifyPostMoveCore(t.Context(), first); err != nil {
		t.Fatalf("verify the healthy V6Only core: %v", err)
	}

	if err := db.Model(&model.Inbound{}).Where("tag = ?", "v6-only").
		Update("stream_settings", unavailableCongestionStream).Error; err != nil {
		t.Fatal(err)
	}
	err = svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") ||
		!strings.Contains(err.Error(), "sockopt.v6only") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a v6only refusal naming port %d", err, port)
	}
	if currentXrayProcess() != first || !first.IsRunning() {
		t.Fatal("the healthy previous core was replaced after changing V6Only socket options")
	}
	if err := verifyPostMoveCore(t.Context(), first); err != nil {
		t.Fatalf("healthy previous core stopped serving after refusal: %v", err)
	}
}

func TestXrayE2EV6OnlyExpansionBesideDepartingIPv4KeepsHealthyCore(t *testing.T) {
	db := prepareV6OnlyE2E(t)
	requireFailingSockopt(t)
	releaseIPv4, port, err := openSocket(t, net.ListenConfig{}, "tcp4", "127.0.0.2:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseIPv4)
	const noClients = `{"clients":[],"decryption":"none"}`
	seedInboundConflict(t, "v6-only", "::", port, model.VLESS,
		`{"network":"tcp","sockopt":{"V6Only":true}}`, noClients)
	seedInboundConflict(t, "old-v4", "127.0.0.1", port, model.VLESS, `{"network":"tcp"}`, noClients)

	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatalf("start the pinned core with both listeners: %v", err)
	}
	first := currentXrayProcess()
	if first == nil || !first.IsRunning() {
		t.Fatal("the pinned core did not start")
	}
	if err := db.Model(&model.Inbound{}).Where("tag = ?", "old-v4").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	for _, stream := range []string{`{"network":"tcp"}`, unavailableCongestionStream} {
		if err := db.Model(&model.Inbound{}).Where("tag = ?", "v6-only").Update("stream_settings", stream).Error; err != nil {
			t.Fatal(err)
		}
		err := svc.RestartXray(false)
		if err == nil || !strings.Contains(err.Error(), "config refused") ||
			!strings.Contains(err.Error(), "another process holds it") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
			t.Fatalf("restart with %s = %v, want held-port refusal", stream, err)
		}
		if currentXrayProcess() != first || !first.IsRunning() {
			t.Fatal("a blocked wildcard expansion replaced the healthy core")
		}
		if err := verifyPostMoveCore(t.Context(), first); err != nil {
			t.Fatalf("healthy API stopped serving after refusal: %v", err)
		}
	}
}

func TestXrayE2EMalformedV6OnlySockoptColdStartRefusesWithoutPanic(t *testing.T) {
	prepareV6OnlyE2E(t)
	port := freeLoopbackPort(t)
	seedInboundConflict(t, "malformed-v6", "::", port, model.VLESS,
		`{"network":"tcp","sockopt":{"v6only":true,"customSockopt":[null]}}`, `{"clients":[],"decryption":"none"}`)
	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err == nil {
		t.Fatal("cold start accepted a malformed socket option candidate")
	}
	if proc := currentXrayProcess(); proc != nil && proc.IsRunning() {
		t.Fatal("malformed cold-start candidate left a running core")
	}
}

func TestXrayE2EV6OnlyAcceptProxyProtocolKeepsRequirement(t *testing.T) {
	prepareV6OnlyE2E(t)
	requireCoreV6OnlySupport(t, transportTCP)
	stream := `{"network":"tcp","sockopt":{"v6only":true,"acceptProxyProtocol":true}}`
	if err := effectiveV6Only([]byte(stream), "::", transportTCP); err != nil {
		t.Fatalf("pinned core did not make sockopt.v6only effective: %v", err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()
	targetPort := backend.Listener.Addr().(*net.TCPAddr).Port
	settings := fmt.Sprintf(`{"address":"127.0.0.1","port":%d,"network":"tcp"}`, targetPort)
	port := freeLoopbackPort(t)
	seedInboundConflict(t, "proxy-v6", "::", port, model.Tunnel, stream, settings)
	seedInboundConflict(t, "proxy-v4", "127.0.0.1", port, model.Tunnel, `{"network":"tcp"}`, settings)

	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatalf("start the pinned core with acceptProxyProtocol and V6Only: %v", err)
	}
	first := currentXrayProcess()
	if first == nil || !first.IsRunning() {
		t.Fatal("the pinned core did not start for the acceptProxyProtocol pair")
	}
	addr := fmt.Sprintf("[::1]:%d", port)
	plain, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial plain connection: %v", err)
	}
	_ = plain.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = plain.Write([]byte("GET / HTTP/1.0\r\nHost: x\r\n\r\n"))
	plainReply, plainErr := io.ReadAll(plain)
	_ = plain.Close()
	if plainErr == nil && strings.Contains(string(plainReply), "ok") {
		t.Fatalf("core accepted a connection without a PROXY header: %q", plainReply)
	}

	proxied, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial proxied connection: %v", err)
	}
	_ = proxied.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = proxied.Write([]byte("PROXY TCP4 127.0.0.1 127.0.0.1 12345 443\r\nGET / HTTP/1.0\r\nHost: x\r\n\r\n"))
	proxiedReply, proxiedErr := io.ReadAll(proxied)
	_ = proxied.Close()
	if proxiedErr != nil || !strings.Contains(string(proxiedReply), "ok") {
		t.Fatalf("core did not serve a valid PROXY header connection: reply=%q err=%v", proxiedReply, proxiedErr)
	}
	if !first.IsRunning() || currentXrayProcess() != first {
		t.Fatal("the core did not remain running during the PROXY protocol check")
	}
}

// followRedirect asks for IP_TRANSPARENT, and an unprivileged core that fails to set it
// never reaches v6only.
func TestXrayE2EV6OnlyFollowRedirectBesideIPv4HolderKeepsHealthyCore(t *testing.T) {
	db := prepareV6OnlyE2E(t)
	requireFailingSockopt(t)
	if os.Geteuid() == 0 {
		t.Skip("root may set IP_TRANSPARENT")
	}
	releaseIPv4, port, err := openSocket(t, net.ListenConfig{}, "tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseIPv4)
	seedInboundConflict(t, "v6-redirect", "::", port, model.Tunnel,
		`{"network":"tcp","sockopt":{"V6Only":true}}`, `{"rewriteAddress":"127.0.0.1","rewritePort":9,"allowedNetwork":"tcp"}`)
	svc := new(XrayService)
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatalf("start the pinned core beside an IPv4 holder: %v", err)
	}
	first := currentXrayProcess()
	if err := db.Model(&model.Inbound{}).Where("tag = ?", "v6-redirect").
		Update("settings", `{"allowedNetwork":"tcp","followRedirect":true}`).Error; err != nil {
		t.Fatal(err)
	}
	err = svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "sockopt.v6only is not effective") {
		t.Errorf("restart error = %v, want a v6only refusal", err)
	}
	if currentXrayProcess() != first || !first.IsRunning() {
		t.Fatal("an edit the core cannot bind replaced the healthy core")
	}
	if err := verifyPostMoveCore(t.Context(), first); err != nil {
		t.Fatalf("healthy core stopped serving after refusal: %v", err)
	}
}
