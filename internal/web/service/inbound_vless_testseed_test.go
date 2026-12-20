package service

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy/vless"
	vlessInbound "github.com/xtls/xray-core/proxy/vless/inbound"
	vlessOutbound "github.com/xtls/xray-core/proxy/vless/outbound"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

func TestAddInbound_ValidatesVlessTestseed(t *testing.T) {
	invalidCases := []struct {
		name     string
		settings string
		wantErr  string
	}{
		{
			name:     "zero at index 1",
			settings: `{"decryption":"none","testseed":[900,0,900,256],"clients":[]}`,
			wantErr:  "testseed[1] and testseed[3] must be positive integers",
		},
		{
			name:     "zero at index 3",
			settings: `{"decryption":"none","testseed":[900,500,900,0],"clients":[]}`,
			wantErr:  "testseed[1] and testseed[3] must be positive integers",
		},
		{
			name:     "negative element",
			settings: `{"decryption":"none","testseed":[900,-1,900,256],"clients":[]}`,
			wantErr:  "testseed[1] must be a non-negative 32-bit integer",
		},
		{
			name:     "fractional element",
			settings: `{"decryption":"none","testseed":[900,1.5,900,256],"clients":[]}`,
			wantErr:  "testseed[1] must be a non-negative 32-bit integer",
		},
		{
			name:     "null element",
			settings: `{"decryption":"none","testseed":[900,null,900,256],"clients":[]}`,
			wantErr:  "testseed[1] must be a non-negative 32-bit integer",
		},
		{
			name:     "string element",
			settings: `{"decryption":"none","testseed":[900,"500",900,256],"clients":[]}`,
			wantErr:  "testseed[1] must be a non-negative 32-bit integer",
		},
		{
			name:     "uint32 overflow",
			settings: `{"decryption":"none","testseed":[900,4294967296,900,256],"clients":[]}`,
			wantErr:  "testseed[1] must be a non-negative 32-bit integer",
		},
		{
			name:     "too few elements",
			settings: `{"decryption":"none","testseed":[900,500],"clients":[]}`,
			wantErr:  "testseed must have at least 4 elements, got 2",
		},
		{
			name:     "invalid element beyond index 3",
			settings: `{"decryption":"none","testseed":[900,500,900,256,"bad"],"clients":[]}`,
			wantErr:  "testseed[4] must be a non-negative 32-bit integer",
		},
		{
			name:     "not an array",
			settings: `{"decryption":"none","testseed":"bad","clients":[]}`,
			wantErr:  "testseed must be an array",
		},
		{
			name:     "per-client zero bound",
			settings: `{"decryption":"none","clients":[{"id":"5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333","email":"a@test","testseed":[900,0,900,256]}]}`,
			wantErr:  "testseed[1] and testseed[3] must be positive integers",
		},
	}

	for i, tc := range invalidCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			setupConflictDB(t)
			svc := &InboundService{}
			in := &model.Inbound{
				Tag:      "in-testseed-bad",
				Enable:   true,
				Listen:   "0.0.0.0",
				Port:     46100 + i,
				Protocol: model.VLESS,
				Settings: tc.settings,
			}
			_, _, err := svc.AddInbound(in)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("AddInbound err = %v, want substring %q", err, tc.wantErr)
			}
			if reason := wirecodec.InboundConfigReason(err); reason != wirecodec.InboundValidationFailed {
				t.Fatalf("InboundConfigReason = %q, want %q", reason, wirecodec.InboundValidationFailed)
			}
			var count int64
			if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", in.Tag).Count(&count).Error; err != nil {
				t.Fatalf("count rows: %v", err)
			}
			if count != 0 {
				t.Fatalf("rejected inbound was persisted anyway, count = %d", count)
			}
		})
	}

	validCases := []struct {
		name     string
		settings string
	}{
		{name: "standard seed", settings: `{"decryption":"none","testseed":[900,500,900,256],"clients":[]}`},
		{name: "five-element seed", settings: `{"decryption":"none","testseed":[100,50,100,30,1],"clients":[]}`},
		{name: "zero at indices 0 and 2", settings: `{"decryption":"none","testseed":[0,500,0,256],"clients":[]}`},
		{name: "empty array", settings: `{"decryption":"none","testseed":[],"clients":[]}`},
		{name: "null testseed", settings: `{"decryption":"none","testseed":null,"clients":[]}`},
		{name: "omitted testseed", settings: `{"decryption":"none","clients":[]}`},
	}

	for i, tc := range validCases {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			setupConflictDB(t)
			svc := &InboundService{}
			in := &model.Inbound{
				Tag:      "in-testseed-ok",
				Enable:   true,
				Listen:   "0.0.0.0",
				Port:     46200 + i,
				Protocol: model.VLESS,
				Settings: tc.settings,
			}
			if _, _, err := svc.AddInbound(in); err != nil {
				t.Fatalf("AddInbound(%s) unexpected error: %v", tc.settings, err)
			}
		})
	}
}

