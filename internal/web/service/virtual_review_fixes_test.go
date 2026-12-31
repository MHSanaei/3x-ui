package service

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// The auto-renew tick used to sync a virtual inbound against its empty settings
// JSON, detaching every OpenVPN client on the way out.
func TestAutoRenewKeepsVirtualInboundClientLinks(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	inbound := &model.Inbound{
		UserId: 1, Tag: "vpn-renew", Protocol: model.OpenVPN, Port: 1194, Enable: true,
		Settings: `{"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	rec := &model.ClientRecord{Email: "vpn-renew@example.test", SubID: "sub-renew", Password: "pass", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatalf("link client: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{
		InboundId: inbound.Id, Email: rec.Email, Enable: true,
		ExpiryTime: time.Now().UnixMilli() - 1000, Reset: 1,
	}).Error; err != nil {
		t.Fatalf("create traffic: %v", err)
	}

	if _, _, err := (&InboundService{}).autoRenewClients(db, newTrafficMutationBatch()); err != nil {
		t.Fatalf("autoRenewClients: %v", err)
	}
	var links int64
	if err := db.Model(&model.ClientInbound{}).Where("inbound_id = ? AND client_id = ?", inbound.Id, rec.Id).Count(&links).Error; err != nil {
		t.Fatalf("count links: %v", err)
	}
	if links != 1 {
		t.Fatalf("client links = %d, want 1 (auto-renew detached the OpenVPN client)", links)
	}
}

// A virtual-inbound create must reuse the ordinary email/subId checks instead
// of overwriting an existing customer that reuses the email with a new subId.
func TestCreateVirtualClientRejectsEmailWithAnotherSubID(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	inbound := &model.Inbound{
		UserId: 1, Tag: "vpn-dup", Protocol: model.OpenVPN, Port: 1194, Enable: true,
		Settings: `{"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	existing := &model.ClientRecord{Email: "taken@example.test", SubID: "sub-original", Password: "pass", Enable: true}
	if err := db.Create(existing).Error; err != nil {
		t.Fatalf("create existing client: %v", err)
	}

	_, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{
		Client: model.Client{
			Email: "taken@example.test", SubID: "sub-other", Password: "overwrite",
			ID: "11111111-2222-4333-8444-555555555555", Enable: true,
		},
		InboundIds: []int{inbound.Id},
	})
	if err == nil {
		t.Fatal("Create succeeded, want an email-already-in-use error")
	}
	var stored model.ClientRecord
	if err := db.Where("email = ?", existing.Email).First(&stored).Error; err != nil {
		t.Fatalf("reload client: %v", err)
	}
	if stored.SubID != "sub-original" || stored.Password != "pass" {
		t.Fatalf("existing client overwritten: %+v", stored)
	}
}
