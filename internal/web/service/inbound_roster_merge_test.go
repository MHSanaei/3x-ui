package service

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	rosterMasterA = "guid-master-a"
	rosterMasterB = "guid-master-b"
)

type rosterEntry map[string]any

func rosterSettings(t *testing.T, protocol model.Protocol, clients []rosterEntry) string {
	t.Helper()
	fields := map[string]any{"clients": clients}
	switch protocol {
	case model.VLESS:
		fields["decryption"] = "none"
	case model.WireGuard:
		fields["secretKey"] = tunnelKey(200)
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	return string(raw)
}

func vlessEntry(email, id string) rosterEntry {
	return rosterEntry{"email": email, "id": id, "enable": true}
}

// seedSharedNodeInbound builds a node-side inbound holding one client of each owner.
func seedSharedNodeInbound(t *testing.T, protocol model.Protocol, clients []rosterEntry, owners map[string]string) *model.Inbound {
	t.Helper()
	raw := rosterSettings(t, protocol, clients)
	ib := &model.Inbound{
		UserId: 1, Tag: "shared-in", Enable: true, Port: 42001, Protocol: protocol,
		Settings: raw, StreamSettings: `{"network":"tcp"}`,
	}
	created, _, err := (&InboundService{FromNodeSync: true, MasterGuid: rosterMasterA}).AddInbound(ib)
	if err != nil {
		t.Fatalf("AddInbound: %v", err)
	}
	// AddInbound rewrites entries through model.Client; keep the fields it does not know.
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", created.Id).Update("settings", raw).Error; err != nil {
		t.Fatalf("seed raw settings: %v", err)
	}
	for email, owner := range owners {
		provenance := model.ClientReplicaProvenanceMaster
		if owner == "" {
			provenance = model.ClientReplicaProvenanceLocal
		}
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).
			Updates(map[string]any{"replica_owner_guid": owner, "replica_provenance": provenance}).Error; err != nil {
			t.Fatalf("set owner of %s: %v", email, err)
		}
	}
	return created
}

func pushFromA(t *testing.T, ib *model.Inbound, settings string, scoped bool, removed []string) {
	t.Helper()
	push := *ib
	push.Settings = settings
	push.RosterScoped = scoped
	push.RemovedClients = removed
	push.ClientStats = nil
	if _, _, err := (&InboundService{FromNodeSync: true, MasterGuid: rosterMasterA}).UpdateInbound(&push); err != nil {
		t.Fatalf("UpdateInbound: %v", err)
	}
}

func storedRoster(t *testing.T, inboundID int) map[string]map[string]any {
	t.Helper()
	var ib model.Inbound
	if err := database.GetDB().First(&ib, inboundID).Error; err != nil {
		t.Fatalf("load inbound: %v", err)
	}
	fields, ok := settingsObject(ib.Settings)
	if !ok {
		t.Fatalf("settings unreadable: %s", ib.Settings)
	}
	entries, _ := fields["clients"].([]any)
	out := map[string]map[string]any{}
	for _, e := range entries {
		m, email := clientEntryEmail(e)
		if _, dup := out[email]; dup {
			t.Fatalf("client %s stored twice: %s", email, ib.Settings)
		}
		out[email] = m
	}
	return out
}

func linkedEmails(t *testing.T, inboundID int) []string {
	t.Helper()
	var emails []string
	if err := database.GetDB().Table("clients").
		Joins("JOIN client_inbounds ci ON ci.client_id = clients.id").
		Where("ci.inbound_id = ?", inboundID).
		Pluck("clients.email", &emails).Error; err != nil {
		t.Fatalf("linked emails: %v", err)
	}
	slices.Sort(emails)
	return emails
}

func ownerOf(t *testing.T, email string) string {
	t.Helper()
	var rec model.ClientRecord
	if err := database.GetDB().Where("email = ?", email).Take(&rec).Error; err != nil {
		t.Fatalf("record %s: %v", email, err)
	}
	return rec.ReplicaOwnerGuid
}

