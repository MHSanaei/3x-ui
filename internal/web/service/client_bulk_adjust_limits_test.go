package service

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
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
		Update("settings", `{"clients":[`).Error; err != nil {
		t.Fatalf("break the second inbound: %v", err)
	}
	res, _, err := (&ClientService{}).BulkAdjust(&InboundService{}, []string{email}, 1, 500, "", nil, "")
	if err != nil {
		t.Fatalf("BulkAdjust: %v", err)
	}
	if res.Adjusted != 1 || len(res.Skipped) != 1 {
		t.Fatalf("BulkAdjust = %+v, want the client adjusted and the second inbound reported", res)
	}
	if reason := res.Skipped[0].Reason; !strings.HasPrefix(reason, "adjusted, but not on every inbound: ") {
		t.Errorf("reason %q, want it to say the client was adjusted", reason)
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

// A client whose window starts while the adjustment runs is the only one the adjustment leaves out.
func TestBulkAdjustLeavesOutOnlyTheClientThatChanged(t *testing.T) {
	setupBulkDB(t)
	const email, starting = "two@adjust", "starting@adjust"
	client, inbounds := seedLimitedClient(t, email, 40040, 2)
	svc, inboundSvc := &ClientService{}, &InboundService{}
	delayed := model.Client{
		Email: starting, ID: "22222222-2222-2222-2222-222222222222", SubID: "starting", Enable: true,
		TotalGB: 1000, ExpiryTime: -reenableDay,
	}
	both := []model.Client{client, delayed}
	db := database.GetDB()
	if err := db.Model(inbounds[0]).Update("settings", clientsSettings(t, both)).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncInbound(nil, inbounds[0].Id, both); err != nil {
		t.Fatal(err)
	}
	mkTraffic(t, inbounds[0].Id, starting, 0, 0, 1000, -reenableDay, true)

	const callback = "test:first_use_between_plan_and_write"
	used := false
	if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if used || tx.Statement.Table != (model.ClientInbound{}).TableName() {
			return
		}
		used = true
		if _, _, err := inboundSvc.AddTraffic(nil, []*xray.ClientTraffic{{Email: starting, Up: 1, Down: 1}}); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })

	res, _, err := svc.BulkAdjust(inboundSvc, []string{email, starting}, 1, 500, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []BulkAdjustReport{{Email: starting, Reason: errAdjustClientChanged.Error()}}
	if res.Adjusted != 1 || !slices.Equal(res.Skipped, want) {
		t.Errorf("BulkAdjust = %+v, want only %s left out", res, starting)
	}
	assertStoredLimits(t, email, client.ExpiryTime+reenableDay, 1500)
	for _, inbound := range inbounds {
		if got := inboundClientByEmail(t, inbound.Id, email); got.TotalGB != 1500 || got.ExpiryTime != client.ExpiryTime+reenableDay {
			t.Errorf("inbound %d holds total %d expiry %d, want the adjusted ones", inbound.Id, got.TotalGB, got.ExpiryTime)
		}
	}
	if rec := lookupClientRecord(t, starting); rec.TotalGB != 1000 {
		t.Errorf("the client that changed has total %d, want its 1000", rec.TotalGB)
	}
}

// A later edit replaces limits this adjustment already stored: naming the client as skipped too
// would have the admin adjust it twice.
func TestBulkAdjustDoesNotReportAnAdjustedClientAsSkipped(t *testing.T) {
	setupBulkDB(t)
	const email = "edited@adjust"
	_, inbounds := seedLimitedClient(t, email, 40050, 2)
	db := database.GetDB()
	second := lockInbound(inbounds[1].Id)
	release := sync.OnceFunc(second.Unlock)
	t.Cleanup(release)

	type outcome struct {
		res BulkAdjustResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, _, err := (&ClientService{}).BulkAdjust(&InboundService{}, []string{email}, 0, 500, "", nil, "")
		done <- outcome{res, err}
	}()
	for deadline := time.Now().Add(10 * time.Second); lookupClientRecord(t, email).TotalGB != 1500; {
		if time.Now().After(deadline) {
			t.Fatal("the first inbound was never adjusted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("total_gb", 9000).Error; err != nil {
		t.Fatal(err)
	}
	release()

	got := <-done
	if got.err != nil || got.res.Adjusted != 1 || len(got.res.Skipped) != 0 {
		t.Errorf("BulkAdjust = %+v, %v, want the client adjusted and nothing skipped", got.res, got.err)
	}
	if rec := lookupClientRecord(t, email); rec.TotalGB != 9000 {
		t.Errorf("record total %d, want the later edit's 9000", rec.TotalGB)
	}
}
