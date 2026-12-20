package service

import (
	"encoding/json"
	"strings"
	"testing"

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