func TestUpdateInbound_RejectsInvalidVlessTestseed(t *testing.T) {
	setupConflictDB(t)
	seedInboundConflict(t, "in-46300-vless", "0.0.0.0", 46300, model.VLESS,
		`{"network":"tcp","security":"reality","realitySettings":{}}`,
		`{"decryption":"none","testseed":[900,500,900,256],"clients":[]}`)

	var existing model.Inbound
	if err := database.GetDB().Where("tag = ?", "in-46300-vless").First(&existing).Error; err != nil {
		t.Fatalf("read seeded row: %v", err)
	}

	svc := &InboundService{}
	update := existing
	update.Settings = `{"decryption":"none","testseed":[900,0,900,256],"clients":[]}`
	_, _, err := svc.UpdateInbound(&update)
	if err == nil || !strings.Contains(err.Error(), "testseed[1] and testseed[3] must be positive integers") {
		t.Fatalf("UpdateInbound err = %v, want testseed positive-bound error", err)
	}
	if reason := wirecodec.InboundConfigReason(err); reason != wirecodec.InboundValidationFailed {
		t.Fatalf("InboundConfigReason = %q, want %q", reason, wirecodec.InboundValidationFailed)
	}

	var reloaded model.Inbound
	if err := database.GetDB().First(&reloaded, existing.Id).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Settings != existing.Settings {
		t.Fatalf("UpdateInbound persisted rejected settings\ngot:  %s\nwant: %s", reloaded.Settings, existing.Settings)
	}
}

