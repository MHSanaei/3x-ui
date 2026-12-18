package service

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodeTrafficSnapshotMatchesLegacyAttachedRoster(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "snapshot-roster-equiv.db"))

	// Inbounds: two for user 1, one for user 2.
	ib1 := model.Inbound{UserId: 1, Tag: "u1-a", Protocol: model.VLESS, Settings: `{"clients":[]}`}
	ib2 := model.Inbound{UserId: 1, Tag: "u1-b", Protocol: model.VLESS, Settings: `{"clients":[]}`}
	ibOther := model.Inbound{UserId: 2, Tag: "u2-a", Protocol: model.VLESS, Settings: `{"clients":[]}`}
	for _, ib := range []*model.Inbound{&ib1, &ib2, &ibOther} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}

	// Clients covering owned-only, attached-only (traffic homed outside user 1's inbounds),
	// overlapping + multi-link, blank email, and other-user-only.
	cAttachedMulti := model.ClientRecord{Email: "multi@example.test", UUID: "u-multi", Enable: true}
	cAttachedOutside := model.ClientRecord{Email: "outside@example.test", UUID: "u-out", Enable: true}
	cBlank := model.ClientRecord{Email: "", UUID: "u-blank", Enable: true}
	cOtherUser := model.ClientRecord{Email: "other-user@example.test", UUID: "u-other", Enable: true}
	for _, c := range []*model.ClientRecord{&cAttachedMulti, &cAttachedOutside, &cBlank, &cOtherUser} {
		if err := db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []model.ClientInbound{
		{InboundId: ib1.Id, ClientId: cAttachedMulti.Id},
		{InboundId: ib2.Id, ClientId: cAttachedMulti.Id},
		{InboundId: ib1.Id, ClientId: cAttachedOutside.Id},
		{InboundId: ib1.Id, ClientId: cBlank.Id},
		{InboundId: ibOther.Id, ClientId: cOtherUser.Id},
	} {
		if err := db.Create(&link).Error; err != nil {
			t.Fatal(err)
		}
	}

	for _, tr := range []xray.ClientTraffic{
		{InboundId: ib1.Id, Email: "owned-only@example.test", Enable: true, Up: 11},
		{InboundId: ib1.Id, Email: cAttachedMulti.Email, Enable: true, Up: 22},
		{InboundId: ibOther.Id, Email: cAttachedOutside.Email, Enable: true, Up: 33},
		{InboundId: ibOther.Id, Email: "", Enable: true, Up: 44},
		{InboundId: ibOther.Id, Email: cOtherUser.Email, Enable: true, Up: 55},
	} {
		if err := db.Create(&tr).Error; err != nil {
			t.Fatal(err)
		}
	}

	for _, userID := range []int{1, 2, 999} {
		snap, err := nodeTrafficSnapshot(db, userID, "", "serving", nodeSnapshotOptions{omitLastOnline: true})
		if err != nil {
			t.Fatalf("user %d snapshot: %v", userID, err)
		}

		// Legacy client_traffics query shape (pre-#7658).
		var legacyClients []runtime.NodeClientTraffic
		owned := db.Table("inbounds").Select("id").Where("user_id = ?", userID)
		legacyAttached := db.Table("clients c").Select("c.email").
			Joins("JOIN client_inbounds ci ON ci.client_id = c.id").
			Joins("JOIN inbounds ib ON ib.id = ci.inbound_id").
			Where("ib.user_id = ? AND c.email <> ?", userID, "")
		if err := db.Model(&xray.ClientTraffic{}).
			Select("id, inbound_id, email, enable, up, down, total, expiry_time, reset, reset_day, reset_weekday, reset_max, reset_count, last_online").
			Where("inbound_id IN (?) OR email IN (?)", owned, legacyAttached).
			Order("id").Find(&legacyClients).Error; err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(snap.Clients, legacyClients) {
			t.Fatalf("user %d clients mismatch:\ngot  %+v\nwant %+v", userID, snap.Clients, legacyClients)
		}

		// Legacy attachments ordering (ci.inbound_id, c.id).
		var legacyAttachments []runtime.NodeSnapshotAttachment
		if err := db.Table("client_inbounds ci").Select("ci.inbound_id, c.email").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds ib ON ib.id = ci.inbound_id").
			Where("ib.user_id = ?", userID).Order("ci.inbound_id, c.id").Scan(&legacyAttachments).Error; err != nil {
			t.Fatal(err)
		}
		if legacyAttachments == nil {
			legacyAttachments = []runtime.NodeSnapshotAttachment{}
		}
		if snap.Structure == nil || !reflect.DeepEqual(snap.Structure.Attachments, legacyAttachments) {
			t.Fatalf("user %d attachments mismatch:\ngot  %+v\nwant %+v", userID, snap.Structure, legacyAttachments)
		}
	}
}
