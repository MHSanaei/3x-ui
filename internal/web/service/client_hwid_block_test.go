package service

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestClientHwidBanIndependentOfLimit(t *testing.T) {
	for _, limit := range []int{0, 1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			initClientHwidTestDB(t)
			rec := seedHwidClient(t, limit)
			svc := &ClientService{}
			const hwid = "device-banned"
			if r, err := svc.EnforceHwidForSubID(rec.SubID, HwidRequest{Hwid: hwid}); err != nil || !r.Allowed {
				t.Fatalf("register: %+v, %v", r, err)
			}
			list, err := svc.ListClientHwids(rec.Email)
			if err != nil || len(list) != 1 {
				t.Fatalf("list: %+v, %v", list, err)
			}
			id := list[0].Id
			if err := svc.SetClientHwidBlocked(rec.Email, id, true); err != nil {
				t.Fatal(err)
			}
			assertBanned := func() {
				t.Helper()
				r, err := svc.EnforceHwidForSubID(rec.SubID, HwidRequest{Hwid: " " + hwid + " "})
				if err != nil || r.Allowed || !r.Blocked || r.MaxDevicesReached || r.NotSupported {
					t.Fatalf("banned device: %+v, %v", r, err)
				}
			}
			assertBanned()
			// A ban must survive both automatic trimming and manual list clearing.
			for _, newLimit := range []int{2, 1, 0} {
				if err := svc.setClientLimitHwidByEmail(rec.Email, newLimit); err != nil {
					t.Fatal(err)
				}
				assertBanned()
			}
			if err := svc.DeleteClientHwid(rec.Email, id); err == nil {
				t.Fatal("deleting a banned row must require unblocking first")
			}
			if err := svc.ClearClientHwids(rec.Email); err != nil {
				t.Fatal(err)
			}
			assertBanned()
			list, err = svc.ListClientHwids(rec.Email)
			if err != nil || len(list) != 1 || !list[0].Blocked {
				t.Fatalf("ban missing from panel: %+v, %v", list, err)
			}
			if err := svc.SetClientHwidBlocked(rec.Email, id, false); err != nil {
				t.Fatal(err)
			}
			if r, err := svc.EnforceHwidForSubID(rec.SubID, HwidRequest{Hwid: hwid}); err != nil || !r.Allowed || r.Blocked {
				t.Fatalf("unblocked: %+v, %v", r, err)
			}
		})
	}
}

func TestClientHwidBanScopeAndSlots(t *testing.T) {
	initClientHwidTestDB(t)
	rec := seedHwidClient(t, 1)
	svc := &ClientService{}
	if _, err := svc.EnforceHwidForSubID(rec.SubID, HwidRequest{Hwid: "shared-device"}); err != nil {
		t.Fatal(err)
	}
	list, err := svc.ListClientHwids(rec.Email)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %+v, %v", list, err)
	}
	other := &model.ClientRecord{Email: "other-ban@example.com", SubID: "other-ban-sub", Enable: true}
	if err := database.GetDB().Create(other).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.SetClientHwidBlocked(other.Email, list[0].Id, true); err == nil {
		t.Fatal("must not ban a foreign subscription's device")
	}
	if err := svc.SetClientHwidBlocked(rec.Email, list[0].Id, true); err != nil {
		t.Fatal(err)
	}
	status, found, err := svc.HwidSlotStatusForSubID(rec.SubID)
	if err != nil || !found || status.Registered != 0 || status.Remaining != 1 || status.Full {
		t.Fatalf("ban must free a slot: %+v, %v", status, err)
	}
	if r, err := svc.EnforceHwidForSubID(rec.SubID, HwidRequest{Hwid: "another-device"}); err != nil || !r.Allowed {
		t.Fatalf("another device should take freed slot: %+v, %v", r, err)
	}
	if r, err := svc.EnforceHwidForSubID(other.SubID, HwidRequest{Hwid: "shared-device"}); err != nil || !r.Allowed {
		t.Fatalf("same HWID in other subscription: %+v, %v", r, err)
	}
	if err := svc.SetClientHwidBlocked(other.Email, list[0].Id, false); err == nil {
		t.Fatal("must not unblock a foreign subscription's device")
	}
}

