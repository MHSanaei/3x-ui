package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// One save of the client form moves a client between inbounds: the edit for those that stay, the attach with
// what was typed for the new ones, then the detach. Stored and typed values suit only one side each.
func TestOneSaveMovesAClientToAnInboundItsOldValuesDoNotSuit(t *testing.T) {
	const psk = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	type peer struct{ email, keepAlive, psk, forwards, address string }
	for _, tc := range []struct {
		name    string
		email   string
		seed    string
		stays   []string
		joins   string
		leaves  []string
		edit    map[string]any
		address string
		want    map[string]peer
	}{
		{
			"a keepalive range for AmneziaWG in place of WireGuard", "mover", `{"keepAlive":25}`,
			nil, "amneziawg",
			[]string{"wireguard"},
			map[string]any{"keepAlive": "20-30", "preSharedKey": psk, "forwardedPorts": "18080"},
			"10.8.1.9/32",
			map[string]peer{"amneziawg": {"mover", "20-30", psk, "18080", "10.8.1.9/32"}},
		},
		{
			"a plain keepalive for WireGuard next to AmneziaWG", "mover", `{"keepAlive":"20-30"}`,
			[]string{"amneziawg"},
			"wireguard", nil,
			map[string]any{"keepAlive": 25},
			"10.0.0.9/32",
			map[string]peer{"amneziawg": {"mover", "25", "", "", "10.8.1.2/32"}, "wireguard": {"mover", "25", "", "", "10.0.0.9/32"}},
		},
		{
			"a name without a colon for MASQUE next to VLESS", "a:b", `{}`,
			[]string{"vless"},
			"masque", nil,
			map[string]any{"email": "ab"},
			"",
			map[string]peer{"vless": {email: "ab"}, "masque": {email: "ab"}},
		},
		{
			"a name without a colon for MASQUE in place of VLESS", "a:b", `{}`,
			nil, "masque",
			[]string{"vless"},
			map[string]any{"email": "ab"},
			"",
			map[string]peer{"masque": {email: "ab"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			db := database.GetDB()
			ids := map[string]int{}
			for i, protocol := range []string{"vless", "masque", "wireguard", "amneziawg"} {
				inbound := &model.Inbound{
					UserId: 1, Enable: true, Port: 43360 + i, Tag: "move-" + protocol, Protocol: model.Protocol(protocol),
					Settings: `{"clients":[]}`, StreamSettings: `{"network":"tcp","security":"none"}`,
				}
				if protocol == "amneziawg" {
					inbound.Settings = `{"server":{"privateKey":"server","publicKey":"server-pub","subnetIp":"10.8.1.0","subnetCidr":24},"clients":[]}`
				}
				if err := db.Create(inbound).Error; err != nil {
					t.Fatal(err)
				}
				ids[protocol] = inbound.Id
			}
			a := &ClientController{}
			post := func(handler gin.HandlerFunc, email, query string, body any) {
				t.Helper()
				c, w := postCtx(t, email, body)
				c.Request.URL.RawQuery = query
				handler(c)
				var answer struct {
					Success bool   `json:"success"`
					Msg     string `json:"msg"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || !answer.Success {
					t.Fatalf("save refused: %s (%v)", w.Body.String(), err)
				}
			}
			idsOf := func(protocols []string) []int {
				out := make([]int, 0, len(protocols))
				for _, protocol := range protocols {
					out = append(out, ids[protocol])
				}
				return out
			}

			seed := map[string]any{}
			if err := json.Unmarshal([]byte(tc.seed), &seed); err != nil {
				t.Fatal(err)
			}
			maps.Copy(seed, map[string]any{"email": tc.email, "subId": "mover-sub", "enable": true, "totalGB": 1000})
			raw, err := json.Marshal(map[string]any{"client": seed, "inboundIds": idsOf(slices.Concat(tc.stays, tc.leaves))})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			a.create(c)
			if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", tc.email).Update("up", 900).Error; err != nil {
				t.Fatal(err)
			}

			typed := map[string]any{"email": tc.email, "subId": "mover-sub", "enable": true, "totalGB": 5000}
			maps.Copy(typed, tc.edit)
			if tc.address != "" {
				typed["allowedIPsByInbound"] = map[int][]string{ids[tc.joins]: {tc.address}}
			}
			name := typed["email"].(string)
			query := ""
			if len(tc.leaves) > 0 {
				query = "inboundIds=0"
				for _, id := range idsOf(tc.stays) {
					query += fmt.Sprintf(",%d", id)
				}
			}
			post(a.update, tc.email, query, typed)
			post(a.attach, name, "", map[string]any{"inboundIds": []int{ids[tc.joins]}, "client": typed})
			if len(tc.leaves) > 0 {
				post(a.detach, name, "", map[string]any{"inboundIds": idsOf(tc.leaves)})
			}

			got := map[string]peer{}
			for protocol, id := range ids {
				inbound, err := (&service.InboundService{}).GetInbound(id)
				if err != nil {
					t.Fatal(err)
				}
				clients, err := (&service.InboundService{}).GetClients(inbound)
				if err != nil {
					t.Fatal(err)
				}
				for _, client := range clients {
					holds := peer{email: client.Email, psk: client.PreSharedKey, forwards: client.ForwardedPortsSpec()}
					if client.KeepAlive != nil {
						holds.keepAlive = client.KeepAlive.String()
					}
					if len(client.AllowedIPs) > 0 {
						holds.address = client.AllowedIPs[0]
					}
					if client.TotalGB != 5000 {
						t.Errorf("quota on %s = %d, want 5000", protocol, client.TotalGB)
					}
					got[protocol] = holds
				}
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("inbounds hold %+v, want %+v", got, tc.want)
			}
			var record model.ClientRecord
			if err := db.Where("sub_id = ?", "mover-sub").First(&record).Error; err != nil {
				t.Fatal(err)
			}
			var usage xray.ClientTraffic
			if err := db.Where("email = ?", name).First(&usage).Error; err != nil {
				t.Fatal(err)
			}
			if record.Email != name || record.TotalGB != 5000 || usage.Total != 5000 || usage.Up != 900 {
				t.Errorf("record %q quota %d, usage row quota %d used %d; want %q, 5000, 5000, 900", record.Email, record.TotalGB, usage.Total, usage.Up, name)
			}
		})
	}
}
