package database

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Releases up to v3.13.0 gave the core one password per client for all inbounds and told no membership. A start
// of this one must leave every client the password that let it in, and take in what an older build changed.
func TestStartGivesEachMembershipItsPassword(t *testing.T) {
	const (
		shared = "of-the-client"
		entry  = "of-the-entry"
		key    = "ZmVkY2JhOTg3NjU0MzIxMA=="
		ss     = `{"method":"2022-blake3-aes-128-gcm","password":"MDEyMzQ1Njc4OWFiY2RlZg==","clients":[%s]}`
		plain  = `{"keep":"me","clients":[%s]}`
	)
	for _, tc := range []struct {
		name            string
		protocol        model.Protocol
		settings        string
		onNode          bool
		entry, recorded string
		want            string
	}{
		{"the same everywhere", model.Trojan, plain, false, shared, "", shared},
		{"Trojan ran with the client's", model.Trojan, plain, false, entry, "", shared},
		{"Shadowsocks without keys ran with the client's", model.Shadowsocks, `{"method":"aes-256-gcm","clients":[%s]}`, false, entry, "", shared},
		{"Shadowsocks 2022 cannot run with it", model.Shadowsocks, ss, false, key, "", key},
		{"TUIC ran with that of the entry", model.TUIC, plain, false, entry, "", entry},
		{"a node runs what its copy says", model.Trojan, plain, true, entry, "", entry},
		{"recorded by this release", model.Trojan, plain, false, entry, entry, entry},
		{"changed by an older release since", model.Trojan, plain, false, entry, "of-before", entry},
		{"another protocol", model.VLESS, plain, false, entry, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x-ui.db")
			t.Cleanup(func() { _ = CloseDB() })
			if err := InitDB(path); err != nil {
				t.Fatal(err)
			}
			client := model.ClientRecord{Email: "a", Password: shared, SubID: "suba", Enable: true}
			ib := model.Inbound{
				Tag: "in", Port: 443, Protocol: tc.protocol, Enable: true,
				Settings: fmt.Sprintf(tc.settings, fmt.Sprintf(`{"email":"a","password":%q,"subId":"suba"}`, tc.entry)),
			}
			if tc.onNode {
				node := model.Node{Name: "n", Address: "127.0.0.1", Port: 2053}
				if err := db.Create(&node).Error; err != nil {
					t.Fatal(err)
				}
				ib.NodeID = &node.Id
			}
			for _, row := range []any{&client, &ib} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: ib.Id, Password: tc.recorded}).Error; err != nil {
				t.Fatal(err)
			}
			if err := CloseDB(); err != nil {
				t.Fatal(err)
			}

			if err := InitDB(path); err != nil {
				t.Fatal(err)
			}
			var link model.ClientInbound
			if err := db.Take(&link).Error; err != nil || link.Password != tc.want {
				t.Fatalf("the membership has the password %q (%v), want %q", link.Password, err, tc.want)
			}
			var stored model.Inbound
			if err := db.Take(&stored, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			var settings struct {
				Keep    string
				Clients []struct{ Email, Password, SubID string }
			}
			if err := json.Unmarshal([]byte(stored.Settings), &settings); err != nil {
				t.Fatal(err)
			}
			wantEntry := tc.want
			if wantEntry == "" {
				wantEntry = tc.entry
			}
			if len(settings.Clients) != 1 || settings.Clients[0].Password != wantEntry || settings.Clients[0].SubID != "suba" ||
				tc.settings == plain && settings.Keep != "me" {
				t.Fatalf("the inbound is %s, want the client's entry with the password %q", stored.Settings, wantEntry)
			}
		})
	}
}