func TestScopedPushKeepsClientsOfOtherMasters(t *testing.T) {
	a1 := vlessEntry("a1", "11111111-1111-4111-8111-111111111111")
	a2 := vlessEntry("a2", "22222222-2222-4222-8222-222222222222")
	b1 := vlessEntry("b1", "33333333-3333-4333-8333-333333333333")
	b1["x_unknown"] = "kept verbatim"
	renamed := vlessEntry("b1-renamed", "33333333-3333-4333-8333-333333333333")
	local := vlessEntry("local", "44444444-4444-4444-8444-444444444444")

	cases := []struct {
		name    string
		seed    []rosterEntry
		push    []rosterEntry
		scoped  bool
		removed []string
		want    []string
		owners  map[string]string
	}{
		{
			name: "foreign client absent from a scoped push stays",
			seed: []rosterEntry{a1, b1}, push: []rosterEntry{a1}, scoped: true,
			want: []string{"a1", "b1"}, owners: map[string]string{"a1": rosterMasterA, "b1": rosterMasterB},
		},
		{
			name: "an unscoped push replaces the roster",
			seed: []rosterEntry{a1, b1}, push: []rosterEntry{a1},
			want: []string{"a1"},
		},
		{
			name: "a client named as removed goes",
			seed: []rosterEntry{a1, b1}, push: []rosterEntry{a1}, scoped: true, removed: []string{"b1"},
			want: []string{"a1"},
		},
		{
			name: "the pushing master's own client goes without being named",
			seed: []rosterEntry{a1, a2, b1}, push: []rosterEntry{a1}, scoped: true,
			want: []string{"a1", "b1"},
		},
		{
			name: "a client sharing its credential with a pushed one was renamed",
			seed: []rosterEntry{a1, b1}, push: []rosterEntry{a1, renamed}, scoped: true,
			want: []string{"a1", "b1-renamed"},
		},
		{
			name: "a client created on the node stays",
			seed: []rosterEntry{a1, local}, push: []rosterEntry{a1}, scoped: true,
			want: []string{"a1", "local"}, owners: map[string]string{"local": ""},
		},
		{
			name: "a push without any client still keeps foreign ones",
			seed: []rosterEntry{a1, b1}, push: nil, scoped: true,
			want: []string{"b1"}, owners: map[string]string{"b1": rosterMasterB},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			ib := seedSharedNodeInbound(t, model.VLESS, tc.seed,
				map[string]string{"a1": rosterMasterA, "a2": rosterMasterA, "b1": rosterMasterB, "local": ""})
			if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "b1").Update("up", 77).Error; err != nil {
				t.Fatalf("seed usage: %v", err)
			}

			pushFromA(t, ib, rosterSettings(t, model.VLESS, tc.push), tc.scoped, tc.removed)

			roster := storedRoster(t, ib.Id)
			got := make([]string, 0, len(roster))
			for email := range roster {
				got = append(got, email)
			}
			slices.Sort(got)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("stored roster = %v, want %v", got, tc.want)
			}
			if links := linkedEmails(t, ib.Id); !reflect.DeepEqual(links, tc.want) {
				t.Fatalf("linked clients = %v, want %v", links, tc.want)
			}
			for email, owner := range tc.owners {
				if o := ownerOf(t, email); o != owner {
					t.Errorf("owner of %s = %q, want %q", email, o, owner)
				}
			}
			if slices.Contains(tc.want, "b1") {
				if got := roster["b1"]["x_unknown"]; got != "kept verbatim" {
					t.Errorf("unknown field of the kept client = %v", got)
				}
				var stat xray.ClientTraffic
				if err := database.GetDB().Where("email = ?", "b1").Take(&stat).Error; err != nil || stat.Up != 77 {
					t.Errorf("usage of the kept client = %d (%v), want 77", stat.Up, err)
				}
			}
		})
	}
}