// A ban frees its slot, so lifting it while another device holds that slot would
// leave two devices registered under a limit of one.
func TestClientHwidUnblockRefusedWhileSlotsAreFull(t *testing.T) {
	initClientHwidTestDB(t)
	rec := seedHwidClient(t, 1)
	svc := &ClientService{}
	register := func(hwid string) HwidGateResult {
		t.Helper()
		r, err := svc.EnforceHwidForSubID(rec.SubID, HwidRequest{Hwid: hwid})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := register("device-first"); !r.Allowed {
		t.Fatalf("first device: %+v", r)
	}
	list, err := svc.ListClientHwids(rec.Email)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %+v, %v", list, err)
	}
	first := list[0].Id
	if err := svc.SetClientHwidBlocked(rec.Email, first, true); err != nil {
		t.Fatal(err)
	}
	if r := register("device-second"); !r.Allowed {
		t.Fatalf("second device takes the freed slot: %+v", r)
	}

	err = svc.SetClientHwidBlocked(rec.Email, first, false)
	if err == nil || err.Error() != errHwidUnblockNoFreeSlot.Error() {
		t.Fatalf("unblock with the slot taken: err = %v, want %v", err, errHwidUnblockNoFreeSlot)
	}
	if r := register("device-first"); r.Allowed || !r.Blocked {
		t.Fatalf("refused unblock must leave the ban in place: %+v", r)
	}

	list, err = svc.ListClientHwids(rec.Email)
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range list {
		if device.Id != first {
			if err := svc.DeleteClientHwid(rec.Email, device.Id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := svc.SetClientHwidBlocked(rec.Email, first, false); err != nil {
		t.Fatalf("unblock with a free slot: %v", err)
	}
	if r := register("device-first"); !r.Allowed || r.Registered != 1 {
		t.Fatalf("unblocked device: %+v", r)
	}
}

// Single final delete must preserve shared-subscription HWIDs (allowed and banned)
// while any normalized owner survives, and clean them once the final owner is deleted (#7660).
func TestClientDelete_SharedSubIDPreservesSurvivingHWIDs(t *testing.T) {
	const subID = "shared-sub-7660"
	modes := []struct {
		name           string
		survivorSubID  string
		exactKeyLimit1 bool
	}{
		{"exact_subId", subID, true},
		{"whitespace_legacy_subId", "  " + subID + " \t", false},
	}
	for _, keepTraffic := range []bool{false, true} {
		for _, mode := range modes {
			t.Run(fmt.Sprintf("keepTraffic=%t/%s", keepTraffic, mode.name), func(t *testing.T) {
				initClientHwidTestDB(t)
				db := database.GetDB()
				svc := &ClientService{}
				inboundSvc := &InboundService{}

				ownerA := &model.ClientRecord{
					Email:     "owner-a@shared",
					SubID:     subID,
					UUID:      "11111111-2222-4333-8444-555555555601",
					Enable:    true,
					LimitHwid: 2,
				}
				ownerB := &model.ClientRecord{
					Email:     "owner-b@shared",
					SubID:     mode.survivorSubID,
					UUID:      "11111111-2222-4333-8444-555555555602",
					Enable:    true,
					LimitHwid: 1,
				}
				if err := db.Create(ownerA).Error; err != nil {
					t.Fatalf("seed ownerA: %v", err)
				}
				if err := db.Create(ownerB).Error; err != nil {
					t.Fatalf("seed ownerB: %v", err)
				}
				// ClientRecord.Enable has default:true; persist disabled explicitly via UpdateColumn.
				if err := db.Model(&model.ClientRecord{}).Where("id = ?", ownerB.Id).UpdateColumn("enable", false).Error; err != nil {
					t.Fatalf("disable ownerB: %v", err)
				}
				var reloadedB model.ClientRecord
				if err := db.First(&reloadedB, ownerB.Id).Error; err != nil {
					t.Fatalf("reload ownerB: %v", err)
				}
				if reloadedB.Enable || reloadedB.SubID != mode.survivorSubID {
					t.Fatalf("persisted ownerB = {Enable:%t SubID:%q}, want {false %q}", reloadedB.Enable, reloadedB.SubID, mode.survivorSubID)
				}
				var attachCount int64
				if err := db.Model(&model.ClientInbound{}).Where("client_id = ?", ownerB.Id).Count(&attachCount).Error; err != nil || attachCount != 0 {
					t.Fatalf("ownerB attachments = %d (%v), want 0", attachCount, err)
				}

				if r, err := svc.EnforceHwidForSubID(subID, HwidRequest{Hwid: "dev-allowed"}); err != nil || !r.Allowed {
					t.Fatalf("register allowed: %+v, %v", r, err)
				}
				if r, err := svc.EnforceHwidForSubID(subID, HwidRequest{Hwid: "dev-banned"}); err != nil || !r.Allowed {
					t.Fatalf("register banned: %+v, %v", r, err)
				}
				var initialRows []model.ClientHwid
				if err := db.Where("sub_id = ?", subID).Order("id").Find(&initialRows).Error; err != nil || len(initialRows) != 2 {
					t.Fatalf("initial hwids: %+v, %v", initialRows, err)
				}
				var allowedID, bannedID int
				for _, row := range initialRows {
					if row.HwidHash == hashHwid("dev-banned") {
						bannedID = row.Id
					} else {
						allowedID = row.Id
					}
				}
				if err := svc.SetClientHwidBlocked(ownerA.Email, bannedID, true); err != nil {
					t.Fatalf("block dev-banned: %v", err)
				}

				if _, err := svc.Delete(inboundSvc, ownerA.Id, keepTraffic); err != nil {
					t.Fatalf("Delete(ownerA): %v", err)
				}

				if err := db.First(&reloadedB, ownerB.Id).Error; err != nil || reloadedB.Enable || reloadedB.SubID != mode.survivorSubID {
					t.Fatalf("surviving ownerB after delete = {Enable:%t SubID:%q} (%v), want disabled %q", reloadedB.Enable, reloadedB.SubID, err, mode.survivorSubID)
				}
				var surviving []model.ClientHwid
				if err := db.Where("sub_id = ?", subID).Order("id").Find(&surviving).Error; err != nil {
					t.Fatalf("load surviving hwids: %v", err)
				}
				if len(surviving) != 2 {
					t.Fatalf("surviving hwids after deleting one co-owner = %d, want 2 (%+v)", len(surviving), surviving)
				}
				byID := make(map[int]bool, len(surviving))
				for _, row := range surviving {
					byID[row.Id] = row.Blocked
				}
				if blocked, ok := byID[allowedID]; !ok || blocked {
					t.Fatalf("allowed row %d missing or blocked: %+v", allowedID, byID)
				}
				if blocked, ok := byID[bannedID]; !ok || !blocked {
					t.Fatalf("banned row %d missing or unblocked: %+v", bannedID, byID)
				}
				if r, err := svc.EnforceHwidForSubID(subID, HwidRequest{Hwid: "dev-banned"}); err != nil || r.Allowed || !r.Blocked {
					t.Fatalf("gate for banned device after co-owner delete = %+v, %v", r, err)
				}
				if mode.exactKeyLimit1 {
					if r, err := svc.EnforceHwidForSubID(subID, HwidRequest{Hwid: "dev-allowed"}); err != nil || !r.Allowed || r.Blocked || !r.Active || r.Limit != 1 {
						t.Fatalf("gate for allowed device under survivor limit=1 = %+v, %v", r, err)
					}
					if r, err := svc.EnforceHwidForSubID(subID, HwidRequest{Hwid: "dev-third"}); err != nil || r.Allowed || !r.MaxDevicesReached || r.Limit != 1 {
						t.Fatalf("gate for third device under survivor limit=1 = %+v, %v", r, err)
					}
					var afterThird int64
					if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", subID).Count(&afterThird).Error; err != nil || afterThird != 2 {
						t.Fatalf("hwid count after denied third device = %d (%v), want 2", afterThird, err)
					}
				}

				// Deleting the final normalized owner must remove both original HWID rows.
				if _, err := svc.Delete(inboundSvc, ownerB.Id, keepTraffic); err != nil {
					t.Fatalf("Delete(ownerB): %v", err)
				}
				var remaining int64
				if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", subID).Count(&remaining).Error; err != nil {
					t.Fatalf("count remaining hwids: %v", err)
				}
				if remaining != 0 {
					t.Fatalf("remaining hwids after deleting final owner = %d, want 0", remaining)
				}
			})
		}
	}
}

// Single delete must evaluate the verified record's current SubID at finalization
// and roll back the final transaction if HWID deletion fails (#7660).
func TestClientDelete_SubIDPreFinalizationChangeAndRollback(t *testing.T) {
	t.Run("subID changed before finalization", func(t *testing.T) {
		initClientHwidTestDB(t)
		db := database.GetDB()
		svc := &ClientService{}
		inboundSvc := &InboundService{}

		const (
			oldSharedSub = "sub-old-shared"
			newUniqueSub = "sub-new-unique"
		)
		const email = "moving-sub@example.com"
		ib := &model.Inbound{
			UserId:   1,
			Tag:      "hwid-sub-change",
			Enable:   true,
			Port:     45201,
			Protocol: model.VLESS,
			Settings: fmt.Sprintf(`{"clients": [{"id": "11111111-2222-4333-8444-555555555701", "email": %q, "subId": %q, "enable": true}]}`, email, oldSharedSub),
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatalf("seed inbound: %v", err)
		}
		target := &model.ClientRecord{
			Email: email, SubID: oldSharedSub, UUID: "11111111-2222-4333-8444-555555555701", Enable: true,
		}
		survivor := &model.ClientRecord{
			Email: "stay-old@example.com", SubID: oldSharedSub, UUID: "11111111-2222-4333-8444-555555555702", Enable: true,
		}
		if err := db.Create(target).Error; err != nil {
			t.Fatalf("seed target: %v", err)
		}
		if err := db.Create(survivor).Error; err != nil {
			t.Fatalf("seed survivor: %v", err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: target.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatalf("link target: %v", err)
		}
		for _, row := range []*model.ClientHwid{
			{SubID: oldSharedSub, HwidHash: hashHwid("dev-old-shared")},
			{SubID: newUniqueSub, HwidHash: hashHwid("dev-new-unique")},
		} {
			if err := db.Create(row).Error; err != nil {
				t.Fatalf("seed hwid %s: %v", row.SubID, err)
			}
		}

		// Mutate clients.sub_id during inbound fan-out before deleteClient's final transaction runs.
		const cbName = "test:mutate_subid_before_final_delete"
		var mutated atomic.Bool
		if err := db.Callback().Update().After("gorm:update").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "inbounds" || !mutated.CompareAndSwap(false, true) {
				return
			}
			_ = tx.AddError(tx.Session(&gorm.Session{NewDB: true}).
				Model(&model.ClientRecord{}).Where("id = ?", target.Id).Update("sub_id", " "+newUniqueSub+" ").Error)
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

		if _, err := svc.Delete(inboundSvc, target.Id, false); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if !mutated.Load() {
			t.Fatal("pre-finalization sub_id mutation callback did not fire")
		}
		var oldCount, newCount int64
		if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", oldSharedSub).Count(&oldCount).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", newUniqueSub).Count(&newCount).Error; err != nil {
			t.Fatal(err)
		}
		if oldCount != 1 {
			t.Fatalf("oldSharedSub hwid count = %d, want 1 (still owned by survivor)", oldCount)
		}
		if newCount != 0 {
			t.Fatalf("newUniqueSub hwid count = %d, want 0 (current SubID at finalization was unowned)", newCount)
		}
	})

	t.Run("hwid delete error after parent delete rolls back final tx", func(t *testing.T) {
		initClientHwidTestDB(t)
		db := database.GetDB()
		svc := &ClientService{}
		inboundSvc := &InboundService{}

		rec := &model.ClientRecord{
			Email: "rollback-hwid@example.com", SubID: "sub-rollback-hwid",
			UUID: "11111111-2222-4333-8444-555555555703", Enable: true,
		}
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientHwid{SubID: rec.SubID, HwidHash: hashHwid("dev-rb")}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&xray.ClientTraffic{InboundId: 1, Email: rec.Email, Enable: true, Up: 42}).Error; err != nil {
			t.Fatal(err)
		}

		const cbName = "test:fail_hwid_delete_after_parent"
		var sawParentDeleted atomic.Bool
		if err := db.Callback().Delete().Before("gorm:delete").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "client_hwids" {
				return
			}
			var parentCount int64
			if err := tx.Session(&gorm.Session{NewDB: true}).Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Count(&parentCount).Error; err != nil {
				_ = tx.AddError(err)
				return
			}
			if parentCount == 0 {
				sawParentDeleted.Store(true)
			}
			_ = tx.AddError(errors.New("injected hwid delete failure"))
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Delete().Remove(cbName) })

		if _, err := svc.Delete(inboundSvc, rec.Id, false); err == nil {
			t.Fatal("expected injected HWID delete failure")
		}
		_ = db.Callback().Delete().Remove(cbName)
		if !sawParentDeleted.Load() {
			t.Fatal("HWID cleanup ran before parent ClientRecord was deleted in the same transaction")
		}

		var recCount, hwidCount, trafficCount int64
		if err := db.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Count(&recCount).Error; err != nil || recCount != 1 {
			t.Fatalf("client record count after rollback = %d (%v), want 1", recCount, err)
		}
		if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", rec.SubID).Count(&hwidCount).Error; err != nil || hwidCount != 1 {
			t.Fatalf("hwid count after rollback = %d (%v), want 1", hwidCount, err)
		}
		if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", rec.Email).Count(&trafficCount).Error; err != nil || trafficCount != 1 {
			t.Fatalf("traffic count after rollback = %d (%v), want 1", trafficCount, err)
		}
	})
}
