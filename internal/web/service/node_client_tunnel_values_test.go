package service

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// Tunnel addresses and forwarded ports belong to one inbound, so a client's inbound on a node keeps its own ones.
func TestSharedClientKeepsTheTunnelValuesOfEachInbound(t *testing.T) {
	entry := func(protocol model.Protocol, subnet string, quota int, forwards string) string {
		c := map[string]any{
			"email": "x", "subId": "subx", "enable": true, "totalGB": quota,
			"privateKey": "cHJpdmF0ZS1rZXktb2YteC1vbi10aGlzLWluYm91bmQ=", "publicKey": "pub-" + subnet, "allowedIPs": []string{subnet + ".2/32"},
		}
		if protocol == model.WireGuard {
			c["wgDeviceLimit"] = 3
			c["wireguardDevices"] = []map[string]any{{"id": "phone", "name": "Phone", "enable": true, "privateKey": "p", "publicKey": "phone-" + subnet, "allowedIPs": []string{subnet + ".3/32"}}}
		}
		if forwards != "" {
			c["forwardedPorts"] = forwards
		}
		raw, _ := json.Marshal(c)
		return `{"clients":[` + string(raw) + `]}`
	}
	describe := func(c model.Client) string {
		var devices []string
		for _, d := range c.WireguardDevices {
			devices = append(devices, d.PublicKey+" "+d.AllowedIPs[0])
		}
		return fmt.Sprintf("quota %d, devices %q of %d, forwards %q", c.TotalGB, devices, c.WgDeviceLimit, c.ForwardedPortsSpec())
	}
	for name, tc := range map[string]struct {
		protocol             model.Protocol
		quota                int
		here, there, reports string
	}{
		"devices, other quota there":  {protocol: model.WireGuard, quota: 7},
		"devices, nothing else":       {protocol: model.WireGuard, quota: 5},
		"no forwards there":           {protocol: model.AmneziaWG, quota: 7, here: "8080"},
		"forwards there, other quota": {protocol: model.AmneziaWG, quota: 7, here: "8080", there: "9090", reports: "9090"},
		"forwards changed there":      {protocol: model.AmneziaWG, quota: 5, here: "8080", there: "8080", reports: "9090"},
		"forwards made there":         {protocol: model.AmneziaWG, quota: 5, reports: "9090"},
		"forwards withdrawn there":    {protocol: model.AmneziaWG, quota: 5, here: "8080", there: "8080"},
	} {
		t.Run(name, func(t *testing.T) {
			db := initTrafficTestDB(t)
			seedNodeRow(t, db, &model.Node{Id: 1, Name: "node", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online", InboundSyncMode: "all"})
			local := &model.Inbound{UserId: 1, Tag: "here", Enable: true, Port: 41001, Protocol: tc.protocol, Settings: entry(tc.protocol, "10.0.0", 5, tc.here)}
			nodeID := 1
			there := &model.Inbound{UserId: 1, Tag: "there", Enable: true, Port: 41002, Protocol: tc.protocol, NodeID: &nodeID, Settings: entry(tc.protocol, "10.9.0", 5, tc.there)}
			for _, ib := range []*model.Inbound{local, there} {
				if err := db.Create(ib).Error; err != nil {
					t.Fatal(err)
				}
				clients, err := ParseInboundSettingsClients(ib.Settings)
				if err != nil {
					t.Fatal(err)
				}
				if err := (&ClientService{}).SyncInbound(db, ib.Id, clients); err != nil {
					t.Fatal(err)
				}
			}
			before := lookupClientRecord(t, "x")
			reported := *there
			reported.Id, reported.NodeID, reported.Settings = 7, nil, entry(tc.protocol, "10.9.0", tc.quota, tc.reports)
			snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&reported}, StructuralRevision: "r"}
			if _, err := (&InboundService{}).setRemoteTrafficObserved(t.Context(), 1, snap, false, false, nil, nil, time.Now(), nil); err != nil {
				t.Fatal(err)
			}
			wantThere, _ := ParseInboundSettingsClients(entry(tc.protocol, "10.9.0", 5, tc.reports))
			got := inboundClientByEmail(t, there.Id, "x")
			if describe(got) != describe(wantThere[0]) {
				t.Errorf("its inbound on the node has %s, want %s", describe(got), describe(wantThere[0]))
			}
			after := lookupClientRecord(t, "x")
			if a, b := describe(*after.ToClient()), describe(*before.ToClient()); a != b {
				t.Errorf("this panel has %s, want %s", a, b)
			}
		})
	}
}

// Only AmneziaWG has forwards, so an older WireGuard inbound of the client must not decide about them.
func TestRecordTakesForwardsFromTheInboundThatHasThem(t *testing.T) {
	for name, protocols := range map[string][]model.Protocol{
		"beside a WireGuard inbound": {model.WireGuard, model.AmneziaWG},
		"on no tunnel at all yet":    {model.VLESS},
	} {
		t.Run(name, func(t *testing.T) {
			db := initTrafficTestDB(t)
			for i, protocol := range protocols {
				c := model.Client{Email: "x", SubID: "subx", Enable: true}
				if i == len(protocols)-1 {
					c.ForwardedPorts = model.ForwardedPortsPtr("8080")
				}
				ib := &model.Inbound{UserId: 1, Tag: string(protocol), Enable: true, Port: 41001 + i, Protocol: protocol, Settings: `{"clients":[]}`}
				if err := db.Create(ib).Error; err != nil {
					t.Fatal(err)
				}
				if err := (&ClientService{}).SyncInbound(db, ib.Id, []model.Client{c}); err != nil {
					t.Fatal(err)
				}
			}
			if got := lookupClientRecord(t, "x"); got.ForwardedPorts != "8080" {
				t.Fatalf("the record has forwards %q, want 8080", got.ForwardedPorts)
			}
		})
	}
}
