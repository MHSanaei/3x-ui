package service

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// seedLimitedClient puts one client with a quota and an expiry on n VLESS inbounds.
func seedLimitedClient(t *testing.T, email string, port, n int) (model.Client, []*model.Inbound) {
	t.Helper()
	client := model.Client{
		Email: email, ID: "11111111-1111-1111-1111-111111111111", SubID: "sub-" + email, Enable: true,
		ExpiryTime: time.Now().Add(5 * 24 * time.Hour).UnixMilli(), TotalGB: 1000,
	}
	inbounds := make([]*model.Inbound, 0, n)
	for i := range n {
		ib := mkInbound(t, port+i, model.VLESS, clientsSettings(t, []model.Client{client}))
		if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{client}); err != nil {
			t.Fatalf("seed linkage: %v", err)
		}
		inbounds = append(inbounds, ib)
	}
	inboundID := 0
	if n > 0 {
		inboundID = inbounds[0].Id
	} else if err := database.GetDB().Create(client.ToRecord()).Error; err != nil {
		t.Fatalf("seed unattached client: %v", err)
	}
	mkTraffic(t, inboundID, email, 0, 0, client.TotalGB, client.ExpiryTime, true)
	return client, inbounds
}

func assertStoredLimits(t *testing.T, email string, wantExpiry, wantTotal int64) {
	t.Helper()
	if rec := lookupClientRecord(t, email); rec.ExpiryTime != wantExpiry || rec.TotalGB != wantTotal {
		t.Errorf("client record: expiry %d total %d, want %d and %d", rec.ExpiryTime, rec.TotalGB, wantExpiry, wantTotal)
	}
	if row := trafficOf(t, email); row.ExpiryTime != wantExpiry || row.Total != wantTotal {
		t.Errorf("client traffic: expiry %d total %d, want %d and %d", row.ExpiryTime, row.Total, wantExpiry, wantTotal)
	}
}

func TestBulkAdjustReachesUnattachedClient(t *testing.T) {
	const email = "alone@adjust"
	const adTag = "0123456789abcdef0123456789abcdef"
	t.Run("limits", func(t *testing.T) {
		setupBulkDB(t)
		client, _ := seedLimitedClient(t, email, 0, 0)
		res, _, err := (&ClientService{}).BulkAdjust(&InboundService{}, []string{email}, 1, 500, "", nil, "")
		if err != nil || res.Adjusted != 1 || len(res.Skipped) != 0 {
			t.Fatalf("BulkAdjust = %+v, %v, want 1 adjusted", res, err)
		}
		assertStoredLimits(t, email, client.ExpiryTime+reenableDay, 1500)
	})
	t.Run("flow and ad tag", func(t *testing.T) {
		setupBulkDB(t)
		seedLimitedClient(t, email, 0, 0)
		res, _, err := (&ClientService{}).BulkAdjust(&InboundService{}, []string{email}, 0, 0, "xtls-rprx-vision", nil, adTag)
		if err != nil || res.Adjusted != 1 || len(res.Skipped) != 0 {
			t.Fatalf("BulkAdjust = %+v, %v, want 1 adjusted", res, err)
		}
		if rec := lookupClientRecord(t, email); rec.Flow != "xtls-rprx-vision" || rec.AdTag != adTag {
			t.Fatalf("record flow %q adTag %q, want the requested ones", rec.Flow, rec.AdTag)
		}
	})
}

// The traffic rows are what the quota and expiry are enforced by, so they move with the first
// inbound that commits. They used to stay behind when another inbound failed.
func TestBulkAdjustKeepsLimitsTogetherWhenOneInboundFails(t *testing.T) {
	setupBulkDB(t)
	const email = "two@adjust"
	client, inbounds := seedLimitedClient(t, email, 40020, 2)
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", inbounds[1].Id).
		Update("settings", `{"clients":[]}`).Error; err != nil {
		t.Fatalf("drop the client from the second inbound: %v", err)
	}
	res, _, err := (&ClientService{}).BulkAdjust(&InboundService{}, []string{email}, 1, 500, "", nil, "")
	if err != nil {
		t.Fatalf("BulkAdjust: %v", err)
	}
	if res.Adjusted != 1 || len(res.Skipped) != 1 {
		t.Fatalf("BulkAdjust = %+v, want the client adjusted and the second inbound reported", res)
	}
	assertStoredLimits(t, email, client.ExpiryTime+reenableDay, 1500)
}

// Two adjustments planned from the same limits must not both report success and add up to one.
func TestBulkAdjustNeverLosesAConcurrentAdjust(t *testing.T) {
	for name, inboundCount := range map[string]int{"unattached": 0, "attached": 1} {
		t.Run(name, func(t *testing.T) {
			setupBulkDB(t)
			const email = "raced@adjust"
			client, _ := seedLimitedClient(t, email, 40030, inboundCount)
			svc, inboundSvc := &ClientService{}, &InboundService{}
			adjust := func() int {
				res, _, err := svc.BulkAdjust(inboundSvc, []string{email}, 1, 500, "", nil, "")
				if err != nil {
					t.Errorf("BulkAdjust: %v", err)
				}
				return res.Adjusted
			}

			const callback = "test:adjust_between_plan_and_write"
			raced, nested := false, 0
			db := database.GetDB()
			if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
				if !raced && tx.Statement.Table == (model.ClientInbound{}).TableName() {
					raced = true
					nested = adjust()
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })

			outer := adjust()
			if nested != 1 {
				t.Fatalf("the adjust in between changed %d clients, want 1", nested)
			}
			done := int64(outer + nested)
			assertStoredLimits(t, email, client.ExpiryTime+done*reenableDay, 1000+done*500)
		})
	}
}
