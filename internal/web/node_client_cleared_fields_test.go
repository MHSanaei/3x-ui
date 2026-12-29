package web

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// What the master takes from a client leaves out its JSON key; the node may not read that as "keep it".
func TestNodeDropsWhatTheMasterClearedOnAClient(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	stream := `{"network":"tcp","security":"reality","realitySettings":{"dest":"example.com:443","serverNames":["example.com"],"privateKey":"` +
		base64.RawURLEncoding.EncodeToString(key.Bytes()) + `","shortIds":["ab"]}}`
	inbound := func(c model.Client) *model.Inbound {
		settings, err := json.Marshal(map[string]any{"clients": []model.Client{c}, "decryption": "none"})
		if err != nil {
			t.Fatal(err)
		}
		ib := masterInbound("cleared", true)
		ib.Settings, ib.StreamSettings = string(settings), stream
		return ib
	}
	for _, tc := range []struct {
		name          string
		stripProtobuf bool
		wholeInbound  bool
	}{
		{"client over Protobuf", false, false},
		{"client over JSON", true, false},
		{"whole inbound", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := startContractNode(t)
			node.stripProtobuf.Store(tc.stripProtobuf)
			master, ctx := node.masterWithToken(t, model.ApiScopeNodeSync), context.Background()
			plain := model.Client{Email: "c0", ID: "0b6d5c2e-7c1a-4f4e-9d3b-000000000000", SubID: "s-c0", Enable: true}
			full := plain
			full.Flow, full.Group, full.AdTag = "xtls-rprx-vision", "vip", "0123456789abcdef0123456789abcdef"
			full.Reverse = &model.ClientReverse{Tag: "portal"}
			if err := master.AddInbound(ctx, inbound(full)); err != nil {
				t.Fatal(err)
			}
			check := func(want model.Client) {
				t.Helper()
				row, _ := nodeRow(t, contractTag)
				entries, err := service.ParseInboundSettingsClients(row.Settings)
				if err != nil || len(entries) != 1 {
					t.Fatalf("node has the entries %v, err %v", entries, err)
				}
				runs, err := (&service.InboundService{}).ListClientsForInbound(row.Id)
				if err != nil || len(runs) != 1 {
					t.Fatalf("node runs the clients %v, err %v", runs, err)
				}
				for name, got := range map[string]model.Client{"lists": entries[0], "runs": runs[0]} {
					if got.Flow != want.Flow || got.Group != want.Group || got.AdTag != want.AdTag || (got.Reverse == nil) != (want.Reverse == nil) {
						t.Errorf("node %s flow %q, group %q, ad tag %q, reverse %v", name, got.Flow, got.Group, got.AdTag, got.Reverse)
					}
				}
			}
			check(full)
			if tc.wholeInbound {
				err = master.UpdateInbound(ctx, inbound(full), inbound(plain))
			} else {
				_, err = master.UpdateUser(ctx, inbound(plain), "c0", plain)
			}
			if err != nil {
				t.Fatal(err)
			}
			check(plain)
		})
	}
}