// Master A was away while B worked on the inbound: what A does not name as changed is only its old copy.
func TestPushThatNamesItsChangesLeavesTheRestAlone(t *testing.T) {
	entry := func(email, id string, totalGB int64) rosterEntry {
		e := vlessEntry(email, id)
		e["totalGB"] = totalGB
		return e
	}
	const id1, id2, id3 = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	const ws, tcp = `{"network":"ws"}`, `{"network":"tcp"}`
	for _, tc := range []struct {
		name    string
		seed    []rosterEntry
		push    []rosterEntry
		fields  []string
		clients []string
		removed []string
		want    string
	}{
		{
			name: "nothing but a client", seed: []rosterEntry{entry("a1", id1, 9), entry("a2", id2, 9)},
			push: []rosterEntry{entry("a1", id1, 1), entry("a2", id2, 2)}, clients: []string{"a2"},
			want: "42001 of-b ws a1=9 a2=2",
		},
		{
			name: "a client the node dropped is not brought back", seed: []rosterEntry{entry("a1", id1, 9)},
			push: []rosterEntry{entry("a1", id1, 1), entry("a2", id2, 2)},
			want: "42001 of-b ws a1=9",
		},
		{
			name: "a client the node renamed keeps its new name", seed: []rosterEntry{entry("a1-renamed", id1, 9)},
			push: []rosterEntry{entry("a1", id1, 1)}, want: "42001 of-b ws a1-renamed=9",
		},
		{
			name: "a client renamed here loses its old name", seed: []rosterEntry{entry("a1", id1, 9)},
			push: []rosterEntry{entry("a1-renamed", id1, 1)}, clients: []string{"a1-renamed"},
			want: "42001 of-b ws a1-renamed=1",
		},
		{
			name: "the pushing master's own client goes only when it is named", seed: []rosterEntry{entry("a1", id1, 9), entry("a2", id2, 9)},
			push: []rosterEntry{}, removed: []string{"a2"}, want: "42001 of-b ws a1=9",
		},
		{
			name: "the order of the master stays", seed: []rosterEntry{entry("a3", id3, 9), entry("a1", id1, 9)},
			push:    []rosterEntry{entry("a1", id1, 1), entry("a2", id2, 2), entry("a3", id3, 3)},
			clients: []string{"a2"}, want: "42001 of-b ws a1=9 a2=2 a3=9",
		},
		{
			name: "the named parts are taken", seed: []rosterEntry{entry("a1", id1, 9)}, push: []rosterEntry{entry("a1", id1, 1)},
			fields: []string{"address", "protocol", "remark"}, want: "42002 of-a tcp a1=9 without flow",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			ib := seedSharedNodeInbound(t, model.VLESS, tc.seed, map[string]string{"a1": rosterMasterA, "a2": rosterMasterA})
			if err := database.GetDB().Model(ib).Updates(map[string]any{"remark": "of-b", "stream_settings": ws, "disable_flow": tc.fields != nil}).Error; err != nil {
				t.Fatal(err)
			}
			push := *ib
			push.Remark, push.StreamSettings, push.Port, push.Settings = "of-a", tcp, 42002, rosterSettings(t, model.VLESS, tc.push)
			push.RosterScoped, push.RemovedClients, push.DisableFlow = true, tc.removed, false
			push.NamesChanges, push.ChangedFields, push.ChangedClients = true, tc.fields, tc.clients
			if _, _, err := (&InboundService{FromNodeSync: true, MasterGuid: rosterMasterA}).UpdateInbound(&push); err != nil {
				t.Fatalf("UpdateInbound: %v", err)
			}

			var stored model.Inbound
			if err := database.GetDB().First(&stored, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			network, _ := settingsField(stored.StreamSettings, "network").(string)
			got := fmt.Sprintf("%d %s %s", stored.Port, stored.Remark, network)
			clients, err := ParseInboundSettingsClients(stored.Settings)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range clients {
				got += fmt.Sprintf(" %s=%d", c.Email, c.TotalGB)
			}
			if stored.DisableFlow {
				got += " without flow"
			}
			if got != tc.want {
				t.Fatalf("node holds %q, want %q", got, tc.want)
			}
		})
	}
}