func TestCheckXrayConfig_RejectsInvalidVlessTestseed(t *testing.T) {
	svc := &XraySettingService{}

	cases := []struct {
		name    string
		tmpl    string
		wantErr string
	}{
		{
			name:    "template inbound zero bound at index 1",
			tmpl:    `{"inbounds":[{"tag":"vless-tmpl","protocol":"vless","port":443,"settings":{"decryption":"none","testseed":[900,0,900,256],"clients":[]}}]}`,
			wantErr: "testseed[1] and testseed[3] must be positive integers",
		},
		{
			name:    "template inbound per-client zero bound at index 3",
			tmpl:    `{"inbounds":[{"tag":"vless-tmpl","protocol":"vless","port":443,"settings":{"decryption":"none","clients":[{"id":"5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333","flow":"xtls-rprx-vision","testseed":[900,500,900,0]}]}}]}`,
			wantErr: "testseed[1] and testseed[3] must be positive integers",
		},
		{
			name:    "template outbound zero bound at index 1",
			tmpl:    `{"outbounds":[{"tag":"vless-out","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"b831381d-6324-4d53-ad4f-8cda48b30811","encryption":"none","flow":"xtls-rprx-vision","testseed":[900,0,900,256]},"streamSettings":{"network":"tcp","security":"tls"}}]}`,
			wantErr: "testseed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := svc.CheckXrayConfig(tc.tmpl)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CheckXrayConfig err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// Legacy DB rows and template entries saved before backend validation existed
// must have invalid VLESS testseed stripped before reaching Xray-core (#7693).
func TestGetXrayConfig_HealsInvalidVlessTestseed(t *testing.T) {
	setupConflictDB(t)

	tmpl := `{
		"inbounds": [
			{"tag": "tmpl-vless-bad", "protocol": "vless", "port": 46401, "settings": {"decryption": "none", "testseed": [900, 0, 900, 256], "clients": [{"id": "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333", "flow": "xtls-rprx-vision", "testseed": [900, 500, 900, 0]}]}}
		],
		"outbounds": [
			{"tag": "out-vless-bad", "protocol": "vless", "settings": {"address": "1.2.3.4", "port": 443, "id": "b831381d-6324-4d53-ad4f-8cda48b30811", "encryption": "none", "flow": "xtls-rprx-vision", "testseed": [900, 0, 900, 256]}, "streamSettings": {"network": "tcp", "security": "tls"}},
			{"tag": "out-vless-vnext-bad", "protocol": "vless", "settings": {"vnext": [{"address": "1.2.3.4", "port": 443, "users": [{"id": "b831381d-6324-4d53-ad4f-8cda48b30811", "encryption": "none", "flow": "xtls-rprx-vision", "testseed": [900, 500, 900, 0]}]}]}, "streamSettings": {"network": "tcp", "security": "tls"}},
			{"tag": "out-vless-five-good", "protocol": "vless", "settings": {"address": "1.2.3.4", "port": 443, "id": "b831381d-6324-4d53-ad4f-8cda48b30811", "encryption": "none", "flow": "xtls-rprx-vision", "testseed": [100, 50, 100, 30, 1]}, "streamSettings": {"network": "tcp", "security": "tls"}}
		]
	}`
	if err := database.GetDB().Where("key = ?", "xrayTemplateConfig").Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("clear template: %v", err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "xrayTemplateConfig", Value: tmpl}).Error; err != nil {
		t.Fatalf("seed template: %v", err)
	}

	seedInboundConflict(t, "in-46402-bad", "0.0.0.0", 46402, model.VLESS,
		`{"network":"tcp","security":"reality","realitySettings":{}}`,
		`{"decryption":"none","testseed":[900,0,900,256],"clients":[]}`)
	seedInboundConflict(t, "in-46403-good", "0.0.0.0", 46403, model.VLESS,
		`{"network":"tcp","security":"reality","realitySettings":{}}`,
		`{"decryption":"none","testseed":[900,500,900,256],"clients":[]}`)

	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}

	seen := map[string]bool{}
	for _, ic := range cfg.InboundConfigs {
		var settings map[string]any
		if err := json.Unmarshal(ic.Settings, &settings); err != nil {
			t.Fatalf("unmarshal inbound %s settings: %v", ic.Tag, err)
		}
		switch ic.Tag {
		case "in-46402-bad":
			seen[ic.Tag] = true
			if _, has := settings["testseed"]; has {
				t.Fatalf("panel inbound %s still carries invalid testseed: %v", ic.Tag, settings["testseed"])
			}
		case "tmpl-vless-bad":
			seen[ic.Tag] = true
			if _, has := settings["testseed"]; has {
				t.Fatalf("template inbound %s still carries invalid top-level testseed: %v", ic.Tag, settings["testseed"])
			}
			clients, _ := settings["clients"].([]any)
			if len(clients) != 1 {
				t.Fatalf("template inbound %s clients len = %d, want 1", ic.Tag, len(clients))
			}
			c, _ := clients[0].(map[string]any)
			if _, has := c["testseed"]; has {
				t.Fatalf("template inbound %s client still carries invalid testseed: %v", ic.Tag, c["testseed"])
			}
		case "in-46403-good":
			seen[ic.Tag] = true
			if _, has := settings["testseed"]; !has {
				t.Fatalf("valid inbound %s lost its testseed", ic.Tag)
			}
		}
	}
	for _, tag := range []string{"in-46402-bad", "tmpl-vless-bad", "in-46403-good"} {
		if !seen[tag] {
			t.Fatalf("inbound %s missing from generated config", tag)
		}
	}

	var outbounds []map[string]any
	if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
		t.Fatalf("unmarshal outbounds: %v", err)
	}
	seenOut := map[string]bool{}
	for _, ob := range outbounds {
		tag, _ := ob["tag"].(string)
		settings, _ := ob["settings"].(map[string]any)
		switch tag {
		case "out-vless-bad":
			seenOut[tag] = true
			if _, has := settings["testseed"]; has {
				t.Fatalf("outbound %s still carries invalid testseed: %v", tag, settings["testseed"])
			}
		case "out-vless-vnext-bad":
			seenOut[tag] = true
			vnext, _ := settings["vnext"].([]any)
			users, _ := vnext[0].(map[string]any)["users"].([]any)
			if _, has := users[0].(map[string]any)["testseed"]; has {
				t.Fatalf("outbound %s vnext user still carries invalid testseed", tag)
			}
		case "out-vless-five-good":
			seenOut[tag] = true
			if _, has := settings["testseed"]; !has {
				t.Fatalf("outbound %s lost its valid 5-element testseed", tag)
			}
		}
	}
	for _, tag := range []string{"out-vless-bad", "out-vless-vnext-bad", "out-vless-five-good"} {
		if !seenOut[tag] {
			t.Fatalf("outbound %s missing from generated config", tag)
		}
	}
}

