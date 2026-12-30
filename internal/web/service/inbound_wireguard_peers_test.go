package service

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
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
		key, _ := peer["publicKey"].(string)
		if key == "" {
			key = "?"
		}
		addresses[key[:1]] = peer["allowedIPs"]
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

// The core refuses its whole config over one of these, so no inbound comes up after a restart.
func TestAddInboundRefusesAWireguardPeerTheCoreRefuses(t *testing.T) {
	const key = "aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ="
	for name, tc := range map[string]struct{ peer, want string }{
		"public key cut short":     {`"publicKey":"aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu","allowedIPs":["10.0.0.2/32"]`, "public key"},
		"public key of no kind":    {`"publicKey":"laptop!","allowedIPs":["10.0.0.2/32"]`, "public key"},
		"preshared key cut short":  {`"publicKey":"` + key + `","preSharedKey":"aMqL","allowedIPs":["10.0.0.2/32"]`, "preshared key"},
		"blank address":            {`"publicKey":"` + key + `","allowedIPs":["10.0.0.2/32",""]`, "allowedIPs"},
		"a peer the core can take": {`"publicKey":"` + key + `","preSharedKey":"` + key + `","allowedIPs":["10.0.0.2/32"]`, ""},
	} {
		for _, list := range []string{"peers", "clients"} {
			t.Run(name+" in "+list, func(t *testing.T) {
				setupConflictDB(t)
				_, _, err := (&InboundService{}).AddInbound(&model.Inbound{
					UserId: 1, Port: 46150, Protocol: model.WireGuard,
					Settings: `{"secretKey":"` + key + `","` + list + `":[{"email":"a","enable":true,` + tc.peer + `}]}`,
				})
				if tc.want == "" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got error %v, want one about the %s", err, tc.want)
				}
			})
		}
	}
}

// A row from before the check must stay repairable: only a changed key is judged.
func TestUpdateWireguardClientJudgesAChangedKey(t *testing.T) {
	const key, short = "aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ=", "aMqLGdQxLgd9xaH8"
	client := func(public, preshared string, enable bool) string {
		return fmt.Sprintf(`{"clients":[{"email":"a","enable":%t,"subId":"s","publicKey":"%s","preSharedKey":"%s","allowedIPs":["10.0.0.2/32"]}]}`, enable, public, preshared)
	}
	for name, tc := range map[string]struct{ stored, posted, want string }{
		"disabling a client with a bad key": {client(short, "", true), client(short, "", false), ""},
		"repairing it":                      {client(short, "", true), client(key, "", true), ""},
		"breaking a public key":             {client(key, "", true), client(short, "", true), "public key"},
		"adding a bad preshared key":        {client(key, "", true), client(key, short, true), "preshared key"},
	} {
		t.Run(name, func(t *testing.T) {
			setupConflictDB(t)
			row := &model.Inbound{
				UserId: 1, Tag: "wg", Port: 46150, Protocol: model.WireGuard,
				Settings: strings.Replace(tc.stored, `{"clients"`, `{"secretKey":"`+key+`","clients"`, 1),
			}
			if err := database.GetDB().Create(row).Error; err != nil {
				t.Fatal(err)
			}
			service := &InboundService{}
			clients, err := service.GetClients(row)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&ClientService{}).SyncInbound(database.GetDB(), row.Id, clients); err != nil {
				t.Fatal(err)
			}
			_, err = (&ClientService{}).UpdateInboundClient(service, &model.Inbound{Id: row.Id, Settings: tc.posted}, "a")
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got error %v, want one about %q", err, tc.want)
			}
		})
	}
}

