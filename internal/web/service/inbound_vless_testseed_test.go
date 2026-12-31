package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy/vless"
	vlessInbound "github.com/xtls/xray-core/proxy/vless/inbound"
	vlessOutbound "github.com/xtls/xray-core/proxy/vless/outbound"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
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
			if _, has := settings["testseed"]; has || settings["id"] != "b831381d-6324-4d53-ad4f-8cda48b30811" {
				t.Fatalf("outbound %s settings = %v, want the flat user without its invalid testseed", tag, settings)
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

func TestGetXrayConfig_HealsLegacyOutboundBeforeToggleProjection(t *testing.T) {
	setupConflictDB(t)
	const uid = "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333"
	const valid = `[100,50,100,30]`
	const bad = `[100.0,50,100,30]`
	vless := func(tag, metadata, seeds string) string {
		return `{"tag":` + strconv.Quote(tag) + `,"protocol":"vless",` + metadata +
			`"settings":{"address":"192.0.2.1","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision",` + seeds +
			`},"streamSettings":{"network":"tcp","security":"tls"}}`
	}
	legacy := `{"tag":"legacy","protocol":"vless","settings":{"vnext":[{"address":"192.0.2.1","port":443,
		"users":[{"id":"` + uid + `","encryption":"none","testseed":` + bad + `}]}]},
		"streamSettings":{"network":"tcp","security":"tls"}}`
	for _, tc := range []struct {
		name, metadata, extra string
	}{
		{"unrelated disabled outbound", "", `,{"tag":"disabled","protocol":"freedom","enabled":false}`},
		{"explicit enabled", `"enabled":true,`, ""},
		{"re-enabled", "", `,{"tag":"disabled","protocol":"freedom","enabled":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := `{"outbounds":[` +
				vless("valid-last", tc.metadata, `"testseed":`+bad+`,"Testseed":`+valid) + "," +
				vless("invalid-last", "", `"Testseed":`+valid+`,"testseed":`+bad) + "," +
				vless("float", "", `"testseed":`+bad) + "," +
				vless("valid", "", `"testseed":`+valid) + "," + legacy + tc.extra + `],"routing":{"rules":[]}}`
			settings := &SettingService{}
			if err := settings.saveSetting("xrayTemplateConfig", tmpl); err != nil {
				t.Fatal(err)
			}
			cfg, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			var outbounds []struct {
				Tag      string
				Settings struct{ Testseed []uint32 }
			}
			if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
				t.Fatal(err)
			}
			for i, want := range [][]uint32{{100, 50, 100, 30}, nil, nil, {100, 50, 100, 30}} {
				if !slices.Equal(outbounds[i].Settings.Testseed, want) {
					t.Errorf("outbound %s testseed = %v, want %v", outbounds[i].Tag, outbounds[i].Settings.Testseed, want)
				}
			}
			if strings.Contains(string(cfg.OutboundConfigs), "100.0") ||
				strings.Count(strings.ToLower(string(cfg.OutboundConfigs)), `"testseed"`) != 2 {
				t.Errorf("invalid legacy seed survived: %s", cfg.OutboundConfigs)
			}
			if got, err := settings.GetXrayConfigTemplate(); err != nil || got != tmpl {
				t.Fatal("healing unexpectedly wrote to the stored template")
			}
		})
	}
}

// Legacy outbound testseed healing must run on raw template bytes before
// healOutboundStreams round-trips through map[string]any and sorts keys or rewrites floats.
func TestGetXrayConfig_HealsLegacyOutboundBeforeStreamRewrite(t *testing.T) {
	setupConflictDB(t)
	const uid = "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333"
	const tmpl = `{
		"outbounds": [
			{"tag":"out-dup-safe-order","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[900,500,900,256],"Testseed":[100,50,100,30]},"streamSettings":{"network":"tcp","security":"tls"}},
			{"tag":"out-raw-float-token","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[100.0,50,100,30]},"streamSettings":{"network":"tcp","security":"tls"}},
			{"tag":"out-legacy-xhttp","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none"},"streamSettings":{"network":"xhttp","security":"tls","xhttpSettings":{"sessionPlacement":"header","sessionKey":"X-Sid"}}},
			{"tag":"direct","protocol":"freedom"}
		],
		"routing": {
			"rules": [
				{"type":"field","outboundTag":"out-dup-safe-order","domain":["example.test"]},
				{"type":"field","outboundTag":"sub-float-seed","domain":["sub.example.test"]}
			]
		}
	}`
	if err := database.GetDB().Where("key = ?", "xrayTemplateConfig").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "xrayTemplateConfig", Value: tmpl}).Error; err != nil {
		t.Fatal(err)
	}
	// Stored subscription snapshots heal malformed or duplicate seeds in place so
	// routing targets and prepended default order survive, while unrelated rejections stay dropped.
	const prependSubJSON = `[{"tag":"sub-prepend-healed","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[900,500,900,256],"Testseed":[100,50,100,30]},"streamSettings":{"network":"tcp","security":"tls"}}]`
	const prependSubIdentities = `{"vless-prepend-1":"sub-prepend-healed"}`
	prependSub := &model.OutboundSubscription{
		Remark:               "legacy-prepend-sub",
		Url:                  "https://example.test/sub-prepend",
		Enabled:              true,
		Prepend:              true,
		Priority:             0,
		LastFetchedOutbounds: prependSubJSON,
		LinkIdentities:       prependSubIdentities,
	}
	if err := database.GetDB().Create(prependSub).Error; err != nil {
		t.Fatal(err)
	}
	const appendSubJSON = `[` +
		`{"tag":"sub-float-seed","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[100.0,50,100,30]},"streamSettings":{"network":"tcp","security":"tls"}},` +
		`{"tag":"sub-dup-same","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[100,50,100,30],"Testseed":[100,50,100,30]},"streamSettings":{"network":"tcp","security":"tls"}},` +
		`{"tag":"sub-dup-order","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[900,500,900,256],"Testseed":[100,50,100,30]},"streamSettings":{"network":"tcp","security":"tls"}},` +
		`{"tag":"sub-unencrypted-rejected","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none"},"streamSettings":{"network":"tcp","security":"none"}},` +
		`{"tag":"sub-healthy","protocol":"vless","settings":{"address":"1.2.3.4","port":443,"id":"` + uid + `","encryption":"none","flow":"xtls-rprx-vision","testseed":[100,50,100,30]},"streamSettings":{"network":"tcp","security":"tls"}}` +
		`]`
	const appendSubIdentities = `{"vless-append-1":"sub-float-seed"}`
	appendSub := &model.OutboundSubscription{
		Remark:               "legacy-append-sub",
		Url:                  "https://example.test/sub-append",
		Enabled:              true,
		Priority:             1,
		LastFetchedOutbounds: appendSubJSON,
		LinkIdentities:       appendSubIdentities,
	}
	if err := database.GetDB().Create(appendSub).Error; err != nil {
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
	var gotOrder []string
	gotSeeds := map[string][]uint32{}
	var xhttpHealed bool
	for _, raw := range outRaw {
		detour := new(conf.OutboundDetourConfig)
		if err := json.Unmarshal(raw, detour); err != nil {
			t.Fatalf("unmarshal detour: %v", err)
		}
		gotOrder = append(gotOrder, detour.Tag)
		if detour.Tag == "out-legacy-xhttp" {
			var ob map[string]any
			if err := json.Unmarshal(raw, &ob); err != nil {
				t.Fatal(err)
			}
			ss, _ := ob["streamSettings"].(map[string]any)
			xh, _ := ss["xhttpSettings"].(map[string]any)
			if xh["sessionIDPlacement"] == "header" && xh["sessionIDKey"] == "X-Sid" && xh["sessionPlacement"] == nil {
				xhttpHealed = true
			}
			continue
		}
		if detour.Protocol != "vless" {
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
		gotSeeds[detour.Tag] = memUser.Account.(*vless.MemoryAccount).Testseed
	}
	wantOrder := []string{
		"sub-prepend-healed",
		"out-dup-safe-order",
		"out-raw-float-token",
		"out-legacy-xhttp",
		"direct",
		"sub-float-seed",
		"sub-dup-same",
		"sub-dup-order",
		"sub-healthy",
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("outbound tags/order = %v, want %v", gotOrder, wantOrder)
	}
	if !xhttpHealed {
		t.Fatal("expected out-legacy-xhttp stream settings to be healed")
	}
	wantSeeds := map[string][]uint32{
		"sub-prepend-healed":  {100, 50, 100, 30},
		"out-dup-safe-order":  {100, 50, 100, 30},
		"out-raw-float-token": nil,
		"sub-float-seed":      nil,
		"sub-dup-same":        {100, 50, 100, 30},
		"sub-dup-order":       {100, 50, 100, 30},
		"sub-healthy":         {100, 50, 100, 30},
	}
	for tag, wantSeed := range wantSeeds {
		if !slices.Equal(gotSeeds[tag], wantSeed) {
			t.Fatalf("outbound %s Testseed = %v, want %v", tag, gotSeeds[tag], wantSeed)
		}
	}
	if !strings.Contains(string(cfg.RouterConfig), `"out-dup-safe-order"`) || !strings.Contains(string(cfg.RouterConfig), `"sub-float-seed"`) {
		t.Fatalf("routing rules lost outbound reference: %s", cfg.RouterConfig)
	}
	var tmplRow model.Setting
	if err := database.GetDB().Where("key = ?", "xrayTemplateConfig").First(&tmplRow).Error; err != nil {
		t.Fatal(err)
	}
	if tmplRow.Value != tmpl {
		t.Fatal("stored xrayTemplateConfig was unexpectedly modified")
	}
	for _, check := range []struct {
		id         int
		wantJSON   string
		wantIdents string
	}{
		{prependSub.Id, prependSubJSON, prependSubIdentities},
		{appendSub.Id, appendSubJSON, appendSubIdentities},
	} {
		var subRow model.OutboundSubscription
		if err := database.GetDB().First(&subRow, check.id).Error; err != nil {
			t.Fatal(err)
		}
		if subRow.LastFetchedOutbounds != check.wantJSON || subRow.LinkIdentities != check.wantIdents {
			t.Fatalf("stored subscription %d was unexpectedly rewritten", check.id)
		}
	}
}

// Direct GenXrayInboundConfig and full GetXrayConfig must produce identical
// effective VLESS seeds even when normalizeVlessFallbacks or map projection rewrites JSON.
func TestGetXrayConfig_MatchesGenXrayInboundConfigAcrossFallbacksAndRawTokens(t *testing.T) {
	setupConflictDB(t)
	const uid = "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333"
	const disabledUID = "11111111-1111-4111-8111-111111111111"

	cases := []struct {
		tag      string
		port     int
		email    string
		settings string
		wantSeed []uint32
	}{
		{
			tag:      "in-raw-float-empty-fb",
			port:     46801,
			email:    "float@test",
			settings: `{"decryption":"none","fallbacks":[],"testseed":[100.0,50,100,30],"clients":[{"id":"` + uid + `","email":"float@test","flow":"xtls-rprx-vision","enable":true}]}`,
		},
		{
			tag:      "in-empty-fb-dup-safe",
			port:     46802,
			email:    "dupfb@test",
			settings: `{"decryption":"none","fallbacks":[],"testseed":[900,500,900,256],"Testseed":[100,50,100,30],"clients":[{"id":"` + uid + `","email":"dupfb@test","flow":"xtls-rprx-vision","enable":true}]}`,
			wantSeed: []uint32{100, 50, 100, 30},
		},
		{
			tag:      "in-escaped-valid",
			port:     46803,
			email:    "esc@test",
			settings: `{"decryption":"none","\u0074estseed":[1,500,0,256],"clients":[{"id":"` + uid + `","email":"esc@test","flow":"xtls-rprx-vision","enable":true}]}`,
			wantSeed: []uint32{1, 500, 0, 256},
		},
		{
			tag:      "in-absent-seed",
			port:     46804,
			email:    "abs@test",
			settings: `{"decryption":"none","clients":[{"id":"` + uid + `","email":"abs@test","flow":"xtls-rprx-vision","enable":true}]}`,
		},
	}

	decodeInboundSeed := func(t *testing.T, raw []byte) ([]uint32, int) {
		t.Helper()
		var parsed conf.VLessInboundConfig
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("unmarshal VLessInboundConfig(%s): %v", raw, err)
		}
		msg, err := parsed.Build()
		if err != nil {
			t.Fatalf("VLessInboundConfig.Build(%s): %v", raw, err)
		}
		users := msg.(*vlessInbound.Config).Users
		if len(users) == 0 {
			return nil, 0
		}
		memUser, err := users[0].ToMemoryUser()
		if err != nil {
			t.Fatalf("ToMemoryUser: %v", err)
		}
		return memUser.Account.(*vless.MemoryAccount).Testseed, len(users)
	}

	seededByTag := map[string]model.Inbound{}
	for _, tc := range cases {
		seedInboundConflict(t, tc.tag, "0.0.0.0", tc.port, model.VLESS,
			`{"network":"tcp","security":"reality","realitySettings":{}}`, tc.settings)
		var ib model.Inbound
		if err := database.GetDB().Where("tag = ?", tc.tag).First(&ib).Error; err != nil {
			t.Fatal(err)
		}
		seededByTag[tc.tag] = ib
		cl := &model.ClientRecord{Email: tc.email, Enable: true, UUID: uid, Flow: "xtls-rprx-vision"}
		if err := database.GetDB().Create(cl).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.ClientInbound{ClientId: cl.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatal(err)
		}
		// Add a disabled client on the first inbound to verify enable filtering still applies.
		if tc.tag == "in-raw-float-empty-fb" {
			dis := &model.ClientRecord{Email: "disabled@test", Enable: true, UUID: disabledUID, Flow: "xtls-rprx-vision"}
			if err := database.GetDB().Create(dis).Error; err != nil {
				t.Fatal(err)
			}
			if err := database.GetDB().Model(dis).Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
			if err := database.GetDB().Create(&model.ClientInbound{ClientId: dis.Id, InboundId: ib.Id}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	// Seed a non-VLESS inbound and a move-staged legacy VLESS draft to verify both coexist cleanly.
	seedInboundConflict(t, "in-nonvless-vmess", "0.0.0.0", 46805, model.VMESS,
		`{"network":"tcp","security":"none"}`, `{"testseed":[900,0,900,256],"clients":[]}`)
	stagedReceipt := &model.InboundMoveParticipant{
		OperationID:  "move-legacy-testseed",
		Role:         inboundmove.Destination,
		Resource:     "tag:in-staged-legacy",
		KeepDisabled: true,
	}
	if err := database.GetDB().Create(stagedReceipt).Error; err != nil {
		t.Fatal(err)
	}
	if err := stageMoveParticipantInbound(database.GetDB(), stagedReceipt, &MoveStagePayload{
		Inbound: model.Inbound{
			Tag:            "in-staged-legacy",
			Enable:         false,
			Listen:         "0.0.0.0",
			Port:           46806,
			Protocol:       model.VLESS,
			Settings:       `{"decryption":"none","testseed":[900,500,0,256],"clients":[]}`,
			StreamSettings: `{"network":"tcp","security":"reality","realitySettings":{}}`,
		},
		Clients: []model.Client{{ID: uid, Email: "moved@test", Flow: "xtls-rprx-vision", Enable: true}},
	}); err != nil {
		t.Fatalf("stageMoveParticipantInbound: %v", err)
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", stagedReceipt.LocalInboundID).Update("enable", true).Error; err != nil {
		t.Fatal(err)
	}

	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	byTag := map[string][]byte{}
	for _, ic := range cfg.InboundConfigs {
		byTag[ic.Tag] = ic.Settings
	}

	for _, tc := range cases {
		ib := seededByTag[tc.tag]
		directSeed, _ := decodeInboundSeed(t, ib.GenXrayInboundConfig().Settings)
		fullRaw, ok := byTag[tc.tag]
		if !ok {
			t.Fatalf("inbound %s missing from GetXrayConfig", tc.tag)
		}
		fullSeed, userCount := decodeInboundSeed(t, fullRaw)
		if userCount != 1 {
			t.Fatalf("inbound %s active users = %d, want 1", tc.tag, userCount)
		}
		if !slices.Equal(directSeed, tc.wantSeed) {
			t.Fatalf("inbound %s direct GenXrayInboundConfig seed = %v, want %v", tc.tag, directSeed, tc.wantSeed)
		}
		if !slices.Equal(fullSeed, tc.wantSeed) {
			t.Fatalf("inbound %s full GetXrayConfig seed = %v, want %v (direct=%v)", tc.tag, fullSeed, tc.wantSeed, directSeed)
		}
		var reloaded model.Inbound
		if err := database.GetDB().First(&reloaded, ib.Id).Error; err != nil {
			t.Fatal(err)
		}
		if reloaded.Settings != tc.settings {
			t.Fatalf("inbound %s DB row was unexpectedly rewritten", tc.tag)
		}
	}
	if got := string(byTag["in-nonvless-vmess"]); !strings.Contains(got, `"testseed"`) {
		t.Fatalf("non-VLESS inbound lost its unrelated testseed field: %s", got)
	}
	stagedSeed, stagedUsers := decodeInboundSeed(t, byTag["in-staged-legacy"])
	if stagedUsers != 1 || len(stagedSeed) != 0 {
		t.Fatalf("moved legacy inbound activation got users=%d seed=%v, want 1 and empty", stagedUsers, stagedSeed)
	}
}

// End-to-end node reconciliation must deliver sanitized legacy rows across both
// Form and Protobuf wire paths, converge without retries, and still reject raw unsafe pushes.
func TestRemoteReconcileHealsLegacyVlessTestseedEndToEnd(t *testing.T) {
	const uid = "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333"
	for _, useProto := range []bool{false, true} {
		mode := "form"
		if useProto {
			mode = "protobuf"
		}
		t.Run(mode, func(t *testing.T) {
			setupConflictDB(t)
			const nodeID = 2
			const legacySettings = `{"decryption":"none","testseed":[900,500,0,256],"clients":[{"id":"` + uid + `","email":"alice@test","flow":"xtls-rprx-vision","enable":true}]}`

			var addCalls atomic.Int32
			var sawProto atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if useProto {
					w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
				}
				switch r.URL.Path {
				case "/panel/api/inbounds/list", "/panel/api/inbounds/options", "/panel/api/inbounds/catalog":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"success":true,"obj":[]}`)
					return
				case "/panel/api/inbounds/add":
					addCalls.Add(1)
					var received model.Inbound
					isPB := strings.HasPrefix(r.Header.Get("Content-Type"), wirecodec.MediaTypeProtobuf)
					if isPB {
						sawProto.Store(true)
						body, err := io.ReadAll(r.Body)
						if err != nil {
							t.Errorf("read proto body: %v", err)
							http.Error(w, "read error", http.StatusBadRequest)
							return
						}
						var pbReq nodepb.InboundConfigPushRequest
						if err := proto.Unmarshal(body, &pbReq); err != nil {
							t.Errorf("unmarshal proto: %v", err)
							http.Error(w, "bad proto", http.StatusBadRequest)
							return
						}
						panelruntime.InboundConfigPushFromProto(&pbReq, &received)
					} else {
						if err := r.ParseForm(); err != nil {
							http.Error(w, "bad form", http.StatusBadRequest)
							return
						}
						port, _ := strconv.Atoi(r.FormValue("port"))
						received = model.Inbound{
							Remark:         r.FormValue("remark"),
							Enable:         r.FormValue("enable") == "true",
							Listen:         r.FormValue("listen"),
							Port:           port,
							Protocol:       model.Protocol(r.FormValue("protocol")),
							Settings:       r.FormValue("settings"),
							StreamSettings: r.FormValue("streamSettings"),
							Tag:            r.FormValue("tag"),
							Sniffing:       r.FormValue("sniffing"),
						}
					}
					saved, _, err := (&InboundService{FromNodeSync: true}).AddInbound(&received)
					if err != nil {
						reason := wirecodec.InboundConfigReason(err)
						if isPB {
							raw, _ := proto.Marshal(&nodepb.Envelope{Success: false, Msg: reason.Error(), Code: string(reason)})
							w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
							_, _ = w.Write(raw)
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "msg": reason.Error(), "code": reason})
						return
					}
					if isPB {
						raw, _ := proto.Marshal(&nodepb.Envelope{
							Success: true,
							Obj:     &nodepb.Envelope_Inbound{Inbound: &nodepb.Inbound{Id: int64(saved.Id), Tag: saved.Tag}},
						})
						w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
						_, _ = w.Write(raw)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"success":true,"obj":{"id":%d,"tag":%q}}`, saved.Id, saved.Tag)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, _ := strconv.Atoi(u.Port())
			node := &model.Node{
				Id:                  nodeID,
				Name:                "slave-1",
				Scheme:              "http",
				Address:             u.Hostname(),
				Port:                port,
				BasePath:            "/",
				ApiToken:            "secret-token",
				Enable:              true,
				AllowPrivateAddress: true,
			}
			if err := database.GetDB().Create(node).Error; err != nil {
				t.Fatal(err)
			}
			nid := nodeID
			masterLegacy := &model.Inbound{
				UserId:         1,
				NodeID:         &nid,
				Tag:            "n2-in-46900-legacy",
				Enable:         true,
				Listen:         "0.0.0.0",
				Port:           46900,
				Protocol:       model.VLESS,
				Settings:       legacySettings,
				StreamSettings: `{"network":"tcp","security":"reality","realitySettings":{"target":"example.com:443","serverNames":["example.com"],"privateKey":"uP0jDRHlN2lkWl8KF6GkyG8vDcRSoKgBvJqKLkm7vVo","shortIds":[""]}}`,
			}
			if err := database.GetDB().Create(masterLegacy).Error; err != nil {
				t.Fatal(err)
			}

			rem := panelruntime.NewRemote(node, nil)
			if useProto {
				// Negotiate node capabilities via list endpoint before pushing the inbound.
				if _, err := rem.ListInboundOptions(context.Background()); err != nil {
					t.Fatalf("negotiate caps via ListRemoteTags: %v", err)
				}
			}
			changed, err := rem.ReconcileInbound(context.Background(), masterLegacy, nil)
			if err != nil || !changed {
				t.Fatalf("first ReconcileInbound = (changed=%v, err=%v), want (true, nil)", changed, err)
			}
			// Second reconcile must converge with zero retries (no endless backoff).
			changed, err = rem.ReconcileInbound(context.Background(), masterLegacy, &panelruntime.RemoteInboundOption{Id: 7, Tag: masterLegacy.Tag})
			if err != nil || changed {
				t.Fatalf("second ReconcileInbound = (changed=%v, err=%v), want (false, nil)", changed, err)
			}
			if got := addCalls.Load(); got != 1 {
				t.Fatalf("slave add calls = %d, want 1 (converged without retry)", got)
			}
			if useProto && !sawProto.Load() {
				t.Fatal("expected protobuf wire request, but server did not receive protobuf content type")
			}

			// Verify Slave persisted safe healed config with client intact and Master DB untouched.
			var slaveRow model.Inbound
			if err := database.GetDB().Where("tag = ? AND node_id IS NULL", "in-46900-legacy").First(&slaveRow).Error; err != nil {
				t.Fatalf("slave row missing: %v", err)
			}
			var parsed conf.VLessInboundConfig
			if err := json.Unmarshal([]byte(slaveRow.Settings), &parsed); err != nil {
				t.Fatalf("unmarshal slave settings: %v", err)
			}
			msg, err := parsed.Build()
			if err != nil {
				t.Fatalf("slave VLessInboundConfig.Build: %v", err)
			}
			users := msg.(*vlessInbound.Config).Users
			if len(users) != 1 || users[0].Email != "alice@test" {
				t.Fatalf("slave users = %+v, want single client alice@test", users)
			}
			memUser, err := users[0].ToMemoryUser()
			if err != nil {
				t.Fatal(err)
			}
			if gotSeed := memUser.Account.(*vless.MemoryAccount).Testseed; len(gotSeed) != 0 {
				t.Fatalf("slave effective Testseed = %v, want empty", gotSeed)
			}
			var masterReloaded model.Inbound
			if err := database.GetDB().First(&masterReloaded, masterLegacy.Id).Error; err != nil {
				t.Fatal(err)
			}
			if masterReloaded.Settings != legacySettings {
				t.Fatal("Master DB legacy row was unexpectedly rewritten during reconcile")
			}

			// Direct unsafe push bypassing wire sanitization must still return InboundValidationFailed.
			directForm := url.Values{
				"tag":            {"in-46902-direct-bad"},
				"enable":         {"true"},
				"listen":         {"0.0.0.0"},
				"port":           {"46902"},
				"protocol":       {"vless"},
				"settings":       {legacySettings},
				"streamSettings": {`{"network":"tcp","security":"reality","realitySettings":{}}`},
			}
			resp, err := http.Post(srv.URL+"/panel/api/inbounds/add", "application/x-www-form-urlencoded", bytes.NewBufferString(directForm.Encode()))
			if err != nil {
				t.Fatalf("direct unsafe POST: %v", err)
			}
			defer resp.Body.Close()
			var env struct {
				Success bool   `json:"success"`
				Code    string `json:"code"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
				t.Fatalf("decode direct response: %v", err)
			}
			if env.Success || env.Code != string(wirecodec.InboundValidationFailed) {
				t.Fatalf("direct unsafe submit got %+v, want success=false code=%s", env, wirecodec.InboundValidationFailed)
			}
		})
	}
}
