package service

import (
	"reflect"
	"slices"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestWireguardBatchUsesCanonicalLinkOwner(t *testing.T) {
	for _, tc := range []struct {
		name        string
		firstRemote bool
	}{
		{name: "lowest local ID wins"},
		{name: "master wins over lower remote ID", firstRemote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range []string{"forward", "reverse"} {
				t.Run(order, func(t *testing.T) {
					setupBulkDB(t)
					db := database.GetDB()
					svc := &ClientService{}
					const newEmail, linkedEmail = "new@wg", "linked@wg"
					firstKeepAlive, secondKeepAlive := model.KeepAliveValue("15"), model.KeepAliveValue("25")
					first := model.Client{
						Email: newEmail, Enable: true, PrivateKey: "first-private", PublicKey: "first-public",
						AllowedIPs: []string{"10.100.1.2/32"}, PreSharedKey: "first-psk", KeepAlive: &firstKeepAlive, WgDeviceLimit: 2,
						WireguardDevices: []model.WireguardDevice{{Id: "first-device", AllowedIPs: []string{"10.100.1.3/32"}}},
					}
					second := model.Client{
						Email: newEmail, Enable: true, PrivateKey: "second-private", PublicKey: "second-public",
						AllowedIPs: []string{"10.100.2.2/32"}, PreSharedKey: "second-psk", KeepAlive: &secondKeepAlive, WgDeviceLimit: 3,
						WireguardDevices: []model.WireguardDevice{{Id: "second-device", AllowedIPs: []string{"10.100.2.3/32"}}},
					}
					withBothEmails := func(client model.Client) []model.Client {
						linked := client
						linked.Email = linkedEmail
						return []model.Client{client, linked}
					}
					firstClients, secondClients := withBothEmails(first), withBothEmails(second)
					firstInbound := mkInbound(t, 51930, model.WireGuard, clientsSettings(t, firstClients))
					secondInbound := mkInbound(t, 51931, model.WireGuard, clientsSettings(t, secondClients))
					owner, challenger := firstInbound, secondInbound
					want, challengerClients := first, secondClients
					if tc.firstRemote {
						node := model.Node{Name: "test node"}
						if err := db.Create(&node).Error; err != nil {
							t.Fatal(err)
						}
						if err := db.Model(firstInbound).UpdateColumn("node_id", node.Id).Error; err != nil {
							t.Fatal(err)
						}
						owner, challenger = secondInbound, firstInbound
						want, challengerClients = second, firstClients
					}

					// One record is new; the other is already linked to the inbound
					// that will lose ownership when the preferred target is added.
					if err := svc.SyncInbound(nil, challenger.Id, challengerClients[1:]); err != nil {
						t.Fatal(err)
					}
					deltas := []inboundClientDelta{
						{inboundId: firstInbound.Id, changed: firstClients},
						{inboundId: secondInbound.Id, changed: secondClients},
					}
					if order == "reverse" {
						slices.Reverse(deltas)
					}
					if err := db.Transaction(func(tx *gorm.DB) error {
						return svc.ApplyMultiInboundClientDelta(tx, deltas)
					}); err != nil {
						t.Fatal(err)
					}
					for _, email := range []string{newEmail, linkedEmail} {
						assertWireguardOwnerRecord(t, email, want)
						record := lookupClientRecord(t, email)
						var links []int
						if err := db.Model(&model.ClientInbound{}).Where("client_id = ?", record.Id).
							Order("inbound_id").Pluck("inbound_id", &links).Error; err != nil || !slices.Equal(links, []int{firstInbound.Id, secondInbound.Id}) {
							t.Fatalf("%s links = %v, error: %v", email, links, err)
						}
					}
					for _, original := range []*model.Inbound{firstInbound, secondInbound} {
						var stored model.Inbound
						if err := db.First(&stored, original.Id).Error; err != nil || stored.Settings != original.Settings {
							t.Fatalf("inbound %d settings changed, error: %v", original.Id, err)
						}
					}

					// An existing higher-ranked link still owns the record when it
					// is outside the delta, then yields ownership when detached.
					if err := svc.ApplyInboundClientDelta(db, challenger.Id, challengerClients, nil); err != nil {
						t.Fatal(err)
					}
					assertWireguardOwnerRecord(t, newEmail, want)
					if err := db.Transaction(func(tx *gorm.DB) error {
						return svc.ApplyMultiInboundClientDelta(tx, []inboundClientDelta{
							{inboundId: owner.Id, detachEmails: []string{newEmail}},
							{inboundId: challenger.Id, changed: challengerClients[:1]},
						})
					}); err != nil {
						t.Fatal(err)
					}
					assertWireguardOwnerRecord(t, newEmail, challengerClients[0])
				})
			}
		})
	}
}

func assertWireguardOwnerRecord(t *testing.T, email string, want model.Client) {
	t.Helper()
	got := lookupClientRecord(t, email)
	expected := want.ToRecord()
	if got.PrivateKey != expected.PrivateKey || got.PublicKey != expected.PublicKey || got.AllowedIPs != expected.AllowedIPs ||
		got.PreSharedKey != expected.PreSharedKey || got.KeepAlive != expected.KeepAlive || got.WgDeviceLimit != expected.WgDeviceLimit ||
		!reflect.DeepEqual(got.WireguardDevices, expected.WireguardDevices) {
		t.Fatalf("%s shared peer fields did not come from %s", email, want.PublicKey)
	}
}
