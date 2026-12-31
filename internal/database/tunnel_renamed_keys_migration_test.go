package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The form knows only the new names and drops the rest, so editing a Tunnel saved before v3.1.0
// lost its target. The core prefers the old name where both are set.
func TestTunnelRenamedKeysSeeder(t *testing.T) {
	initMigrateDB(t)
	cases := map[int]struct {
		protocol     model.Protocol
		stored, want string
	}{
		1001: {
			model.Tunnel,
			`{"address":"10.0.0.1","port":53,"network":"udp","followRedirect":false}`,
			`{"allowedNetwork":"udp","followRedirect":false,"rewriteAddress":"10.0.0.1","rewritePort":53}`,
		},
		1002: {
			model.Tunnel,
			`{"address":"10.0.0.1","port":53,"rewriteAddress":"10.0.0.2","rewritePort":54}`,
			`{"rewriteAddress":"10.0.0.1","rewritePort":53}`,
		},
		1003: {
			model.Tunnel,
			`{"address":null,"port":0,"rewriteAddress":"10.0.0.2","rewritePort":54}`,
			`{"rewriteAddress":"10.0.0.2","rewritePort":54}`,
		},
		1004: {model.Tunnel, `{"rewriteAddress":"10.0.0.2", "rewritePort":54}`, `{"rewriteAddress":"10.0.0.2", "rewritePort":54}`},
		1005: {model.WireGuard, `{"address":["10.0.0.1/32"]}`, `{"address":["10.0.0.1/32"]}`},
	}
	for port, tc := range cases {
		inbound := &model.Inbound{Port: port, Protocol: tc.protocol, Tag: tc.stored, Settings: tc.stored}
		if err := GetDB().Create(inbound).Error; err != nil {
			t.Fatalf("create inbound: %v", err)
		}
	}

	rerunSeeder(t, "TunnelRenamedKeysFix")

	var rows []model.Inbound
	if err := GetDB().Find(&rows).Error; err != nil || len(rows) != len(cases) {
		t.Fatalf("reload inbounds: %d, %v", len(rows), err)
	}
	for _, row := range rows {
		if want := cases[row.Port].want; row.Settings != want {
			t.Errorf("%s\n got: %s\nwant: %s", cases[row.Port].stored, row.Settings, want)
		}
	}
}
