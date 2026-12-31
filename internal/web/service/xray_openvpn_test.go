package service

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	coreconf "github.com/xtls/xray-core/infra/conf"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/openvpn"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestManagedOpenVPNConfigurationRoundTripAndInvalidUpdate(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "0")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	payload := openvpn.Settings{
		Profile: strings.ReplaceAll("client\ndev tun\nremote 127.0.0.1 1194\nauth-user-pass\n<ca>\n"+
			string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))+"</ca>\n", "\n", "\r\n"),
		Username: "fixture user", Password: " fixture password ",
	}
	config := struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}{}
	entry := func(settings openvpn.Settings) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"tag": "vpn", "protocol": openvpn.Protocol, "settings": settings})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	config.Outbounds = []json.RawMessage{json.RawMessage(`{"tag":"direct","protocol":"freedom"}`), entry(payload)}
	raw, _ := json.Marshal(config)
	setting := &XraySettingService{}
	if err := setting.SaveXraySetting(string(raw)); err != nil {
		t.Fatal(err)
	}
	persisted, err := setting.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(persisted), &config); err != nil {
		t.Fatal(err)
	}
	var saved struct{ Settings openvpn.Settings }
	if err := json.Unmarshal(config.Outbounds[1], &saved); err != nil || saved.Settings != payload {
		t.Fatalf("OpenVPN fields did not round-trip exactly: %v", err)
	}
	// The switch in the outbound list writes "enabled" on every protocol.
	for _, enabled := range []bool{false, true} {
		switched, err := json.Marshal(map[string]any{"tag": "vpn", "protocol": openvpn.Protocol, "settings": payload, "enabled": enabled})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"outbounds": []json.RawMessage{config.Outbounds[0], switched}})
		if err := setting.CheckXrayConfig(string(raw)); err != nil {
			t.Fatalf("OpenVPN outbound with enabled=%v: %v", enabled, err)
		}
	}
	invalid := payload
	invalid.Profile += "up /never-log-this.sh\n"
	config.Outbounds[1] = entry(invalid)
	raw, _ = json.Marshal(config)
	if err := setting.SaveXraySetting(string(raw)); err == nil ||
		!strings.Contains(err.Error(), "invalid_value") || strings.Contains(err.Error(), "never-log-this") {
		t.Fatalf("invalid profile diagnostic: %v", err)
	}
	if actual, err := setting.GetXrayConfigTemplate(); err != nil || actual != persisted {
		t.Fatalf("rejected update replaced persisted template: %v", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	express := payload
	express.ProfileMode = "expressvpn-manual"
	express.Profile += strings.ReplaceAll("fast-io\ncomp-lzo no\nfragment 1300\nns-cert-type server\n"+
		"verify-x509-name test-peer- name-prefix\nauth SHA512\ncipher AES-256-GCM\nkey-direction 1\n"+
		"<cert>\n"+string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))+"</cert>\n"+
		"<key>\n"+string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))+"</key>\n"+
		"<tls-auth>\n-----BEGIN OpenVPN Static key V1-----\n"+
		strings.Repeat(strings.Repeat("12", 16)+"\n", 16)+"-----END OpenVPN Static key V1-----\n</tls-auth>\n",
		"\n", "\r\n")
	express.Profile = strings.Repeat("# synthetic fixture\r\n", 140-strings.Count(express.Profile, "\n")) + express.Profile
	config.Outbounds[1] = entry(express)
	raw, _ = json.Marshal(config)
	if err := setting.SaveXraySetting(string(raw)); err != nil {
		t.Fatal(err)
	}
	persisted, err = setting.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(persisted), &config); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(config.Outbounds[1], &saved); err != nil || saved.Settings != express {
		t.Fatalf("ExpressVPN profile did not survive save and reopen: %v", err)
	}

	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg.OutboundConfigs), `"protocol":"blackhole"`) ||
		strings.Contains(string(cfg.OutboundConfigs), "fixture password") {
		t.Fatal("gated runtime did not retain a fail-closed outbound without secrets")
	}

	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "1")
	exported, err := (&ServerService{}).GetConfigJson()
	if err != nil {
		t.Fatal(err)
	}
	exportedJSON, err := json.Marshal(exported)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(exportedJSON), `"protocol":"blackhole"`) ||
		strings.Contains(string(exportedJSON), `"protocol":"trojan"`) ||
		strings.Contains(string(exportedJSON), "fixture password") {
		t.Fatalf("exported config leaked OpenVPN runtime or credentials: %s", exportedJSON)
	}

	kept, dropped := filterOutboundsRejectedByCore("sub-test", []any{
		map[string]any{"tag": "sub-vpn", "protocol": openvpn.Protocol, "settings": payload},
	})
	if len(kept) != 0 || len(dropped) != 1 {
		t.Fatalf("subscription OpenVPN filter = (kept=%d, dropped=%d), want (0, 1)", len(kept), len(dropped))
	}
}

