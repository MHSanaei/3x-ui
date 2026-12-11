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
			name: "plain shadowsocks udp unchanged", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream:   `{"network":"tcp","security":"none"}`,
		},
		{
			name: "shadowsocks tls unchanged", protocol: "shadowsocks",
			settings: `{"method":"aes-256-gcm","password":"p","network":"tcp,udp"}`,
			stream:   `{"network":"tcp","security":"tls"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inbound := &model.Inbound{
				Protocol:       model.Protocol(tc.protocol),
				Settings:       tc.settings,
				StreamSettings: tc.stream,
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

func TestShadowsocksRealityBuildsConfigAndRejectsUDP(t *testing.T) {
	setupConflictDB(t)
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
