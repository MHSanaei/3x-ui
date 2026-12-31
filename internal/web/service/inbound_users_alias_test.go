package service

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The core reads "users" as well as the older names. The panel reads only those, so an HTTP proxy
// lost its password and clients ran without a quota or an expiry.
func TestAddInbound_TakesUsersForAccountsAndClients(t *testing.T) {
	setupBulkDB(t)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(&fakeNodeRuntime{})

	account := `[{"user":"alice","pass":"secret"}]`
	client := `[{"id":"8c14d6f7-2e3b-4a91-9d24-3f7a6b8c1e02","email":"alice@users","enable":true}]`
	for i, tc := range []struct {
		name     string
		protocol model.Protocol
		settings string
		key      string
		want     string
	}{
		{"http", model.HTTP, `{"users":` + account + `}`, "accounts", account},
		{"mixed", model.Mixed, `{"auth":"password","users":` + account + `}`, "accounts", account},
		{"accounts win", model.HTTP, `{"accounts":` + account + `,"users":[{"user":"b","pass":"b"}]}`, "accounts", account},
		{"null accounts are absent", model.HTTP, `{"accounts":null,"users":` + account + `}`, "accounts", account},
		{"vless", model.VLESS, `{"decryption":"none","users":` + client + `}`, "clients", client},
	} {
		t.Run(tc.name, func(t *testing.T) {
			added, _, err := (&InboundService{}).AddInbound(&model.Inbound{
				Tag: tc.name, Enable: true, Port: 31400 + i, Protocol: tc.protocol, Settings: tc.settings,
			})
			if err != nil {
				t.Fatalf("AddInbound: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(added.Settings), &got); err != nil {
				t.Fatal(err)
			}
			if _, kept := got["users"]; kept {
				t.Fatalf(`"users" is still stored, a core before it would ignore it: %s`, added.Settings)
			}
			entries, _ := got[tc.key].([]any)
			var want []map[string]any
			_ = json.Unmarshal([]byte(tc.want), &want)
			if len(entries) != 1 {
				t.Fatalf("%s = %v, want one entry", tc.key, got[tc.key])
			}
			entry, _ := entries[0].(map[string]any)
			for field, value := range want[0] {
				if !reflect.DeepEqual(entry[field], value) {
					t.Fatalf("%s[0].%s = %v, want %v", tc.key, field, entry[field], value)
				}
			}
		})
	}
}

// Upstream's older names for a Tunnel's target still work in the core, which prefers them. The form drops
// them, so an edit lost the target, and the port check took a UDP listener for a TCP one.
func TestTunnelTakesTheOldNamesOfItsTarget(t *testing.T) {
	setupBulkDB(t)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(&fakeNodeRuntime{})
	svc := &InboundService{}
	old := `{"address":"10.0.0.1","port":53,"network":"udp","rewriteAddress":"10.0.0.2","portMap":{"80":"a:80"}}`
	want := map[string]any{
		"rewriteAddress": "10.0.0.1", "rewritePort": float64(53), "allowedNetwork": "udp",
		"portMap": map[string]any{"80": "a:80"},
	}
	check := func(settings string) {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal([]byte(settings), &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("stored settings = %v, want %v", got, want)
		}
	}

	if _, _, err := svc.AddInbound(&model.Inbound{
		Tag: "tcp", Enable: true, Port: 31500, Protocol: model.Tunnel, Settings: `{"allowedNetwork":"tcp"}`,
	}); err != nil {
		t.Fatal(err)
	}
	added, _, err := svc.AddInbound(&model.Inbound{Tag: "udp", Enable: true, Port: 31500, Protocol: model.Tunnel, Settings: old})
	if err != nil {
		t.Fatalf("a UDP tunnel beside a TCP one on the same port: %v", err)
	}
	check(added.Settings)

	edit := *added
	edit.Settings = old
	updated, _, err := svc.UpdateInbound(&edit)
	if err != nil {
		t.Fatal(err)
	}
	check(updated.Settings)
}

// The core takes these spellings, but the port check read a list as TCP alone, and a link carried a
// method name that clients do not know.
func TestSettingsValuesAreStoredInThePanelsSpelling(t *testing.T) {
	for _, tc := range []struct {
		protocol model.Protocol
		in, want string
	}{
		{model.Shadowsocks, `{"method":"AEAD_AES_256_GCM","network":"UDP,tcp"}`, `{"method":"aes-256-gcm","network":"tcp,udp"}`},
		{model.Shadowsocks, `{"method":"2022-BLAKE3-aes-128-gcm"}`, `{"method":"2022-blake3-aes-128-gcm"}`},
		{model.Tunnel, `{"network":["tcp","udp"]}`, `{"allowedNetwork":"tcp,udp"}`},
	} {
		t.Run(tc.in, func(t *testing.T) {
			inbound := &model.Inbound{Protocol: tc.protocol, Settings: tc.in}
			canonicalizeSettingsNames(inbound)
			var got, want any
			_ = json.Unmarshal([]byte(inbound.Settings), &got)
			_ = json.Unmarshal([]byte(tc.want), &want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %v\nwant %v", got, want)
			}
		})
	}
}