// Save paths must reject mixed-case, JSON-escaped, duplicate, short/null, and
// arithmetic-unsafe VLESS testseed values while keeping safe seeds intact.
func TestVlessTestseed_DecoderVariantsAndOutboundConsistency(t *testing.T) {
	const uid = "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333"
	rejectInbounds := []struct {
		name     string
		settings string
	}{
		{"mixed-case Testseed zero bound", `{"decryption":"none","Testseed":[900,0,900,256],"clients":[]}`},
		{"escaped testseed zero bound", `{"decryption":"none","\u0074estseed":[900,0,900,256],"clients":[]}`},
		{"mixed-case Clients with escaped per-client testseed", `{"decryption":"none","Clients":[{"id":"` + uid + `","email":"a@test","\u0074estseed":[900,500,0,256]}]}`},
		{"duplicate keys valid then invalid", `{"decryption":"none","testseed":[900,500,900,256],"Testseed":[900,0,900,256],"clients":[]}`},
		{"duplicate keys invalid then valid", `{"decryption":"none","testseed":[900,0,900,256],"Testseed":[900,500,900,256],"clients":[]}`},
		{"negative padding arithmetic", `{"decryption":"none","testseed":[900,500,898,256],"clients":[]}`},
		{"int32 sum overflow", `{"decryption":"none","testseed":[1,2147483648,1,256],"clients":[]}`},
		{"s3 exclusive int32 overflow", `{"decryption":"none","testseed":[0,500,0,2147483649],"clients":[]}`},
	}

	for i, tc := range rejectInbounds {
		t.Run("AddInbound/"+tc.name, func(t *testing.T) {
			setupConflictDB(t)
			svc := &InboundService{}
			in := &model.Inbound{
				Tag:      "in-testseed-variant",
				Enable:   true,
				Listen:   "0.0.0.0",
				Port:     46500 + i,
				Protocol: model.VLESS,
				Settings: tc.settings,
			}
			_, _, err := svc.AddInbound(in)
			if err == nil {
				t.Fatalf("AddInbound(%s) = nil, want rejection", tc.settings)
			}
			if reason := wirecodec.InboundConfigReason(err); reason != wirecodec.InboundValidationFailed {
				t.Fatalf("InboundConfigReason = %q, want %q", reason, wirecodec.InboundValidationFailed)
			}
		})
	}

	tmplSvc := &XraySettingService{}
	rejectTemplates := []struct {
		name string
		tmpl string
	}{
		{
			name: "template inbound escaped key",
			tmpl: `{"inbounds":[{"tag":"vless-tmpl","protocol":"vless","port":443,"settings":{"decryption":"none","\u0074estseed":[900,500,0,256],"clients":[]}}]}`,
		},
		{
			name: "template outbound simplified short array",
			tmpl: `{"outbounds":[{"tag":"vless-out","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[900,500]},"streamSettings":{"network":"tcp","security":"tls"}}]}`,
		},
		{
			name: "template outbound simplified null element",
			tmpl: `{"outbounds":[{"tag":"vless-out","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[0,500,null,256]},"streamSettings":{"network":"tcp","security":"tls"}}]}`,
		},
		{
			name: "template outbound vnext null element",
			tmpl: `{"outbounds":[{"tag":"vless-out","protocol":"vless","settings":{"vnext":[{"address":"1.2.3.4","port":443,"users":[{"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[100,50,100,30,null]}]}]},"streamSettings":{"network":"tcp","security":"tls"}}]}`,
		},
		{
			name: "template outbound arithmetic unsafe",
			tmpl: `{"outbounds":[{"tag":"vless-out","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","Testseed":[900,500,0,256]},"streamSettings":{"network":"tcp","security":"tls"}}]}`,
		},
	}
	for _, tc := range rejectTemplates {
		t.Run("CheckXrayConfig/"+tc.name, func(t *testing.T) {
			if err := tmplSvc.CheckXrayConfig(tc.tmpl); err == nil {
				t.Fatalf("CheckXrayConfig = nil, want rejection for %s", tc.name)
			}
		})
	}

	// Accepted safe template outbounds must survive GetXrayConfig unchanged.
	goodTmpl := `{
		"outbounds": [
			{"tag": "out-safe-bound", "protocol": "vless", "settings": {"address": "1.2.3.4", "port": 443, "id": "` + uid + `", "encryption": "none", "flow": "xtls-rprx-vision", "testseed": [1, 500, 0, 256]}, "streamSettings": {"network": "tcp", "security": "tls"}},
			{"tag": "out-safe-vnext", "protocol": "vless", "settings": {"vnext": [{"address": "1.2.3.4", "port": 443, "users": [{"id": "` + uid + `", "encryption": "none", "flow": "xtls-rprx-vision", "testseed": [100, 50, 99, 30, 1]}]}]}, "streamSettings": {"network": "tcp", "security": "tls"}},
			{"tag": "direct", "protocol": "freedom"}
		]
	}`
	if err := tmplSvc.CheckXrayConfig(goodTmpl); err != nil {
		t.Fatalf("CheckXrayConfig(goodTmpl): %v", err)
	}
	setupConflictDB(t)
	if err := database.GetDB().Where("key = ?", "xrayTemplateConfig").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "xrayTemplateConfig", Value: goodTmpl}).Error; err != nil {
		t.Fatal(err)
	}
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	var outRaw []json.RawMessage
	if err := json.Unmarshal(cfg.OutboundConfigs, &outRaw); err != nil {
		t.Fatalf("unmarshal outbounds: %v", err)
	}
	wantOutSeeds := map[string][]uint32{
		"out-safe-bound": {1, 500, 0, 256},
		"out-safe-vnext": {100, 50, 99, 30, 1},
	}
	for _, raw := range outRaw {
		detour := new(conf.OutboundDetourConfig)
		if err := json.Unmarshal(raw, detour); err != nil {
			t.Fatalf("unmarshal outbound detour: %v", err)
		}
		wantSeed, ok := wantOutSeeds[detour.Tag]
		if !ok {
			continue
		}
		built, err := detour.Build()
		if err != nil {
			t.Fatalf("outbound %s Build: %v", detour.Tag, err)
		}
		inst, err := built.ProxySettings.GetInstance()
		if err != nil {
			t.Fatalf("outbound %s GetInstance: %v", detour.Tag, err)
		}
		memUser, err := inst.(*vlessOutbound.Config).Vnext.User.ToMemoryUser()
		if err != nil {
			t.Fatalf("outbound %s ToMemoryUser: %v", detour.Tag, err)
		}
		if gotSeed := memUser.Account.(*vless.MemoryAccount).Testseed; !slices.Equal(gotSeed, wantSeed) {
			t.Fatalf("outbound %s decoded Testseed = %v, want %v", detour.Tag, gotSeed, wantSeed)
		}
		delete(wantOutSeeds, detour.Tag)
	}
	if len(wantOutSeeds) != 0 {
		t.Fatalf("missing outbounds after GetXrayConfig: %v", wantOutSeeds)
	}
}

