package service

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestUpdateVirtualClientRenamesAndMigratesUsage(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	const oldEmail, newEmail = "old-vpn@example.test", "new-vpn@example.test"
	inbound := &model.Inbound{UserId: 1, Tag: "vpn-rename", Protocol: model.OpenVPN, Port: 1194, Enable: false, Settings: `{}`}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	rec := &model.ClientRecord{Email: oldEmail, SubID: "sub-rename", UUID: "11111111-2222-4333-8444-555555555555", Password: "old-pass", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatalf("link client: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: oldEmail, Enable: true, Up: 5, Down: 7}).Error; err != nil {
		t.Fatalf("create usage: %v", err)
	}

	body := []byte(`{"email":"` + newEmail + `","subId":"sub-rename","id":"11111111-2222-4333-8444-555555555555","password":"new-pass","enable":true}`)
	handled, restarted, err := (&ClientService{}).UpdateVirtualClientJSON(oldEmail, body)
	if err != nil || !handled {
		t.Fatalf("UpdateVirtualClientJSON: handled=%v err=%v", handled, err)
	}
	if restarted {
		t.Fatal("disabled inbound should not need a restart flag")
	}
	var renamed model.ClientRecord
	if err := db.Where("email = ?", newEmail).First(&renamed).Error; err != nil {
		t.Fatalf("renamed record missing: %v", err)
	}
	if renamed.Id != rec.Id || renamed.Password != "new-pass" {
		t.Fatalf("renamed record = %+v", renamed)
	}
	var oldCount int64
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", oldEmail).Count(&oldCount).Error; err != nil || oldCount != 0 {
		t.Fatalf("old record count = %d, err=%v", oldCount, err)
	}
	var usage xray.ClientTraffic
	if err := db.Where("email = ?", newEmail).First(&usage).Error; err != nil {
		t.Fatalf("usage not migrated: %v", err)
	}
	if usage.Up != 5 || usage.Down != 7 {
		t.Fatalf("migrated usage = %+v", usage)
	}
}

func TestUpdateVirtualClientRejectsEmailOwnedByAnotherClient(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	inbound := &model.Inbound{UserId: 1, Tag: "vpn-dup", Protocol: model.OpenVPN, Port: 1194, Enable: false, Settings: `{}`}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	for _, email := range []string{"first@example.test", "taken@example.test"} {
		rec := &model.ClientRecord{Email: email, SubID: "sub-" + email, Password: "pass", Enable: true}
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("create %s: %v", email, err)
		}
		if email == "first@example.test" {
			if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error; err != nil {
				t.Fatalf("link first: %v", err)
			}
		}
	}
	body := []byte(`{"email":"taken@example.test","subId":"sub-first@example.test","password":"pass","enable":true}`)
	handled, _, err := (&ClientService{}).UpdateVirtualClientJSON("first@example.test", body)
	if !handled || err == nil {
		t.Fatalf("duplicate rename: handled=%v err=%v", handled, err)
	}
	var still model.ClientRecord
	if err := db.Where("email = ?", "first@example.test").First(&still).Error; err != nil {
		t.Fatalf("old record changed after rejected rename: %v", err)
	}
}

func TestDeleteVirtualClientContextRespectsKeepTraffic(t *testing.T) {
	for _, keep := range []bool{true, false} {
		t.Run("keep="+strconv.FormatBool(keep), func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			db := database.GetDB()
			const email = "vpn-delete@example.test"
			inbound := &model.Inbound{UserId: 1, Tag: "vpn-delete", Protocol: model.OpenVPN, Port: 1194, Enable: false, Settings: `{}`}
			if err := db.Create(inbound).Error; err != nil {
				t.Fatalf("create inbound: %v", err)
			}
			rec := &model.ClientRecord{Email: email, SubID: "sub-delete", Password: "pass", Enable: true}
			if err := db.Create(rec).Error; err != nil {
				t.Fatalf("create client: %v", err)
			}
			if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error; err != nil {
				t.Fatalf("link client: %v", err)
			}
			if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true, Up: 5, Down: 7}).Error; err != nil {
				t.Fatalf("create usage: %v", err)
			}

			handled, err := (&ClientService{}).DeleteVirtualClientContext(context.Background(), email, keep)
			if err != nil || !handled {
				t.Fatalf("DeleteVirtualClientContext: handled=%v err=%v", handled, err)
			}
			var recordCount, usageCount int64
			if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Count(&recordCount).Error; err != nil {
				t.Fatal(err)
			}
			if recordCount != 0 {
				t.Fatalf("client records after delete = %d, want 0", recordCount)
			}
			if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Count(&usageCount).Error; err != nil {
				t.Fatal(err)
			}
			wantUsage := int64(0)
			if keep {
				wantUsage = 1
			}
			if usageCount != wantUsage {
				t.Fatalf("traffic rows after delete = %d, want %d", usageCount, wantUsage)
			}
		})
	}
}
