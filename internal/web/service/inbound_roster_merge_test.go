package service

import (
	"encoding/json"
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
	if protocol == model.VLESS {
		fields["decryption"] = "none"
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
		Where("ci.inbound_id = ?", inboundID).Order("clients.email").
		Pluck("clients.email", &emails).Error; err != nil {
		t.Fatalf("linked emails: %v", err)
	}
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
