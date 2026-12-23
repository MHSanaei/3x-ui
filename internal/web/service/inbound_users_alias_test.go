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