func testOpenVPNSettings(t *testing.T, remotePort int, extra string) openvpn.Settings {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	profile := fmt.Sprintf("client\ndev tun\nproto tcp-client\nremote 127.0.0.1 %d\nauth-user-pass\n%s<ca>\n%s</ca>\n",
		remotePort, extra, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	return openvpn.Settings{Profile: profile, Username: "fixture", Password: "fixture-password"}
}

func extractBridgePort(t *testing.T, rawOutbounds []byte, tag string) int {
	t.Helper()
	var entries []struct {
		Tag      string `json:"tag"`
		Protocol string `json:"protocol"`
		Settings struct {
			Address string `json:"address"`
			Port    int    `json:"port"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(rawOutbounds, &entries); err != nil {
		t.Fatalf("unmarshal outbounds: %v", err)
	}
	for _, entry := range entries {
		if entry.Tag == tag {
			if entry.Protocol != "trojan" || entry.Settings.Address != "127.0.0.1" || entry.Settings.Port <= 0 {
				t.Fatalf("outbound %q = %+v, want loopback trojan bridge", tag, entry)
			}
			return entry.Settings.Port
		}
	}
	t.Fatalf("missing outbound %q in %s", tag, string(rawOutbounds))
	return 0
}

func bridgeListening(port int) bool {
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func assertNoLeakedOpenVPNCandidate(t *testing.T, svc *XrayService, tag string) {
	t.Helper()
	if got := svc.OpenVPNManager().Statuses(); len(got) != 0 {
		t.Fatalf("expected no live OpenVPN runtimes, got %+v", got)
	}
	// If any earlier candidate leaked a claim, releasing probe alone will leave the shared listener open.
	probe, err := svc.GetXrayConfig()
	if err != nil {
		t.Fatalf("probe GetXrayConfig: %v", err)
	}
	port := extractBridgePort(t, probe.OutboundConfigs, tag)
	if !bridgeListening(port) {
		t.Fatalf("probe candidate did not open loopback listener on port %d", port)
	}
	svc.OpenVPNManager().Release(probe.OpenVPN)
	if bridgeListening(port) {
		t.Fatalf("loopback listener on port %d stayed open after releasing probe; earlier candidate leaked ownership", port)
	}
}

func saveTemplateWithOpenVPN(t *testing.T, settings openvpn.Settings, extraInbounds ...xray.InboundConfig) {
	t.Helper()
	settingSvc := &XraySettingService{}
	baseTemplate, err := settingSvc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var tmpl xray.Config
	if err := json.Unmarshal([]byte(baseTemplate), &tmpl); err != nil {
		t.Fatal(err)
	}
	tmpl.InboundConfigs = append(tmpl.InboundConfigs, extraInbounds...)
	entry, err := json.Marshal(map[string]any{"tag": "vpn", "protocol": openvpn.Protocol, "settings": settings})
	if err != nil {
		t.Fatal(err)
	}
	outbounds := []json.RawMessage{json.RawMessage(`{"tag":"direct","protocol":"freedom","settings":{}}`), entry}
	rawOutbounds, err := json.Marshal(outbounds)
	if err != nil {
		t.Fatal(err)
	}
	tmpl.OutboundConfigs = rawOutbounds
	rawTemplate, err := json.Marshal(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	if err := settingSvc.SaveXraySetting(string(rawTemplate)); err != nil {
		t.Fatalf("SaveXraySetting: %v", err)
	}
}

func TestManagedOpenVPNCandidateReleaseWithoutCore(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "")
	if err := os.Unsetenv("XUI_EXPERIMENTAL_OPENVPN"); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	t.Cleanup(svc.OpenVPNManager().Close)
	saveTemplateWithOpenVPN(t, testOpenVPNSettings(t, 1194, "connect-retry-max 1\n"))
	assertNoLeakedOpenVPNCandidate(t, svc, "vpn")
}

func TestManagedOpenVPNCandidateOwnershipAndPanelLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "")
	if err := os.Unsetenv("XUI_EXPERIMENTAL_OPENVPN"); err != nil {
		t.Fatal(err)
	}
	prevTimeout := xrayStartupReadinessTimeout
	xrayStartupReadinessTimeout = 2 * time.Second
	t.Cleanup(func() { xrayStartupReadinessTimeout = prevTimeout })
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScript("26.10.21", true))
	t.Cleanup(svc.OpenVPNManager().Close)

	closedPort := freeLoopbackPort(t)
	vpnSettings := testOpenVPNSettings(t, closedPort, "connect-retry-max 1\n")
	saveTemplateWithOpenVPN(t, vpnSettings)

	// 1. Initial candidate rejection (invalid inbound TLS) must release its listener.
	badTLSInbound := model.Inbound{
		UserId: 1, Enable: true, Tag: "bad-tls-in", Protocol: model.VLESS,
		Listen: "127.0.0.1", Port: freeLoopbackPort(t),
		Settings:       `{"clients":[],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/nonexistent/cert.pem","keyFile":"/nonexistent/key.pem"}]}}`,
	}
	if err := database.GetDB().Create(&badTLSInbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
		t.Fatal("expected initial candidate with missing TLS files to fail")
	}
	assertNoLeakedOpenVPNCandidate(t, svc, "vpn")
	if err := database.GetDB().Delete(&badTLSInbound).Error; err != nil {
		t.Fatal(err)
	}

	// 2. Initial failed preflight must release its listener.
	replaceFixtureXray(t, fakeXrayCore("26.10.21", false))
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
		t.Fatal("expected failed preflight to return error")
	}
	assertNoLeakedOpenVPNCandidate(t, svc, "vpn")

	// 3. Initial failed startup must release its listener.
	replaceFixtureXray(t, testxray.CoreScriptWithPreStart("26.10.21", true, "exit 23"))
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
		t.Fatal("expected failed startup to return error")
	}
	assertNoLeakedOpenVPNCandidate(t, svc, "vpn")

	// 4. Canceled application before promotion must release its listener.
	replaceFixtureXray(t, fakeXrayCore("26.10.21", true))
	svc.beforePromoteLaunching = func() { xrayState.requestStop() }
	err := svc.RestartXrayFrom(true, XrayOriginManual)
	svc.beforePromoteLaunching = nil
	isManuallyStopped.Store(false)
	if !errors.Is(err, ErrXrayNotRunning) {
		t.Fatalf("canceled startup err = %v, want ErrXrayNotRunning", err)
	}
	assertNoLeakedOpenVPNCandidate(t, svc, "vpn")

	// 5. Successful panel-managed startup applies OpenVPN and keeps its bridge open.
	baseInbound := model.Inbound{
		UserId: 1, Enable: true, Tag: "panel-vless-in", Protocol: model.VLESS,
		Listen: "127.0.0.1", Port: freeLoopbackPort(t),
		Settings: `{"clients":[{"id":"00000000-0000-4000-8000-000000000022","email":"ovpn-user@test","enable":true}],"decryption":"none"}`,
	}
	if err := database.GetDB().Create(&baseInbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err != nil {
		t.Fatalf("initial panel startup failed: %v", err)
	}
	firstProc := currentXrayProcess()
	if firstProc == nil || !firstProc.IsRunning() {
		t.Fatal("Xray process did not stay running after startup")
	}
	bridgePort := extractBridgePort(t, firstProc.GetConfig().OutboundConfigs, "vpn")
	if !bridgeListening(bridgePort) {
		t.Fatalf("applied bridge listener on port %d is not reachable", bridgePort)
	}

	// Wait for connect-retry-max 1 against closedPort to exhaust transiently.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st := svc.OpenVPNManager().Statuses()["vpn"]; st.State == "error" && st.Error == "network failure" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st := svc.OpenVPNManager().Statuses()["vpn"]; st.State != "error" || st.Error != "network failure" {
		t.Fatalf("initial transient failure status = %+v, want network failure", st)
	}

	// 6. Unchanged config reconcile recovers the exited transient runtime without restarting Xray.
	peerListener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(closedPort)))
	if err != nil {
		t.Fatalf("bind mock TCP peer on %d: %v", closedPort, err)
	}
	dialed := make(chan struct{}, 2)
	t.Cleanup(func() { _ = peerListener.Close() })
	go func() {
		for {
			conn, err := peerListener.Accept()
			if err != nil {
				return
			}
			select {
			case dialed <- struct{}{}:
			default:
			}
			go func(c net.Conn) {
				defer c.Close()
				<-t.Context().Done()
			}(conn)
		}
	}()
	if err := svc.RestartXrayFrom(false, XrayOriginConfigChange); err != nil {
		t.Fatalf("unchanged reconcile failed: %v", err)
	}
	if currentXrayProcess() != firstProc {
		t.Fatal("unchanged reconcile restarted Xray unnecessarily")
	}
	select {
	case <-dialed:
	case <-time.After(3 * time.Second):
		t.Fatal("unchanged reconcile did not recover exited transient OpenVPN runtime")
	}
	if !bridgeListening(bridgePort) {
		t.Fatal("unchanged reconcile disrupted applied bridge listener")
	}

	// 7. A rejected later candidate must not close the listener owned by the applied plan.
	replaceFixtureXray(t, fakeXrayCore("26.10.21", false))
	extraInbound := xray.InboundConfig{
		Tag: "recovery-added-inbound", Port: freeLoopbackPort(t), Protocol: "vless",
		Listen: []byte(`"127.0.0.1"`), Settings: []byte(`{"clients":[],"decryption":"none"}`),
	}
	saveTemplateWithOpenVPN(t, vpnSettings, extraInbound)
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
		t.Fatal("expected preflight failure for modified candidate")
	}
	if currentXrayProcess() != firstProc || !firstProc.IsRunning() || !bridgeListening(bridgePort) {
		t.Fatalf("rejected candidate disrupted running core (same=%v running=%v) or bridge listener (listening=%v)",
			currentXrayProcess() == firstProc, firstProc.IsRunning(), bridgeListening(bridgePort))
	}

	// 8. Cold-start failure with additive recovery preserves prior OpenVPN plan and bridge listener.
	replaceFixtureXray(t, fakeXrayCore("26.10.21", true))
	t.Setenv("TESTXRAY_SKIP_LISTENER_TAG", "recovery-added-inbound")
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil {
		t.Fatal("expected candidate with unready added inbound to fail startup")
	}
	recovered := currentXrayProcess()
	if recovered == nil || recovered == firstProc || !recovered.IsRunning() {
		t.Fatal("additive recovery did not restore prior Xray config")
	}
	if gotPort := extractBridgePort(t, recovered.GetConfig().OutboundConfigs, "vpn"); gotPort != bridgePort {
		t.Fatalf("recovered bridge port = %d, want preserved %d", gotPort, bridgePort)
	}
	if !bridgeListening(bridgePort) {
		t.Fatal("recovery did not keep applied OpenVPN bridge listener alive")
	}

	// 9. Explicit StopXrayFrom stops all OpenVPN runtimes and closes the bridge listener.
	if err := svc.StopXrayFrom(XrayOriginManual); err != nil {
		t.Fatalf("StopXrayFrom: %v", err)
	}
	if svc.IsXrayRunning() || len(svc.OpenVPNManager().Statuses()) != 0 {
		t.Fatalf("StopXrayFrom left running=%v statuses=%+v", svc.IsXrayRunning(), svc.OpenVPNManager().Statuses())
	}
	if bridgeListening(bridgePort) {
		t.Fatalf("StopXrayFrom left OpenVPN bridge listener open on port %d", bridgePort)
	}
}

