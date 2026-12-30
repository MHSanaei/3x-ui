package service

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const wireguardPeersInCoreFormat = `{"secretKey":"GOqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ=","mtu":1420,"peers":[
	{"publicKey":"aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ=","allowedIPs":["10.0.0.2/32"],"keepAlive":25},
	{"publicKey":"bMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ=","allowedIPs":["10.0.0.3/32"]}]}`

func wireguardPeersOf(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var settings struct {
		Peers []map[string]any `json:"peers"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	addresses := map[string]any{}
	for _, peer := range settings.Peers {
		addresses[peer["publicKey"].(string)[:1]] = peer["allowedIPs"]
	}
	return addresses
}

// The core gets a WireGuard inbound twice: hot when it is added, and in the config of the next start. An
// inbound posted with the core's own "peers" kept them in the first only.
func TestWireguardPeersOutliveTheNextConfigBuild(t *testing.T) {
	want := map[string]any{"a": []any{"10.0.0.2/32"}, "b": []any{"10.0.0.3/32"}}
	for name, tc := range map[string]struct {
		service *InboundService
		emails  []string
	}{
		"added here": {&InboundService{}, []string{"office-1-2", "office-2"}},
		// The master names the clients, so a node leaves the peers as they are.
		"pushed by a master": {&InboundService{FromNodeSync: true}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			setupConflictDB(t)
			if err := database.GetDB().Create(&model.ClientRecord{Email: "office-1", SubID: "s"}).Error; err != nil {
				t.Fatal(err)
			}
			row, _, err := tc.service.AddInbound(&model.Inbound{
				UserId: 1, Remark: "office", Enable: true, Port: 46150, Protocol: model.WireGuard, Settings: wireguardPeersInCoreFormat,
			})
			if err != nil {
				t.Fatal(err)
			}
			hot, err := tc.service.buildInboundForLocalRuntime(database.GetDB(), row)
			if err != nil {
				t.Fatal(err)
			}
			if got := wireguardPeersOf(t, hot.GenXrayInboundConfig().Settings); !reflect.DeepEqual(got, want) {
				t.Errorf("hot add: peers %v, want %v", got, want)
			}
			config, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			for _, inbound := range config.InboundConfigs {
				if inbound.Protocol != "wireguard" {
					continue
				}
				if got := wireguardPeersOf(t, inbound.Settings); !reflect.DeepEqual(got, want) {
					t.Errorf("next config: peers %v, want %v", got, want)
				}
			}
			clients, err := tc.service.GetClients(row)
			if err != nil {
				t.Fatal(err)
			}
			var emails []string
			for _, client := range clients {
				if client.SubID == "" || !client.Enable {
					t.Errorf("client %q has no subscription or is off", client.Email)
				}
				emails = append(emails, client.Email)
			}
			if !reflect.DeepEqual(emails, tc.emails) {
				t.Errorf("clients %v, want %v", emails, tc.emails)
			}
		})
	}
}