// A client changed while the inbound was a VLESS one has no credential for the protocol B gave it since.
func TestChangedClientsKeepTheProtocolTheyWereMadeFor(t *testing.T) {
	for name, clients := range map[string][]string{"trojan": nil, "vless": {"a1"}} {
		t.Run(name, func(t *testing.T) {
			setupConflictDB(t)
			ib := seedSharedNodeInbound(t, model.Trojan, []rosterEntry{{"email": "a1", "password": "secret", "enable": true}}, nil)
			push := *ib
			push.Protocol = model.VLESS
			push.Settings = rosterSettings(t, model.VLESS, []rosterEntry{vlessEntry("a1", "11111111-1111-4111-8111-111111111111")})
			push.RosterScoped, push.NamesChanges, push.ChangedClients = true, true, clients
			if _, _, err := (&InboundService{FromNodeSync: true, MasterGuid: rosterMasterA}).UpdateInbound(&push); err != nil {
				t.Fatalf("UpdateInbound: %v", err)
			}
			var stored model.Inbound
			if err := database.GetDB().First(&stored, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			held, err := ParseInboundSettingsClients(stored.Settings)
			if err != nil || len(held) != 1 {
				t.Fatalf("clients = %v (%v)", held, err)
			}
			if string(stored.Protocol) != name || rosterCredential(stored.Protocol, held[0]) == "" {
				t.Fatalf("node runs %s for %+v, want %s with its credential", stored.Protocol, held[0], name)
			}
		})
	}
}

func TestScopedPushDetectsRenameByProtocolCredential(t *testing.T) {
	setupConflictDB(t)
	old := rosterEntry{"email": "old", "password": "shared-secret", "enable": true}
	ib := seedSharedNodeInbound(t, model.Trojan, []rosterEntry{old}, map[string]string{"old": rosterMasterB})

	renamed := rosterEntry{"email": "new", "password": "shared-secret", "enable": true}
	pushFromA(t, ib, rosterSettings(t, model.Trojan, []rosterEntry{renamed}), true, nil)

	if links := linkedEmails(t, ib.Id); !reflect.DeepEqual(links, []string{"new"}) {
		t.Fatalf("linked clients = %v, want [new]", links)
	}
}

// The node's replay receipt must tell two pushes apart by their removal list alone.
func TestScopedPushAppliesALaterRemovalOfTheSamePayload(t *testing.T) {
	setupConflictDB(t)
	a1 := vlessEntry("a1", "11111111-1111-4111-8111-111111111111")
	b1 := vlessEntry("b1", "33333333-3333-4333-8333-333333333333")
	ib := seedSharedNodeInbound(t, model.VLESS, []rosterEntry{a1, b1},
		map[string]string{"a1": rosterMasterA, "b1": rosterMasterB})
	payload := rosterSettings(t, model.VLESS, []rosterEntry{a1})

	pushFromA(t, ib, payload, true, nil)
	pushFromA(t, ib, payload, true, []string{"b1"})

	if links := linkedEmails(t, ib.Id); !reflect.DeepEqual(links, []string{"a1"}) {
		t.Fatalf("linked clients = %v, want [a1]", links)
	}
}

func TestScopedPushAppliesDisableFlowToKeptClients(t *testing.T) {
	setupConflictDB(t)
	a1 := vlessEntry("a1", "11111111-1111-4111-8111-111111111111")
	b1 := vlessEntry("b1", "33333333-3333-4333-8333-333333333333")
	b1["flow"] = "xtls-rprx-vision"
	ib := seedSharedNodeInbound(t, model.VLESS, []rosterEntry{a1, b1},
		map[string]string{"a1": rosterMasterA, "b1": rosterMasterB})

	ib.DisableFlow = true
	pushFromA(t, ib, rosterSettings(t, model.VLESS, []rosterEntry{a1}), true, nil)

	if flow, _ := storedRoster(t, ib.Id)["b1"]["flow"].(string); flow != "" {
		t.Fatalf("kept client still carries flow %q on a flow-disabled inbound", flow)
	}
}

// Xray's user index ignores case and refuses the whole config over a second spelling.
func TestScopedPushLeavesOutASecondSpellingOfAKeptClient(t *testing.T) {
	setupConflictDB(t)
	a1 := vlessEntry("a1", "11111111-1111-4111-8111-111111111111")
	stored := vlessEntry("John", "33333333-3333-4333-8333-333333333333")
	ib := seedSharedNodeInbound(t, model.VLESS, []rosterEntry{a1, stored},
		map[string]string{"a1": rosterMasterA, "John": rosterMasterB})

	pushed := vlessEntry("john", "55555555-5555-4555-8555-555555555555")
	pushFromA(t, ib, rosterSettings(t, model.VLESS, []rosterEntry{a1, pushed}), true, nil)

	if links := linkedEmails(t, ib.Id); !reflect.DeepEqual(links, []string{"John", "a1"}) {
		t.Fatalf("linked clients = %v, want the stored spelling only", links)
	}
	if id := storedRoster(t, ib.Id)["John"]["id"]; id != stored["id"] {
		t.Fatalf("credential of John = %v, want the stored one", id)
	}
}

func tunnelEntry(email string, key int, allowedIPs ...string) rosterEntry {
	return rosterEntry{"email": email, "enable": true, "publicKey": tunnelKey(key), "allowedIPs": allowedIPs}
}

func tunnelKey(n int) string {
	raw := make([]byte, 32)
	raw[0] = byte(n)
	return base64.StdEncoding.EncodeToString(raw)
}

func storedAddresses(t *testing.T, inboundID int, email string) []string {
	t.Helper()
	var ib model.Inbound
	if err := database.GetDB().First(&ib, inboundID).Error; err != nil {
		t.Fatalf("load inbound: %v", err)
	}
	clients, err := ParseInboundSettingsClients(ib.Settings)
	if err != nil {
		t.Fatalf("parse clients: %v", err)
	}
	for _, c := range clients {
		if c.Email == email {
			return model.WireguardAllowedIPs(c)
		}
	}
	t.Fatalf("client %s is not stored: %s", email, ib.Settings)
	return nil
}

// Two masters that allocate while apart hand out the same free address (#7874).
func TestScopedPushMovesATunnelClientOffAKeptClientsAddress(t *testing.T) {
	device := func(addr string) map[string]any {
		return map[string]any{
			"id": "66666666-6666-4666-8666-666666666666", "name": "phone", "enable": true,
			"publicKey": tunnelKey(9), "allowedIPs": []string{addr},
		}
	}
	withDevice := tunnelEntry("mine", 3, "10.0.0.9/32")
	withDevice["wireguardDevices"] = []any{device("10.0.0.3/32")}

	cases := []struct {
		name string
		mine rosterEntry
		kept rosterEntry
		want []string
	}{
		{
			name: "allocated address", mine: tunnelEntry("mine", 3, "10.0.0.3/32"),
			kept: tunnelEntry("kept", 2, "10.0.0.3/32"), want: []string{"10.0.0.4/32"},
		},
		{
			name: "only the colliding entry moves", mine: tunnelEntry("mine", 3, "10.0.0.3/32", "192.168.7.0/24"),
			kept: tunnelEntry("kept", 2, "10.0.0.3/32"), want: []string{"10.0.0.4/32", "192.168.7.0/24"},
		},
		{
			name: "a colliding routed range is dropped", mine: tunnelEntry("mine", 3, "10.0.0.5/32", "192.168.7.0/24"),
			kept: tunnelEntry("kept", 2, "10.0.0.3/32", "192.168.7.8/32"), want: []string{"10.0.0.5/32"},
		},
		{
			name: "extra device", mine: withDevice,
			kept: tunnelEntry("kept", 2, "10.0.0.3/32"), want: []string{"10.0.0.9/32", "10.0.0.4/32"},
		},
		{
			name: "free address stays", mine: tunnelEntry("mine", 3, "10.0.0.7/32"),
			kept: tunnelEntry("kept", 2, "10.0.0.3/32"), want: []string{"10.0.0.7/32"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			base := tunnelEntry("base", 1, "10.0.0.2/32")
			ib := seedSharedNodeInbound(t, model.WireGuard, []rosterEntry{base, tc.kept},
				map[string]string{"base": rosterMasterA, "kept": rosterMasterB})

			pushFromA(t, ib, rosterSettings(t, model.WireGuard, []rosterEntry{base, tc.mine}), true, nil)

			if got := storedAddresses(t, ib.Id, "mine"); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("addresses of the pushed client = %v, want %v", got, tc.want)
			}
			kept := model.Client{}
			raw, _ := json.Marshal(tc.kept)
			_ = json.Unmarshal(raw, &kept)
			if got := storedAddresses(t, ib.Id, "kept"); !reflect.DeepEqual(got, kept.AllowedIPs) {
				t.Errorf("addresses of the kept client = %v, want %v", got, kept.AllowedIPs)
			}
		})
	}
}

