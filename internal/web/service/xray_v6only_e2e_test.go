package service

import (
	"fmt"
	"net"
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
	if err := effectiveV6Only([]byte(`{"network":"tcp","sockopt":{"v6only":true}}`), "::", transportTCP); err != nil {
		t.Skipf("pinned core does not apply sockopt.v6only on %s: %v", runtime.GOOS, err)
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
