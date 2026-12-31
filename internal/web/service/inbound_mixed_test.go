package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func generatedSettings(t *testing.T, tag string) map[string]any {
	t.Helper()
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	for i := range cfg.InboundConfigs {
		if cfg.InboundConfigs[i].Tag == tag {
			settings := map[string]any{}
			if err := json.Unmarshal(cfg.InboundConfigs[i].Settings, &settings); err != nil {
				t.Fatalf("decode generated settings: %v", err)
			}
			return settings
		}
	}
	t.Fatalf("inbound %s not in the generated config", tag)
	return nil
}

// xray-core answers a UDP associate from settings.ip and panics, taking every inbound down,
// when that is a domain name, which is also how it reads a blank value.
func TestGetXrayConfig_DropsAMixedUDPAddressThatPanicsTheCore(t *testing.T) {
	cases := []struct {
		name, stored string
		want         any
	}{
		{"blank", `"ip":""`, nil},
		{"domain", `"ip":"proxy.example.com"`, nil},
		{"another key case", `"IP":"proxy.example.com"`, nil},
		{"loopback the panel used to seed", `"ip":"127.0.0.1"`, "127.0.0.1"},
		{"bracketed ipv6", `"ip":"[2001:db8::1]"`, "[2001:db8::1]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			settings := `{"auth":"noauth","udp":true,` + tc.stored + `}`
			row := mkInbound(t, 20445, model.Mixed, settings)
			template := `{"inbounds":[{"tag":"tpl-socks","listen":"127.0.0.1","port":20446,"protocol":"socks","settings":` + settings + `}],"outbounds":[]}`
			if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
				t.Fatal(err)
			}
			for _, tag := range []string{row.Tag, "tpl-socks"} {
				got := generatedSettings(t, tag)
				if got["ip"] != tc.want || got["IP"] != nil {
					t.Fatalf("%s: generated settings = %v, want ip %v", tag, got, tc.want)
				}
				if got["udp"] != true {
					t.Fatalf("%s: generated settings = %v, want the rest untouched", tag, got)
				}
			}
		})
	}
}

func TestAddInbound_MixedUDPAddress(t *testing.T) {
	setupConflictDB(t)
	add := func(ip string) (*model.Inbound, error) {
		in := &model.Inbound{Enable: true, Port: 20447, Protocol: model.Mixed, Settings: `{"auth":"noauth","udp":true,"ip":"` + ip + `"}`}
		saved, _, err := (&InboundService{}).AddInbound(in)
		return saved, err
	}
	if _, err := add("proxy.example.com"); err == nil || !strings.Contains(err.Error(), "proxy.example.com") {
		t.Fatalf("AddInbound with a domain name = %v, want a refusal naming it", err)
	}
	saved, err := add("")
	if err != nil {
		t.Fatalf("AddInbound with a blank address: %v", err)
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(saved.Settings), &settings); err != nil {
		t.Fatal(err)
	}
	if _, has := settings["ip"]; has {
		t.Fatalf("stored settings = %s, want no ip key", saved.Settings)
	}
}

// With auth "password" and no account the core still serves HTTP proxy requests, to anyone.
func TestMixedPasswordAuthNeedsAnAccount(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	svc := &InboundService{}
	for _, settings := range []string{
		`{"auth":"password"}`,
		`{"auth":"password","accounts":[]}`,
		`{"auth":"password","accounts":null}`,
	} {
		in := &model.Inbound{Enable: true, Port: 20448, Protocol: model.Mixed, Settings: settings}
		if _, _, err := svc.AddInbound(in); err == nil || !strings.Contains(err.Error(), "account") {
			t.Fatalf("AddInbound %s = %v, want a refusal asking for an account", settings, err)
		}
	}
	for _, settings := range []string{
		`{"auth":"noauth"}`,
		`{"auth":"password","accounts":[{"user":"u","pass":"p"}]}`,
	} {
		in := &model.Inbound{Enable: true, Port: 20448, Protocol: model.Mixed, Settings: settings}
		saved, _, err := svc.AddInbound(in)
		if err != nil {
			t.Fatalf("AddInbound %s: %v", settings, err)
		}
		if err := database.GetDB().Delete(&model.Inbound{}, saved.Id).Error; err != nil {
			t.Fatal(err)
		}
	}

	open := mkInbound(t, 20449, model.Mixed, `{"auth":"password","accounts":[]}`)
	if got := generatedSettings(t, open.Tag); got["auth"] != "password" {
		t.Fatalf("generated settings = %v, want the stored inbound still served", got)
	}
	edit := *open
	edit.Remark = "renamed"
	if _, _, err := svc.UpdateInbound(&edit); err != nil {
		t.Fatalf("renaming the stored open inbound: %v", err)
	}
}
