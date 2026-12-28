package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestValidateShadowsocksReality(t *testing.T) {
	cases := []struct {
		name, protocol, settings, stream, wantErr string
		noBlock                                   bool
	}{
		{
			name: "tcp only", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"reality"}`,
		},
		{
			name: "native udp rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  `settings.network="tcp"`,
		},
		{
			name: "udp only rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"udp"}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  `settings.network="tcp"`,
		},
		{
			name: "non-tcp transport rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"ws","security":"reality"}`,
			wantErr:  "RAW/TCP",
		},
		{
			name: "malformed stream rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{`,
			wantErr:  "invalid Shadowsocks streamSettings",
		},
		{
			name: "malformed settings rejected", protocol: "shadowsocks",
			settings: `{`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  "invalid Shadowsocks settings",
		},
		{
			name: "stream network array rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":["tcp"],"security":"reality"}`,
			wantErr:  "RAW/TCP",
		},
		{
			name: "stream network malformed rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":1,"security":"reality"}`,
			wantErr:  "RAW/TCP",
		},
		{
			name: "duplicate stream network rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"ws","network":"tcp","security":"reality"}`,
			wantErr:  "ambiguous",
		},
		{
			name: "duplicate stream security rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"reality","security":"none"}`,
			wantErr:  "ambiguous",
		},
		{
			name: "settings network array rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":["tcp"]}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  `settings.network="tcp"`,
		},
		{
			name: "settings network number rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":1}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  `settings.network="tcp"`,
		},
		{
			name: "duplicate settings network rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  "ambiguous",
		},
		{
			name: "uppercase tcp accepted", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"TCP"}`,
			stream:   `{"network":"TCP","security":"reality"}`,
		},
		{
			name: "raw alias accepted", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"raw","security":"reality"}`,
		},
		{
			name: "stream raw uppercase accepted", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"RAW","security":"reality"}`,
		},
		{
			name: "whitespace tcp rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":" tcp"}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  `settings.network="tcp"`,
		},
		{
			name: "unknown security rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"xtls"}`,
			wantErr:  "security",
		},
		{
			name: "method raw overrides ws network", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"ws","method":"raw","security":"reality"}`,
		},
		{
			name: "method ws overrides tcp network", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","method":"ws","security":"reality"}`,
			wantErr:  "RAW/TCP",
		},
		{
			name: "duplicate method alias rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"method":"raw","Method":"ws","security":"reality"}`,
			wantErr:  "ambiguous",
		},
		{
			name: "empty method rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"method":"","security":"reality"}`,
			wantErr:  "RAW/TCP",
		},
		{
			name: "method null falls back to network", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"method":null,"network":"tcp","security":"reality"}`,
		},
		{
			name: "stream network null uses default", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":null,"security":"reality"}`,
		},
		{
			name: "stream network empty rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"","security":"reality"}`,
			wantErr:  "RAW/TCP",
		},
		{
			name: "settings network absent uses tcp default", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p"}`,
			stream:   `{"network":"tcp","security":"reality"}`,
		},
		{
			name: "settings network null uses tcp default", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":null}`,
			stream:   `{"network":"tcp","security":"reality"}`,
		},
		{
			name: "settings network empty rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":""}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  `settings.network="tcp"`,
		},
		{
			name: "case alias duplicate network rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","Network":"ws","security":"reality"}`,
			wantErr:  "ambiguous",
		},
		{
			name: "case alias duplicate settings network rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp","Network":"tcp,udp"}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  "ambiguous",
		},
		{
			name: "plain shadowsocks udp unchanged", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream:   `{"network":"tcp","security":"none"}`,
		},
		{
			name: "shadowsocks tls unchanged", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream:   `{"network":"tcp","security":"tls"}`,
		},
		{
			name: "uppercase security key rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","Security":"reality","realitySettings":{}}`,
			wantErr:  `lowercase "security"`,
		},
		{
			name: "uppercase security value rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"REALITY","realitySettings":{}}`,
			wantErr:  `"security":"reality"`,
		},
		{
			name: "reality block alias rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"reality","RealitySettings":{}}`,
			wantErr:  `lowercase "realitySettings"`,
			noBlock:  true,
		},
		{
			name: "missing reality block rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"reality"}`,
			wantErr:  `"realitySettings"`,
			noBlock:  true,
		},
		{
			name: "null reality block rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"reality","realitySettings":null}`,
			wantErr:  `"realitySettings"`,
		},
		{
			name: "non-object reality block rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"reality","realitySettings":"x"}`,
			wantErr:  `"realitySettings"`,
		},
		{
			name: "duplicate reality block alias rejected", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream:   `{"network":"tcp","security":"reality","realitySettings":{},"RealitySettings":{}}`,
			wantErr:  "ambiguous",
		},
		{
			name: "inactive reality settings unchanged", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream:   `{"network":"tcp","security":"none","realitySettings":{"privateKey":"legacy"}}`,
		},
		{
			name: "plain security key alias unchanged", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream:   `{"network":"tcp","Security":"none"}`,
		},
		{
			name: "tls security key alias unchanged", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream:   `{"network":"tcp","Security":"tls"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := tc.stream
			if !tc.noBlock && strings.Contains(stream, `"security":"reality"`) && !strings.Contains(stream, "realitySettings") {
				stream = strings.TrimSuffix(stream, "}") + `,"realitySettings":{"settings":{}}}`
			}
			inbound := &model.Inbound{
				Protocol:       model.Protocol(tc.protocol),
				Settings:       tc.settings,
				StreamSettings: stream,
			}
			err := validateInboundBuildInput(inbound)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateInboundBuildInput: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestScanTopLevelValuesMatchesJSONFieldFolding(t *testing.T) {
	values, err := scanTopLevelValues(
		[]byte(`{"ſecurity":"reality","networK":"tcp","metHod":"ws","realitySettingſ":{"settings":{}}}`),
		"network", "method", "security", "realitySettings",
	)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"security":        "ſecurity",
		"network":         "networK",
		"method":          "metHod",
		"realitySettings": "realitySettingſ",
	}
	for key, spelling := range want {
		entry, ok := values[key]
		if !ok || entry.key != spelling {
			t.Fatalf("watched %q = %#v, want original spelling %q", key, entry, spelling)
		}
	}

	for _, duplicate := range []string{
		`{"security":"none","ſecurity":"reality"}`,
		`{"realitySettings":{},"realitySettingſ":{}}`,
	} {
		if _, err := scanTopLevelValues([]byte(duplicate), "security", "realitySettings"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("duplicate %s error = %v, want ambiguous", duplicate, err)
		}
	}
}

func TestClassifyShadowsocksRealityStates(t *testing.T) {
	cases := []struct {
		name, settings, stream string
		state                  ShadowsocksRealityState
		wantErr                bool
	}{
		{
			name: "ordinary", settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream: `{"network":"tcp","security":"none"}`, state: ShadowsocksRealityOrdinary,
		},
		{
			name: "ordinary with inactive reality", settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream: `{"network":"tcp","security":"none","realitySettings":{"privateKey":"legacy"}}`, state: ShadowsocksRealityOrdinary,
		},
		{
			name: "protected", settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream: `{"network":"tcp","security":"reality","realitySettings":{"settings":{}}}`, state: ShadowsocksRealityProtected,
		},
		{
			name: "duplicate security", settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream: `{"network":"tcp","security":"none","security":"reality","realitySettings":{}}`, state: ShadowsocksRealityInvalid, wantErr: true,
		},
		{
			name: "duplicate security alias", settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream: `{"network":"tcp","Security":"reality","security":"none","realitySettings":{}}`, state: ShadowsocksRealityInvalid, wantErr: true,
		},
		{
			name: "noncanonical protected", settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream: `{"network":"tcp","Security":"reality","realitySettings":{}}`, state: ShadowsocksRealityInvalid, wantErr: true,
		},
		{
			name: "unicode security field", settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream: `{"network":"tcp","ſecurity":"reality","realitySettings":{"settings":{}}}`, state: ShadowsocksRealityInvalid, wantErr: true,
		},
		{
			name: "unicode duplicate security", settings: `{"method":"aes-256-gcm","password":"p","network":"tcp"}`,
			stream: `{"network":"tcp","security":"none","ſecurity":"reality","realitySettings":{}}`, state: ShadowsocksRealityInvalid, wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inbound := &model.Inbound{Protocol: model.Shadowsocks, Settings: tc.settings, StreamSettings: tc.stream}
			state, err := ClassifyShadowsocksReality(inbound)
			if state != tc.state || (err != nil) != tc.wantErr {
				t.Fatalf("classify = %v, err=%v; want %v, wantErr=%v", state, err, tc.state, tc.wantErr)
			}
		})
	}
}

func TestShadowsocksRealityBuildsConfigAndRejectsUDP(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	const reality = `{"network":"tcp","security":"reality","realitySettings":{"show":false,"dest":"example.com:443","xver":0,"serverNames":["example.com"],"privateKey":"8MrL03n4XEIx7IsSQNMLxT5-U5qM4OHHRLzg3PtzTGU","shortIds":["abcd1234"],"settings":{"publicKey":"OaCrLb0Nu4-5QTc24uU4lIBj1psx2QTKywV5bPY_xDg","fingerprint":"chrome","spiderX":"/"}}}`
	in := &model.Inbound{
		Tag: "ss-reality-in", Enable: true, Listen: "127.0.0.1", Port: 28443, Protocol: model.Shadowsocks,
		Settings:       `{"method":"aes-256-gcm","password":"server-pass","network":"tcp","clients":[{"email":"ss@example.test","password":"client-pass","enable":true}]}`,
		StreamSettings: reality,
	}
	if _, _, err := (&InboundService{}).AddInbound(in); err != nil {
		t.Fatalf("AddInbound: %v", err)
	}
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	found := false
	for i := range cfg.InboundConfigs {
		if cfg.InboundConfigs[i].Tag != in.Tag {
			continue
		}
		found = true
		var stream map[string]any
		if err := json.Unmarshal(cfg.InboundConfigs[i].StreamSettings, &stream); err != nil {
			t.Fatalf("decode emitted stream: %v", err)
		}
		if stream["security"] != "reality" {
			t.Fatalf("emitted security = %v, want reality", stream["security"])
		}
	}
	if !found {
		t.Fatal("GetXrayConfig omitted the Shadowsocks REALITY inbound")
	}

	unsafe := *in
	unsafe.Id = 0
	unsafe.Tag = "ss-reality-udp"
	unsafe.Port = 28444
	unsafe.Settings = `{"method":"aes-256-gcm","password":"server-pass","network":"tcp,udp","clients":[{"email":"ss2@example.test","password":"client-pass","enable":true}]}`
	if _, _, err := (&InboundService{}).AddInbound(&unsafe); err == nil || !strings.Contains(err.Error(), `settings.network="tcp"`) {
		t.Fatalf("unsafe AddInbound error = %v, want settings.network rejection", err)
	}
	var rows int64
	if err := db.Model(&model.Inbound{}).Where("tag = ?", unsafe.Tag).Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("rejected AddInbound left %d rows, err=%v", rows, err)
	}

	badUpdate := *in
	badUpdate.Settings = `{"method":"aes-256-gcm","password":"server-pass","network":"tcp,udp","clients":[{"email":"ss@example.test","password":"client-pass","enable":true}]}`
	if _, _, err := (&InboundService{}).UpdateInbound(&badUpdate); err == nil || !strings.Contains(err.Error(), `settings.network="tcp"`) {
		t.Fatalf("unsafe UpdateInbound error = %v, want settings.network rejection", err)
	}
	var stored model.Inbound
	if err := db.First(&stored, in.Id).Error; err != nil {
		t.Fatal(err)
	}
	var storedSettings map[string]any
	if err := json.Unmarshal([]byte(stored.Settings), &storedSettings); err != nil || storedSettings["network"] != "tcp" {
		t.Fatalf("rejected update changed stored settings: %s (err=%v)", stored.Settings, err)
	}

	nodeUnsafe := *in
	nodeUnsafe.Id = 0
	nodeUnsafe.Tag = "ss-reality-node-udp"
	nodeUnsafe.Port = 28448
	nodeUnsafe.Settings = `{"method":"aes-256-gcm","password":"server-pass","network":"tcp,udp","clients":[{"email":"node@example.test","password":"client-pass","enable":true}]}`
	if _, _, err := (&InboundService{FromNodeSync: true}).AddInbound(&nodeUnsafe); err == nil || !strings.Contains(err.Error(), `settings.network="tcp"`) {
		t.Fatalf("unsafe node receive error = %v, want settings.network rejection", err)
	}
	if err := db.Model(&model.Inbound{}).Where("tag = ?", nodeUnsafe.Tag).Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("rejected node receive left %d rows, err=%v", rows, err)
	}

	noncanonical := *in
	noncanonical.Id = 0
	noncanonical.Tag = "ss-reality-alias"
	noncanonical.Port = 28449
	noncanonical.StreamSettings = strings.Replace(reality, `"security"`, `"Security"`, 1)
	if _, _, err := (&InboundService{}).AddInbound(&noncanonical); err == nil || !strings.Contains(err.Error(), `lowercase "security"`) {
		t.Fatalf("noncanonical AddInbound error = %v, want lowercase security rejection", err)
	}
	if err := db.Model(&model.Inbound{}).Where("tag = ?", noncanonical.Tag).Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("rejected alias AddInbound left %d rows, err=%v", rows, err)
	}

	badAliasUpdate := *in
	badAliasUpdate.StreamSettings = strings.Replace(reality, `"security"`, `"Security"`, 1)
	if _, _, err := (&InboundService{}).UpdateInbound(&badAliasUpdate); err == nil || !strings.Contains(err.Error(), `lowercase "security"`) {
		t.Fatalf("noncanonical UpdateInbound error = %v, want lowercase security rejection", err)
	}
	if err := db.First(&stored, in.Id).Error; err != nil || stored.StreamSettings != reality {
		t.Fatalf("rejected alias update changed stream settings: %s (err=%v)", stored.StreamSettings, err)
	}

	nodeAlias := noncanonical
	nodeAlias.Tag = "ss-reality-node-alias"
	nodeAlias.Port = 28450
	if _, _, err := (&InboundService{FromNodeSync: true}).AddInbound(&nodeAlias); err == nil || !strings.Contains(err.Error(), `lowercase "security"`) {
		t.Fatalf("noncanonical node receive error = %v, want lowercase security rejection", err)
	}
	if err := db.Model(&model.Inbound{}).Where("tag = ?", nodeAlias.Tag).Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("rejected alias node receive left %d rows, err=%v", rows, err)
	}
}

func TestBuildInboundForNodePushPreservesShadowsocksReality(t *testing.T) {
	setupConflictDB(t)
	in := &model.Inbound{
		Tag: "ss-reality-push", Enable: true, Listen: "127.0.0.1", Port: 28445, Protocol: model.Shadowsocks,
		Settings:       `{"method":"2022-blake3-aes-256-gcm","password":"MDEyMzQ1Njc4OWFiY2RlZg==","network":"tcp","clients":[{"email":"push@example.test","password":"Y2xpZW50LWtleS0xMjM0NQ==","enable":true}]}`,
		StreamSettings: `{"network":"tcp","security":"reality","realitySettings":{"dest":"example.com:443","serverNames":["example.com"],"privateKey":"8MrL03n4XEIx7IsSQNMLxT5-U5qM4OHHRLzg3PtzTGU","shortIds":["abcd1234"],"settings":{"publicKey":"OaCrLb0Nu4-5QTc24uU4lIBj1psx2QTKywV5bPY_xDg","fingerprint":"chrome","spiderX":"/"}}}`,
	}
	built, err := (&InboundService{}).buildInboundForNodePush(database.GetDB(), in)
	if err != nil {
		t.Fatalf("buildInboundForNodePush: %v", err)
	}
	var stream map[string]any
	if err := json.Unmarshal([]byte(built.StreamSettings), &stream); err != nil {
		t.Fatalf("decode pushed stream: %v", err)
	}
	if stream["security"] != "reality" || stream["network"] != "tcp" {
		t.Fatalf("pushed stream = %#v, want reality/tcp", stream)
	}
	if !strings.Contains(built.Settings, `"network":"tcp"`) {
		t.Fatalf("pushed settings lost the TCP-only listener: %s", built.Settings)
	}
}

func TestGetXrayConfigSkipsInvalidShadowsocksReality(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	healthy := &model.Inbound{
		Tag: "healthy-vless", Enable: true, Listen: "127.0.0.1", Port: 28446, Protocol: model.VLESS,
		Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	if _, _, err := (&InboundService{}).AddInbound(healthy); err != nil {
		t.Fatalf("AddInbound healthy: %v", err)
	}
	invalid := &model.Inbound{
		Tag: "invalid-ss-reality", Enable: true, Listen: "127.0.0.1", Port: 28447, Protocol: model.Shadowsocks,
		Settings:       `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
		StreamSettings: `{"network":"tcp","security":"reality","realitySettings":{"dest":"example.com:443","serverNames":["example.com"],"privateKey":"8MrL03n4XEIx7IsSQNMLxT5-U5qM4OHHRLzg3PtzTGU","shortIds":["abcd1234"],"settings":{"publicKey":"OaCrLb0Nu4-5QTc24uU4lIBj1psx2QTKywV5bPY_xDg","fingerprint":"chrome","spiderX":"/"}}}`,
	}
	if err := db.Create(invalid).Error; err != nil {
		t.Fatalf("seed invalid row: %v", err)
	}
	noncanonical := *invalid
	noncanonical.Id = 0
	noncanonical.Tag = "noncanonical-ss-reality"
	noncanonical.Port = 28451
	noncanonical.StreamSettings = strings.Replace(invalid.StreamSettings, `"security"`, `"Security"`, 1)
	if err := db.Create(&noncanonical).Error; err != nil {
		t.Fatalf("seed noncanonical row: %v", err)
	}
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	seen := map[string]bool{}
	for i := range cfg.InboundConfigs {
		seen[cfg.InboundConfigs[i].Tag] = true
	}
	if !seen[healthy.Tag] {
		t.Fatal("healthy inbound was dropped with the invalid row")
	}
	if seen[invalid.Tag] {
		t.Fatal("invalid Shadowsocks REALITY inbound was published")
	}
	if seen[noncanonical.Tag] {
		t.Fatal("noncanonical Shadowsocks REALITY inbound was published")
	}
	var count int64
	if err := db.Model(&model.Inbound{}).Where("id = ?", invalid.Id).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("invalid row changed: count=%d err=%v", count, err)
	}
}