// Legacy DB/template entries using mixed-case, escaped, duplicate, or unsafe
// testseeds must heal to safe pinned-core configs without rewriting stored rows.
func TestGetXrayConfig_HealsKeyVariantsAndPreservesStoredLegacyRows(t *testing.T) {
	setupConflictDB(t)
	const uid = "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333"
	const legacyInboundSettings = `{"decryption":"none","testseed":[900,500,900,256],"Testseed":[900,500,0,256],"clients":[{"id":"` + uid + `","email":"u@test","flow":"xtls-rprx-vision","enable":true}]}`
	const legacyDupValidSettings = `{"decryption":"none","testseed":[900,0,900,256],"Testseed":[100,50,100,30],"clients":[{"id":"` + uid + `","email":"u2@test","flow":"xtls-rprx-vision","enable":true}]}`
	const legacyTemplate = `{
		"inbounds": [
			{"tag":"tmpl-dup-valid-wins","protocol":"vless","port":46601,"settings":{"decryption":"none","testseed":[900,0,900,256],"Testseed":[100,50,100,30],"clients":[{"id":"` + uid + `","flow":"xtls-rprx-vision"}]}}
		],
		"outbounds": [
			{"tag":"out-escaped-bad","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","\u0074estseed":[0,500,null,256]},"streamSettings":{"network":"tcp","security":"tls"}},
			{"tag":"out-vnext-mixed-bad","protocol":"vless","settings":{"Vnext":[{"address":"1.2.3.4","port":443,"Users":[{"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","Testseed":[900,500,0,256]}]}]},"streamSettings":{"network":"tcp","security":"tls"}},
			{"tag":"out-dup-valid-wins","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[900,0,900,256],"Testseed":[100,50,100,30]},"streamSettings":{"network":"tcp","security":"tls"}},
			{"tag":"direct","protocol":"freedom"}
		]
	}`
	if err := database.GetDB().Where("key = ?", "xrayTemplateConfig").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "xrayTemplateConfig", Value: legacyTemplate}).Error; err != nil {
		t.Fatal(err)
	}
	seedLegacyWithClient := func(tag string, port int, email, settings string) {
		seedInboundConflict(t, tag, "0.0.0.0", port, model.VLESS,
			`{"network":"tcp","security":"reality","realitySettings":{}}`, settings)
		var ib model.Inbound
		if err := database.GetDB().Where("tag = ?", tag).First(&ib).Error; err != nil {
			t.Fatal(err)
		}
		cl := &model.ClientRecord{Email: email, Enable: true, UUID: uid, Flow: "xtls-rprx-vision"}
		if err := database.GetDB().Create(cl).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.ClientInbound{ClientId: cl.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatal(err)
		}
	}
	seedLegacyWithClient("in-46602-legacy", 46602, "u@test", legacyInboundSettings)
	seedLegacyWithClient("in-46603-dup-valid", 46603, "u2@test", legacyDupValidSettings)

	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}

	wantIn := map[string][]uint32{
		"in-46602-legacy":     nil,
		"in-46603-dup-valid":  {100, 50, 100, 30},
		"tmpl-dup-valid-wins": {100, 50, 100, 30},
	}
	for _, ic := range cfg.InboundConfigs {
		wantSeed, ok := wantIn[ic.Tag]
		if !ok {
			continue
		}
		var parsed conf.VLessInboundConfig
		if err := json.Unmarshal(ic.Settings, &parsed); err != nil {
			t.Fatalf("inbound %s unmarshal: %v", ic.Tag, err)
		}
		msg, err := parsed.Build()
		if err != nil {
			t.Fatalf("inbound %s Build: %v", ic.Tag, err)
		}
		memUser, err := msg.(*vlessInbound.Config).Users[0].ToMemoryUser()
		if err != nil {
			t.Fatalf("inbound %s ToMemoryUser: %v", ic.Tag, err)
		}
		gotSeed := memUser.Account.(*vless.MemoryAccount).Testseed
		if !slices.Equal(gotSeed, wantSeed) {
			t.Fatalf("inbound %s effective Testseed = %v, want %v", ic.Tag, gotSeed, wantSeed)
		}
		delete(wantIn, ic.Tag)
	}
	if len(wantIn) != 0 {
		t.Fatalf("missing inbounds in config: %v", wantIn)
	}

	var outRaw []json.RawMessage
	if err := json.Unmarshal(cfg.OutboundConfigs, &outRaw); err != nil {
		t.Fatalf("unmarshal outbounds: %v", err)
	}
	wantOut := map[string][]uint32{
		"out-escaped-bad":     nil,
		"out-vnext-mixed-bad": nil,
		"out-dup-valid-wins":  {100, 50, 100, 30},
	}
	sawDirect := false
	for _, raw := range outRaw {
		detour := new(conf.OutboundDetourConfig)
		if err := json.Unmarshal(raw, detour); err != nil {
			t.Fatalf("outbound unmarshal: %v", err)
		}
		if detour.Tag == "direct" {
			sawDirect = true
			continue
		}
		wantSeed, ok := wantOut[detour.Tag]
		if !ok {
			continue
		}
		built, err := detour.Build()
		if err != nil {
			t.Fatalf("outbound %s Build: %v", detour.Tag, err)
		}
		inst, err := built.ProxySettings.GetInstance()
		if err != nil {
			t.Fatalf("outbound %s GetInstance: %v", detour.Tag, err)
		}
		memUser, err := inst.(*vlessOutbound.Config).Vnext.User.ToMemoryUser()
		if err != nil {
			t.Fatalf("outbound %s ToMemoryUser: %v", detour.Tag, err)
		}
		gotSeed := memUser.Account.(*vless.MemoryAccount).Testseed
		if !slices.Equal(gotSeed, wantSeed) {
			t.Fatalf("outbound %s effective Testseed = %v, want %v", detour.Tag, gotSeed, wantSeed)
		}
		delete(wantOut, detour.Tag)
	}
	if !sawDirect || len(wantOut) != 0 {
		t.Fatalf("outbounds check incomplete: sawDirect=%v missing=%v", sawDirect, wantOut)
	}

	// Stored DB row and template setting must remain untouched (no persistence rewrite).
	var row model.Inbound
	if err := database.GetDB().Where("tag = ?", "in-46602-legacy").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Settings != legacyInboundSettings {
		t.Fatalf("stored DB inbound was unexpectedly rewritten:\ngot:  %s\nwant: %s", row.Settings, legacyInboundSettings)
	}
	var tmplRow model.Setting
	if err := database.GetDB().Where("key = ?", "xrayTemplateConfig").First(&tmplRow).Error; err != nil {
		t.Fatal(err)
	}
	if tmplRow.Value != legacyTemplate {
		t.Fatal("stored xrayTemplateConfig was unexpectedly rewritten")
	}
}

