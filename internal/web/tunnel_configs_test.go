package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func (p *linkPanel) tunnelConfigs(email string) []service.ClientTunnelConfig {
	p.t.Helper()
	return p.tunnelConfigsAt("/clients/tunnelConfigs/" + email)
}

func (p *linkPanel) tunnelConfigsAt(path string) []service.ClientTunnelConfig {
	p.t.Helper()
	res := p.request(http.MethodGet, path, p.token, nil, directHost)
	var configs []service.ClientTunnelConfig
	if err := json.Unmarshal(res.Obj, &configs); res.status != http.StatusOK || !res.Success || err != nil {
		p.t.Fatalf("GET %s = %d %+v (%v)", path, res.status, res, err)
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

// A failed Host read must not fall back to the inbound's direct address.
func TestClientTunnelConfigsRefuseWhenHostsCannotLoad(t *testing.T) {
	p := newLinkPanel(t)
	id := p.addInbound(map[string]any{
		"remark": "wg", "protocol": "wireguard", "port": 39503, "enable": true,
		"settings": map[string]any{"secretKey": "iJ2cBkrSGqRwIfYIDIxk7hr5RXfdR93MfJUL7yqkkH8=", "mtu": 1420, "clients": []any{}},
	})
	p.addClient(map[string]any{"email": "carol", "enable": true}, id)
	dbCreate(t, &model.Host{InboundId: id, Remark: "cdn", Address: "cdn.example.com", Port: 8443})
	service.InvalidateAllInboundMeta()
	if configs := p.tunnelConfigs("carol"); len(configs) != 1 || configs[0].Endpoint != "cdn.example.com:8443" {
		t.Fatalf("configs before the fault = %+v, want one on cdn.example.com:8443", configs)
	}

	db := database.GetDB()
	const failHosts = "test:fail_tunnel_hosts"
	if err := db.Callback().Query().Before("gorm:query").Register(failHosts, func(tx *gorm.DB) {
		if tx.Statement.Table == "hosts" {
			_ = tx.AddError(errors.New("hosts table unavailable"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(failHosts) })

	res := p.request(http.MethodGet, "/clients/tunnelConfigs/carol", p.token, nil, directHost)
	if res.Success || len(res.Obj) != 0 && string(res.Obj) != "null" {
		t.Errorf("hosts fault = %+v, want a refusal without configs", res)
	}
	if cache := res.header.Get("Cache-Control"); cache != "no-store" {
		t.Errorf("fault Cache-Control = %q, want no-store", cache)
	}
}

func addWireguardInbound(p *linkPanel, remark string, port int) int {
	return p.addInbound(map[string]any{
		"remark": remark, "protocol": "wireguard", "port": port, "enable": true,
		"settings": map[string]any{"secretKey": "iJ2cBkrSGqRwIfYIDIxk7hr5RXfdR93MfJUL7yqkkH8=", "mtu": 1420, "clients": []any{}},
	})
}

// failInboundClientLists fails every read of an inbound's whole client list and counts them.
func failInboundClientLists(t *testing.T) *int {
	t.Helper()
	service.InvalidateAllInboundMeta()
	db := database.GetDB()
	listed := 0
	const callback = "test:fail_inbound_client_list"
	err := db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "clients" && strings.Contains(strings.Join(tx.Statement.Selects, ","), "flow_override") {
			listed++
			_ = tx.AddError(errors.New("clients list unavailable"))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })
	return &listed
}

// The endpoint renders the client it already read: a failing read of every client on the
// inbound must neither run nor drop the client's Host binding.
func TestClientTunnelConfigsReadOnlyTheTargetClient(t *testing.T) {
	p := newLinkPanel(t)
	id := addWireguardInbound(p, "wg", 39504)
	p.addClient(map[string]any{"email": "dave", "enable": true}, id)
	closed := &model.Host{InboundId: id, GroupId: "closed", Remark: "off", Address: "closed.example.com", Port: 8443, IsDisabled: true}
	dbCreate(t, closed)
	dbCreate(t, &model.Host{InboundId: id, GroupId: "open", Remark: "on", Address: "open.example.com", Port: 8443})
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", "dave").
		Update("client_host_rule_ids", model.EncodeClientHostRuleIds([]int{closed.Id})).Error; err != nil {
		t.Fatal(err)
	}
	listed := failInboundClientLists(t)

	if configs := p.tunnelConfigs("dave"); len(configs) != 0 {
		t.Errorf("configs = %+v, want none for a client bound to a disabled Host", configs)
	}
	if *listed != 0 {
		t.Errorf("read the inbound's whole client list %d times", *listed)
	}
}

// Without a Host the remark resolves its client by email, which must not list the inbound either.
func TestClientTunnelConfigsNameTheClientWithoutListingTheInbound(t *testing.T) {
	p := newLinkPanel(t)
	id := addWireguardInbound(p, "wg", 39508)
	p.addClient(map[string]any{"email": "gina", "enable": true}, id)
	listed := failInboundClientLists(t)

	configs := p.tunnelConfigs("gina")
	if len(configs) != 1 || !strings.Contains(configs[0].Text, "\n# wg-gina\n") {
		t.Errorf("configs = %+v, want one named after its client", configs)
	}
	if *listed != 0 {
		t.Errorf("read the inbound's whole client list %d times", *listed)
	}
}

// Each attached inbound renders its own peer of the client, never another inbound's.
func TestClientTunnelConfigsKeepEachInboundsPeer(t *testing.T) {
	p := newLinkPanel(t)
	first := addWireguardInbound(p, "wg-a", 39505)
	second := addWireguardInbound(p, "wg-b", 39506)
	p.addClient(map[string]any{"email": "erin", "enable": true}, first, second)

	configs := p.tunnelConfigs("erin")
	if len(configs) != 2 {
		t.Fatalf("configs = %+v, want one per inbound", configs)
	}
	for _, config := range configs {
		var inbound model.Inbound
		if err := database.GetDB().First(&inbound, config.InboundId).Error; err != nil {
			t.Fatal(err)
		}
		peers, err := service.ParseInboundSettingsClients(inbound.Settings)
		if err != nil || len(peers) != 1 {
			t.Fatalf("inbound %d peers = %+v (%v)", inbound.Id, peers, err)
		}
		for _, line := range []string{"PrivateKey = " + peers[0].PrivateKey, "Address = " + strings.Join(peers[0].AllowedIPs, ", ")} {
			if !strings.Contains(config.Text, line+"\n") {
				t.Errorf("inbound %d config lacks its own %q:\n%s", inbound.Id, line, config.Text)
			}
		}
	}
	if configs[0].Text == configs[1].Text {
		t.Error("both inbounds rendered the same peer")
	}
}

func TestClientTunnelConfigsRefuseMalformedPeerSettings(t *testing.T) {
	p := newLinkPanel(t)
	id := addWireguardInbound(p, "wg", 39507)
	p.addClient(map[string]any{"email": "frank", "enable": true}, id)
	dbUpdate(t, &model.Inbound{}, id, "settings", `{"clients":[{"email":"frank","privateKey":`)
	service.InvalidateAllInboundMeta()

	res := p.request(http.MethodGet, "/clients/tunnelConfigs/frank", p.token, nil, directHost)
	if res.Success || len(res.Obj) != 0 && string(res.Obj) != "null" {
		t.Errorf("malformed settings = %+v, want a refusal without configs", res)
	}
	if cache := res.header.Get("Cache-Control"); cache != "no-store" {
		t.Errorf("refusal Cache-Control = %q, want no-store", cache)
	}
}

// A URL path cannot carry "." or "..", so these legacy names are read through the query alias.
func TestClientTunnelConfigsQueryAliasReadsLegacyDotNames(t *testing.T) {
	for _, email := range []string{".", ".."} {
		t.Run(email, func(t *testing.T) {
			p := newLinkPanel(t)
			id := addWireguardInbound(p, "wg", 39509)
			p.addClient(map[string]any{"email": "legacy", "enable": true}, id)
			var inbound model.Inbound
			if err := database.GetDB().First(&inbound, id).Error; err != nil {
				t.Fatal(err)
			}
			peers, err := service.ParseInboundSettingsClients(inbound.Settings)
			if err != nil || len(peers) != 1 {
				t.Fatalf("peers = %+v (%v)", peers, err)
			}
			// New clients cannot take these names, so rename a stored one.
			dbUpdate(t, &model.Inbound{}, id, "settings", strings.Replace(inbound.Settings, `"legacy"`, `"`+email+`"`, 1))
			if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", "legacy").Update("email", email).Error; err != nil {
				t.Fatal(err)
			}
			service.InvalidateAllInboundMeta()

			configs := p.tunnelConfigsAt("/clients/tunnelConfigs?email=" + email)
			if len(configs) != 1 || !strings.Contains(configs[0].Text, "PrivateKey = "+peers[0].PrivateKey+"\n") {
				t.Errorf("configs = %+v, want one with the client's own key", configs)
			}
		})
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
