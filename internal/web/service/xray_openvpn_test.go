package service

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/openvpn"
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
	invalid := payload
	invalid.Profile += "up /never-log-this.sh\n"
	config.Outbounds[1] = entry(invalid)
	raw, _ = json.Marshal(config)
	if err := setting.SaveXraySetting(string(raw)); err == nil ||
		!strings.Contains(err.Error(), "unsupported_directive") || strings.Contains(err.Error(), "never-log-this") {
		t.Fatalf("invalid profile diagnostic: %v", err)
	}
	if actual, err := setting.GetXrayConfigTemplate(); err != nil || actual != persisted {
		t.Fatalf("rejected update replaced persisted template: %v", err)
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