// Subscription filtering must drop unsafe VLESS outbounds (including short/null/
// arithmetic-unsafe testseeds) while keeping healthy outbounds intact.
func TestFilterOutboundsRejectedByCore_VlessTestseed(t *testing.T) {
	const uid = "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333"
	mkVless := func(tag string, seed any) map[string]any {
		settings := map[string]any{
			"address":    "1.2.3.4",
			"port":       443,
			"id":         uid,
			"encryption": "none",
			"flow":       "xtls-rprx-vision",
		}
		if seed != nil {
			settings["testseed"] = seed
		}
		return map[string]any{
			"tag":            tag,
			"protocol":       "vless",
			"settings":       settings,
			"streamSettings": map[string]any{"network": "tcp", "security": "tls"},
		}
	}
	kept, dropped := filterOutboundsRejectedByCore("sub-testseed", []any{
		mkVless("healthy-vless", []any{900, 500, 900, 256}),
		mkVless("bad-short", []any{900, 500}),
		mkVless("bad-null-elem", []any{0, 500, nil, 256}),
		mkVless("bad-neg-pad", []any{900, 500, 0, 256}),
		map[string]any{"tag": "healthy-direct", "protocol": "freedom"},
	})
	if len(dropped) != 3 {
		t.Fatalf("dropped = %v (len %d), want 3 rejected outbounds", dropped, len(dropped))
	}
	var keptTags []string
	for _, ob := range kept {
		keptTags = append(keptTags, ob.(map[string]any)["tag"].(string))
	}
	if !slices.Equal(keptTags, []string{"healthy-vless", "healthy-direct"}) {
		t.Fatalf("kept tags = %v, want [healthy-vless healthy-direct]", keptTags)
	}
}

