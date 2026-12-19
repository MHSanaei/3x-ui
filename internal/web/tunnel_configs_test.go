package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func (p *linkPanel) tunnelConfigs(email string) []service.ClientTunnelConfig {
	p.t.Helper()
	res := p.request(http.MethodGet, "/clients/tunnelConfigs/"+email, p.token, nil, directHost)
	var configs []service.ClientTunnelConfig
	if err := json.Unmarshal(res.Obj, &configs); res.status != http.StatusOK || !res.Success || err != nil {
		p.t.Fatalf("GET tunnelConfigs/%s = %d %+v (%v)", email, res.status, res, err)
	}
	if cache := res.header.Get("Cache-Control"); cache != "no-store" {
		p.t.Errorf("Cache-Control = %q, want no-store for private keys", cache)
	}
	return configs
}

// The client windows read each .conf from here: one per device, disabled ones flagged, over
// the inbound's hosts like the client's links.
func TestClientTunnelConfigsCoverDevicesAndHosts(t *testing.T) {
	p := newLinkPanel(t)
	id := p.addInbound(map[string]any{
		"remark": "wg", "protocol": "wireguard", "port": 39501, "enable": true,
		"settings": map[string]any{"secretKey": "iJ2cBkrSGqRwIfYIDIxk7hr5RXfdR93MfJUL7yqkkH8=", "mtu": 1420, "clients": []any{}},
	})
	p.addClient(map[string]any{"email": "alice", "enable": true}, id)
	for _, name := range []string{"Phone", "Laptop"} {
		if res := p.request(http.MethodPost, "/clients/wireguardDevices?email=alice", p.token, map[string]any{"name": name}, nil); !res.Success {
			t.Fatalf("add device %s: %d %s", name, res.status, res.Msg)
		}
	}
	listed := p.request(http.MethodGet, "/clients/wireguardDevices?email=alice", p.token, nil, nil)
	var devices service.WireguardDeviceList
	if err := json.Unmarshal(listed.Obj, &devices); err != nil || len(devices.Inbounds) != 1 || len(devices.Inbounds[0].Devices) != 3 {
		t.Fatalf("devices = %s (%v)", listed.Obj, err)
	}
	wanted := devices.Inbounds[0].Devices
	if res := p.request(http.MethodPatch, "/clients/wireguardDevices/"+wanted[2].Id+"?email=alice", p.token, map[string]any{"enable": false}, nil); !res.Success {
		t.Fatalf("disable device: %d %s", res.status, res.Msg)
	}
	dbCreate(t, &model.Host{InboundId: id, Remark: "cdn", Address: "cdn.example.com", Port: 8443})
	dbCreate(t, &model.Host{InboundId: id, Remark: "off", Address: "old.example.com", Port: 8443, IsDisabled: true})
	service.InvalidateAllInboundMeta()

	configs := p.tunnelConfigs("alice")
	if len(configs) != len(wanted) {
		t.Fatalf("configs = %+v, want one per device", configs)
	}
	for i, config := range configs {
		want := wanted[i]
		if config.InboundId != id || config.DeviceId != want.Id || config.DeviceName != want.Name || config.Enabled != (i < 2) || config.Endpoint != "cdn.example.com:8443" {
			t.Errorf("config %d = %+v, want device %q on cdn.example.com:8443, enabled %v", i, config, want.Id, i < 2)
		}
		for _, line := range []string{"PrivateKey = " + want.PrivateKey, "Address = " + strings.Join(want.AllowedIPs, ", "), "Endpoint = cdn.example.com:8443"} {
			if !strings.Contains(config.Text, line+"\n") && !strings.HasSuffix(config.Text, line) {
				t.Errorf("config %d lacks %q:\n%s", i, line, config.Text)
			}
		}
	}
}

func TestClientTunnelConfigsWithoutATunnel(t *testing.T) {
	p := newLinkPanel(t)
	id := p.addInbound(vlessInbound("edge", 39502))
	p.addClient(map[string]any{"email": "bob", "id": linkClientUUID}, id)
	if configs := p.tunnelConfigs("bob"); len(configs) != 0 {
		t.Errorf("configs = %+v, want none", configs)
	}
	res := p.request(http.MethodGet, "/clients/tunnelConfigs/nobody", p.token, nil, directHost)
	if res.Success || !strings.Contains(res.Msg, "record not found") {
		t.Errorf("unknown client = %+v, want a not-found refusal", res)
	}
	if cache := res.header.Get("Cache-Control"); cache != "no-store" {
		t.Errorf("refusal Cache-Control = %q, want no-store", cache)
	}
}