// Until the master adopts the moved address it pushes the old one again.
func TestRepeatedScopedPushKeepsTheMovedTunnelAddress(t *testing.T) {
	setupConflictDB(t)
	base, kept := tunnelEntry("base", 1, "10.0.0.2/32"), tunnelEntry("kept", 2, "10.0.0.3/32")
	mine := tunnelEntry("mine", 3, "10.0.0.3/32")
	ib := seedSharedNodeInbound(t, model.WireGuard, []rosterEntry{base, kept},
		map[string]string{"base": rosterMasterA, "kept": rosterMasterB})

	pushFromA(t, ib, rosterSettings(t, model.WireGuard, []rosterEntry{base, mine}), true, nil)
	// base's lower address is free now; a fresh allocation would take it.
	pushFromA(t, ib, rosterSettings(t, model.WireGuard, []rosterEntry{mine}), true, []string{"base"})

	if got := storedAddresses(t, ib.Id, "mine"); !reflect.DeepEqual(got, []string{"10.0.0.4/32"}) {
		t.Fatalf("address after a second push = %v, want the one already handed out", got)
	}
}

func amneziaSettings(t *testing.T, cidr int, clients ...rosterEntry) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"clients": clients, "server": map[string]any{
		"subnetIp": "10.66.0.0", "subnetCidr": cidr, "ipv6Enabled": true, "ipv6Subnet": "fd66::/64",
	}})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	return string(raw)
}