// Legacy row policy: full UpdateInbound refuses to persist invalid testseed even
// on remark edits, while client CRUD still operates on unrelated healthy clients.
func TestLegacyVlessInbound_SaveValidationAndClientOperationsPolicy(t *testing.T) {
	setupConflictDB(t)
	const existingUID = "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333"
	const legacySettings = `{"decryption":"none","testseed":[900,500,0,256],"clients":[{"id":"` + existingUID + `","email":"orig@test","flow":"xtls-rprx-vision","enable":true}]}`
	seedInboundConflict(t, "in-46700-legacy", "0.0.0.0", 46700, model.VLESS,
		`{"network":"tcp","security":"reality","realitySettings":{}}`, legacySettings)

	var existing model.Inbound
	if err := database.GetDB().Where("tag = ?", "in-46700-legacy").First(&existing).Error; err != nil {
		t.Fatal(err)
	}

	// 1. Unrelated full inbound edit (remark only) still enforces save validation.
	inSvc := &InboundService{}
	remarkEdit := existing
	remarkEdit.Remark = "renamed-legacy"
	if _, _, err := inSvc.UpdateInbound(&remarkEdit); err == nil {
		t.Fatal("UpdateInbound on legacy invalid testseed succeeded, want InboundValidationFailed")
	} else if reason := wirecodec.InboundConfigReason(err); reason != wirecodec.InboundValidationFailed {
		t.Fatalf("InboundConfigReason = %q, want %q", reason, wirecodec.InboundValidationFailed)
	}

	// 2. Direct FromNodeSync push of invalid testseed to a Slave is still rejected.
	syncSvc := &InboundService{FromNodeSync: true}
	if _, _, err := syncSvc.AddInbound(&model.Inbound{
		Tag:      "in-46701-sync-bad",
		Enable:   true,
		Listen:   "0.0.0.0",
		Port:     46701,
		Protocol: model.VLESS,
		Settings: legacySettings,
	}); err == nil {
		t.Fatal("FromNodeSync AddInbound with invalid testseed succeeded, want InboundValidationFailed")
	} else if reason := wirecodec.InboundConfigReason(err); reason != wirecodec.InboundValidationFailed {
		t.Fatalf("FromNodeSync InboundConfigReason = %q, want %q", reason, wirecodec.InboundValidationFailed)
	}

	// 3. Client CRUD on the legacy row: adding a healthy client succeeds while
	// adding or updating a client with an invalid per-client testseed is rejected.
	clientSvc := &ClientService{}
	if _, err := clientSvc.AddInboundClient(inSvc, &model.Inbound{
		Id:       existing.Id,
		Settings: `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"healthy@test","flow":"xtls-rprx-vision","enable":true}]}`,
	}); err != nil {
		t.Fatalf("AddInboundClient healthy client on legacy inbound failed: %v", err)
	}
	if _, err := clientSvc.AddInboundClient(inSvc, &model.Inbound{
		Id:       existing.Id,
		Settings: `{"clients":[{"id":"22222222-2222-4222-8222-222222222222","email":"badclient@test","flow":"xtls-rprx-vision","enable":true,"testseed":[900,500,0,256]}]}`,
	}); err == nil {
		t.Fatal("AddInboundClient with invalid per-client testseed succeeded, want error")
	}
	if _, err := clientSvc.UpdateInboundClient(inSvc, &model.Inbound{
		Id:       existing.Id,
		Settings: `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"healthy@test","flow":"xtls-rprx-vision","enable":true,"testseed":[900,0,900,256]}]}`,
	}, "healthy@test"); err == nil {
		t.Fatal("UpdateInboundClient with invalid per-client testseed succeeded, want error")
	}
}
