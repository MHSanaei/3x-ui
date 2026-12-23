package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestRemoveRetiredVpnProtocolsKeepsOpenVPNAndClients(t *testing.T) {
	if err := InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	removed := &model.Inbound{UserId: 1, Enable: true, Tag: "retired-l2tp", Port: 1701, Protocol: model.Protocol("l2tp")}
	kept := &model.Inbound{UserId: 1, Enable: true, Tag: "kept-openvpn", Port: 1194, Protocol: model.OpenVPN}
	for _, ib := range []*model.Inbound{removed, kept} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	client := &model.ClientRecord{Email: "kept@example.test", Password: "pass", Enable: true}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: removed.Id}).Error; err != nil {
		t.Fatal(err)
	}

	if err := removeRetiredVpnProtocols(db); err != nil {
		t.Fatalf("removeRetiredVpnProtocols: %v", err)
	}

	var inbounds []model.Inbound
	if err := db.Order("id").Find(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	if len(inbounds) != 1 || inbounds[0].Tag != kept.Tag {
		t.Fatalf("inbounds after migration = %+v, want only %q", inbounds, kept.Tag)
	}
	var links int64
	if err := db.Model(&model.ClientInbound{}).Where("inbound_id = ?", removed.Id).Count(&links).Error; err != nil {
		t.Fatal(err)
	}
	if links != 0 {
		t.Fatalf("retired inbound kept %d client links", links)
	}
	var clients int64
	if err := db.Model(&model.ClientRecord{}).Where("id = ?", client.Id).Count(&clients).Error; err != nil {
		t.Fatal(err)
	}
	if clients != 1 {
		t.Fatal("migration deleted the client record")
	}
}