func seedSharedAmneziaInbound(t *testing.T, cidr int, kept rosterEntry) *model.Inbound {
	t.Helper()
	setupConflictDB(t)
	ib := seedSharedNodeInbound(t, model.AmneziaWG, []rosterEntry{kept}, map[string]string{"kept": rosterMasterB})
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", ib.Id).
		Update("settings", amneziaSettings(t, cidr, kept)).Error; err != nil {
		t.Fatalf("seed server block: %v", err)
	}
	return ib
}

func TestScopedPushMovesAnAmneziaWGClientInsideItsSubnets(t *testing.T) {
	ib := seedSharedAmneziaInbound(t, 24, tunnelEntry("kept", 2, "10.66.0.2/32", "fd66::2/128"))

	mine := tunnelEntry("mine", 3, "10.66.0.2/32", "fd66::2/128")
	pushFromA(t, ib, amneziaSettings(t, 24, mine), true, nil)

	if got := storedAddresses(t, ib.Id, "mine"); !reflect.DeepEqual(got, []string{"10.66.0.3/32", "fd66::3/128"}) {
		t.Fatalf("addresses of the pushed client = %v, want free ones of both families", got)
	}
}

func TestScopedPushLeavesOutATunnelClientWithNoFreeAddress(t *testing.T) {
	ib := seedSharedAmneziaInbound(t, 30, tunnelEntry("kept", 2, "10.66.0.2/32", "10.66.0.3/32"))

	pushFromA(t, ib, amneziaSettings(t, 30, tunnelEntry("mine", 3, "10.66.0.2/32")), true, nil)

	if links := linkedEmails(t, ib.Id); !reflect.DeepEqual(links, []string{"kept"}) {
		t.Fatalf("linked clients = %v, want the kept client alone on a full subnet", links)
	}
	if got := storedAddresses(t, ib.Id, "kept"); !reflect.DeepEqual(got, []string{"10.66.0.2/32", "10.66.0.3/32"}) {
		t.Fatalf("addresses of the kept client = %v, want its own", got)
	}
}