func TestManagedOpenVPNDowngradeProcedureCompatibility(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "0")

	// Persist a template with enabled and disabled OpenVPN outbounds referenced by routing and a balancer.
	disabledSettings := testOpenVPNSettings(t, 1194, "")
	disabledSettings.Disabled = true
	openVPNEntry, err := json.Marshal(map[string]any{
		"tag":      "vpn-main",
		"protocol": openvpn.Protocol,
		"settings": disabledSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	template := map[string]any{
		"log":       map[string]any{"loglevel": "warning"},
		"inbounds":  []any{},
		"outbounds": []any{map[string]any{"tag": "direct", "protocol": "freedom", "settings": map[string]any{}}, json.RawMessage(openVPNEntry)},
		"routing": map[string]any{
			"domainStrategy": "AsIs",
			"rules": []any{
				map[string]any{"type": "field", "domain": []string{"domain:example.test"}, "outboundTag": "vpn-main"},
				map[string]any{"type": "field", "network": "tcp,udp", "balancerTag": "vpn-pool"},
			},
			"balancers": []any{
				map[string]any{"tag": "vpn-pool", "selector": []string{"vpn-main"}},
			},
		},
	}
	rawBefore, err := json.Marshal(template)
	if err != nil {
		t.Fatal(err)
	}
	settingSvc := &XraySettingService{}
	if err := settingSvc.SaveXraySetting(string(rawBefore)); err != nil {
		t.Fatalf("SaveXraySetting before downgrade: %v", err)
	}

	// Prove that opting out of OpenVPN and setting disabled:true does not make raw persisted
	// templates loadable by an earlier panel/stock Xray binary that does not know protocol "openvpn".
	if err := xray.ValidateOutboundConfig(openVPNEntry); err == nil || !strings.Contains(err.Error(), "unknown config id") {
		t.Fatalf("stock Xray outbound validation for raw disabled openvpn = %v, want unknown config id", err)
	}
	var legacyBefore coreconf.Config
	if err := json.Unmarshal(rawBefore, &legacyBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyBefore.Build(); err == nil || !strings.Contains(err.Error(), "unknown config id") {
		t.Fatalf("stock Xray full config build before downgrade = %v, want unknown config id", err)
	}

	// Execute the documented migration-free downgrade procedure via authorized template export/save.
	exported, err := settingSvc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(exported), &doc); err != nil {
		t.Fatal(err)
	}
	var outbounds []json.RawMessage
	if err := json.Unmarshal(doc["outbounds"], &outbounds); err != nil {
		t.Fatal(err)
	}
	for i, item := range outbounds {
		if !openvpn.IsOutbound(item) {
			continue
		}
		var header struct {
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(item, &header); err != nil {
			t.Fatal(err)
		}
		outbounds[i], err = json.Marshal(map[string]any{
			"tag":      header.Tag,
			"protocol": "blackhole",
			"settings": map[string]any{},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	doc["outbounds"], err = json.Marshal(outbounds)
	if err != nil {
		t.Fatal(err)
	}
	downgradedRaw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := settingSvc.SaveXraySetting(string(downgradedRaw)); err != nil {
		t.Fatalf("SaveXraySetting after downgrade procedure: %v", err)
	}

	// Verify persisted template retains tags, routing/balancer references, and fail-closed blackhole semantics.
	persistedAfter, err := settingSvc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(persistedAfter), `"openvpn"`) {
		t.Fatalf("downgraded template still contains openvpn protocol: %s", persistedAfter)
	}
	if !strings.Contains(persistedAfter, `"outboundTag":"vpn-main"`) || !strings.Contains(persistedAfter, `"selector":["vpn-main"]`) {
		t.Fatalf("downgrade procedure dropped routing or balancer references: %s", persistedAfter)
	}
	for _, item := range outbounds {
		if err := xray.ValidateOutboundConfig(item); err != nil {
			t.Fatalf("stock Xray rejected downgraded outbound %s: %v", string(item), err)
		}
	}
	var legacyAfter coreconf.Config
	if err := json.Unmarshal([]byte(persistedAfter), &legacyAfter); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyAfter.Build(); err != nil {
		t.Fatalf("stock Xray full config build after downgrade procedure failed: %v", err)
	}
	// Verify against the stock Xray binary directly when configured in the E2E environment.
	if bin := os.Getenv("XRAY_E2E_BINARY"); bin != "" {
		cfg, err := (&XrayService{}).GetXrayConfig()
		if err != nil {
			t.Fatal(err)
		}
		if err := xray.CheckConfig(bin, cfg); err != nil {
			t.Fatalf("stock Xray binary rejected downgraded config: %v", err)
		}
	}
}
