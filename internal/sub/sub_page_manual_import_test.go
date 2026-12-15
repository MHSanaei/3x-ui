package sub

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// addHandImportInbounds attaches MTProto, WireGuard and AmneziaWG inbounds to the
// hwid router's client, next to its VLESS inbound.
func addHandImportInbounds(t *testing.T, subID string) {
	t.Helper()
	db := database.GetDB()
	var client model.ClientRecord
	if err := db.Where("sub_id = ?", subID).First(&client).Error; err != nil {
		t.Fatalf("load client: %v", err)
	}
	if err := db.Model(&client).UpdateColumn("secret", mtprotoTestSecret).Error; err != nil {
		t.Fatalf("set mtproto secret: %v", err)
	}
	wgServer, _ := mustWireguardKeypair(t)
	awgServer, awgServerPublic := mustWireguardKeypair(t)
	wgPeer, _ := mustWireguardKeypair(t)
	awgPeer, _ := mustWireguardKeypair(t)
	peer := `"clients":[{"email":%q,"privateKey":%q,"allowedIPs":["10.0.0.2/32"],"enable":true}]`
	for _, ib := range []*model.Inbound{
		{Tag: "page-mtproto", Port: 8443, Protocol: model.MTProto, Settings: `{"fakeTlsDomain":"www.cloudflare.com","clients":[]}`},
		{Tag: "page-wireguard", Port: 51820, Protocol: model.WireGuard, Settings: fmt.Sprintf(`{"secretKey":%q,`+peer+`}`, wgServer, client.Email, wgPeer)},
		{Tag: "page-amneziawg", Port: 51821, Protocol: model.AmneziaWG, Settings: fmt.Sprintf(`{"server":{"privateKey":%q,"publicKey":%q,"mtu":1420},`+peer+`}`, awgServer, awgServerPublic, client.Email, awgPeer)},
	} {
		ib.UserId, ib.Enable = 1, true
		if err := db.Create(ib).Error; err != nil {
			t.Fatalf("seed %s: %v", ib.Tag, err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatalf("attach %s: %v", ib.Tag, err)
		}
	}
}

func linkSchemes(links []string) []string {
	var schemes []string
	for _, link := range links {
		scheme, _, _ := strings.Cut(link, "://")
		schemes = append(schemes, scheme)
	}
	return schemes
}

// Under a device limit the page keeps the configs no device-checked app fetches
// (Telegram, WireGuard apps, routers) and leaves the rest to the gated routes (#6725).
func TestSubPageKeepsHandImportedConfigsUnderDeviceLimit(t *testing.T) {
	const vlessUUID = "11111111-2222-4333-8444-555555555555"
	for _, tc := range []struct {
		name        string
		limit       int
		wantSchemes []string
	}{
		{name: "no device limit", limit: 0, wantSchemes: []string{"vless", "tg", "wireguard", "vpn"}},
		{name: "device limit", limit: 1, wantSchemes: []string{"tg", "wireguard", "vpn"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, subID := initHwidSubRouter(t, tc.limit, WithSUBEncryption(false))
			addHandImportInbounds(t, subID)

			rec := requestSub(t, router, http.MethodGet, "/sub/"+subID, "", "text/html")
			data := readInjectedSubPageData(t, rec)
			if got := linkSchemes(data.Links); !reflect.DeepEqual(got, tc.wantSchemes) {
				t.Fatalf("page configs = %q, want schemes %q", data.Links, tc.wantSchemes)
			}
			if listed := strings.Contains(rec.Body.String(), vlessUUID); listed != (tc.limit == 0) {
				t.Fatalf("page carries the VLESS config = %v, want %v", listed, tc.limit == 0)
			}
			if !reflect.DeepEqual(dedupeEmails(data.Emails), []string{"route@example.com"}) {
				t.Fatalf("page lost the client's email: %q", data.Emails)
			}

			app := requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-one", "")
			for _, want := range []string{vlessUUID, "tg://proxy", "wireguard://", "vpn://"} {
				if app.Code != http.StatusOK || !strings.Contains(app.Body.String(), want) {
					t.Fatalf("app fetch = %d without %q: %s", app.Code, want, app.Body)
				}
			}
		})
	}
}
