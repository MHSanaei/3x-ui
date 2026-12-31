package service

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// An OpenVPN inbound keeps its clients only in the normalized tables, so the
// settings blob has no clients array to locate them by. The edit must use the
// normalized rows instead of failing with "empty client ID" or an index panic.
func TestUpdateInboundClientForOpenVPNWithoutSettingsClients(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	db := database.GetDB()

	inbound := &model.Inbound{
		UserId: 1, Tag: "vpn-edit", Protocol: model.OpenVPN, Port: 1194, Enable: false,
		Settings: `{"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	rec := &model.ClientRecord{
		Email: "vpn-edit@example.test", SubID: "sub-edit",
		UUID: "11111111-2222-4333-8444-555555555555", Password: "old-pass", Enable: true,
	}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatalf("link client: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: rec.Email, Enable: true}).Error; err != nil {
		t.Fatalf("create usage: %v", err)
	}

	payload, err := json.Marshal(map[string][]model.Client{"clients": {{
		Email:    rec.Email,
		SubID:    rec.SubID,
		ID:       rec.UUID,
		Password: "new-pass",
		Enable:   true,
	}}})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if _, err := (&ClientService{}).UpdateInboundClient(&InboundService{}, &model.Inbound{Id: inbound.Id, Settings: string(payload)}, rec.Email); err != nil {
		t.Fatalf("UpdateInboundClient: %v", err)
	}

	var got model.ClientRecord
	if err := db.Where("email = ?", rec.Email).First(&got).Error; err != nil {
		t.Fatalf("reload client: %v", err)
	}
	if got.Password != "new-pass" {
		t.Fatalf("password = %q, want %q", got.Password, "new-pass")
	}
}