// Typed as a bare address it is one host to the panel, but the core reads prefixes only.
func TestAddInboundStoresWireguardAddressesAsPrefixes(t *testing.T) {
	const key = "aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ="
	for _, list := range []string{"peers", "clients"} {
		setupConflictDB(t)
		row, _, err := (&InboundService{}).AddInbound(&model.Inbound{
			UserId: 1, Port: 46150, Protocol: model.WireGuard,
			Settings: `{"secretKey":"` + key + `","` + list + `":[{"email":"a","enable":true,"publicKey":"` + key + `","allowedIPs":["10.0.0.2","fd00::2"]}]}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		clients, err := (&InboundService{}).GetClients(row)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"10.0.0.2/32", "fd00::2/128"}; !reflect.DeepEqual(clients[0].AllowedIPs, want) {
			t.Errorf("%s: allowedIPs %v, want %v", list, clients[0].AllowedIPs, want)
		}
	}
}

// Rows an upgrade converts, a master pushes or an older version stored never meet the check on an add. One
// peer Xray cannot read must cost that peer, not every inbound of the panel.
func TestGetXrayConfigLeavesOutAWireguardPeerXrayCannotRead(t *testing.T) {
	const good, other = "aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ=", "bMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ="
	peers := []string{
		`{"email":"ok","enable":true,"publicKey":"` + good + `","allowedIPs":["10.0.0.2/32"]}`,
		`{"email":"bare","enable":true,"publicKey":"` + other + `","allowedIPs":["10.0.0.3","fd00::3"]}`,
		`{"email":"short","enable":true,"publicKey":"aMqLGdQxLgd9","allowedIPs":["10.0.0.4/32"]}`,
		`{"email":"keyless","enable":true,"allowedIPs":["10.0.0.5/32"]}`,
		`{"email":"psk","enable":true,"publicKey":"` + good + `","preSharedKey":"aMqL","allowedIPs":["10.0.0.6/32"]}`,
		`{"email":"host","enable":true,"publicKey":"` + good + `","allowedIPs":["laptop"]}`,
	}
	want := map[string]any{"a": []any{"10.0.0.2/32"}, "b": []any{"10.0.0.3/32", "fd00::3/128"}}
	for _, list := range []string{"clients", "peers"} {
		t.Run(list, func(t *testing.T) {
			setupConflictDB(t)
			row := &model.Inbound{
				UserId: 1, Tag: "wg", Enable: true, Port: 46150, Protocol: model.WireGuard,
				Settings: `{"secretKey":"` + good + `","` + list + `":[` + strings.Join(peers, ",") + `]}`,
			}
			if err := database.GetDB().Create(row).Error; err != nil {
				t.Fatal(err)
			}
			if list == "clients" {
				clients, err := (&InboundService{}).GetClients(row)
				if err != nil {
					t.Fatal(err)
				}
				if err := (&ClientService{}).SyncInbound(database.GetDB(), row.Id, clients); err != nil {
					t.Fatal(err)
				}
			}
			config, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			for _, inbound := range config.InboundConfigs {
				if inbound.Protocol == "wireguard" {
					if got := wireguardPeersOf(t, inbound.Settings); !reflect.DeepEqual(got, want) {
						t.Fatalf("peers %v, want %v", got, want)
					}
					return
				}
			}
			t.Fatal("the WireGuard inbound is not in the config")
		})
	}
}

func TestAddInboundChecksWireguardDevices(t *testing.T) {
	const key, device = "aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ=", "bMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ="
	add := func(publicKey string) (*model.Inbound, error) {
		setupConflictDB(t)
		row, _, err := (&InboundService{}).AddInbound(&model.Inbound{
			UserId: 1, Port: 46150, Protocol: model.WireGuard,
			Settings: `{"secretKey":"` + key + `","clients":[{"email":"a","enable":true,"publicKey":"` + key + `","allowedIPs":["10.0.0.2/32"],` +
				`"wireguardDevices":[{"id":"d1","name":"phone","enable":true,"publicKey":"` + publicKey + `","allowedIPs":["10.0.0.3"]}]}]}`,
		})
		return row, err
	}
	if _, err := add("bMqLGdQxLgd9"); err == nil || !strings.Contains(err.Error(), "public key") {
		t.Fatalf("a device with a short key: got %v", err)
	}
	row, err := add(device)
	if err != nil {
		t.Fatal(err)
	}
	clients, err := (&InboundService{}).GetClients(row)
	if err != nil {
		t.Fatal(err)
	}
	if got := clients[0].WireguardDevices[0].AllowedIPs; !reflect.DeepEqual(got, []string{"10.0.0.3/32"}) {
		t.Fatalf("device allowedIPs %v, want 10.0.0.3/32", got)
	}
}

// The names of adopted peers have to pass the checks an operator's own names do.
func TestAdoptedWireguardPeersGetUsableNames(t *testing.T) {
	const a, b = "aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ=", "bMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ="
	setupConflictDB(t)
	if err := database.GetDB().Create(&model.ClientRecord{Email: "office-1", SubID: "s"}).Error; err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		remark, names string
		want          []string
	}{
		{"Office", `"allowedIPs":["10.0.0.%d/32"]`, []string{"Office-1-2", "Office-2"}},
		{"branch/north\t1", `"allowedIPs":["10.0.1.%d/32"]`, []string{"branch-north-1-1", "branch-north-1-2"}},
		{"named", `"email":"peer/%[1]d","allowedIPs":["10.0.2.%[1]d/32"]`, []string{"peer-1", "peer-2"}},
	} {
		row, _, err := (&InboundService{}).AddInbound(&model.Inbound{
			UserId: 1, Remark: tc.remark, Port: 46150 + i, Protocol: model.WireGuard,
			Settings: `{"secretKey":"` + a + `","peers":[{"publicKey":"` + a + `",` + fmt.Sprintf(tc.names, 1) + `},{"publicKey":"` + b + `",` + fmt.Sprintf(tc.names, 2) + `}]}`,
		})
		if err != nil {
			t.Errorf("%q: %v", tc.remark, err)
			continue
		}
		clients, err := (&InboundService{}).GetClients(row)
		if err != nil {
			t.Fatal(err)
		}
		if got := []string{clients[0].Email, clients[1].Email}; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: names %q, want %q", tc.remark, got, tc.want)
		}
	}
}
