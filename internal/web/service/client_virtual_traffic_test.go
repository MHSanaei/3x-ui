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

func TestVirtualClientCreateAndUpdateMaintainTrafficEnforcementRow(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", root)
	db := database.GetDB()
	inbound := &model.Inbound{UserId: 1, Tag: "vpn-traffic", Protocol: model.OpenVPN, Port: 1194, Enable: true, Settings: `{"port":1194,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	client := model.Client{Email: "virt-traffic@example.test", Password: "pass", Enable: true, TotalGB: 5000}
	if _, err := (&ClientService{}).createVirtualInboundClients(client, &ClientCreatePayload{InboundIds: []int{inbound.Id}}, time.Now().UnixMilli(), 0); err != nil {
		t.Fatalf("createVirtualInboundClients: %v", err)
	}
	var row xray.ClientTraffic
	if err := db.Where("email = ?", client.Email).First(&row).Error; err != nil {
		t.Fatalf("virtual client has no traffic enforcement row: %v", err)
	}
	if row.Total != 5000 || !row.Enable {
		t.Fatalf("created traffic row = %+v, want total=5000 enabled", row)
	}
	body := []byte(`{"email":"virt-traffic@example.test","password":"pass","enable":true,"totalGB":9000}`)
	if handled, _, err := (&ClientService{}).UpdateVirtualClientJSON(client.Email, body); err != nil || !handled {
		t.Fatalf("UpdateVirtualClientJSON: handled=%v err=%v", handled, err)
	}
	if err := db.Where("email = ?", client.Email).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Total != 9000 {
		t.Fatalf("traffic row total after edit = %d, want 9000", row.Total)
	}
}
