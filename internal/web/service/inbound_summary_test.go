package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestInboundSummaryBackfillsSharedTrafficAndUsesFreshOverlay(t *testing.T) {
	initInboundFeaturesTestDB(t)
	db := database.GetDB()
	client := model.Client{Email: "shared", ID: "f261ce67-1820-45ac-a4d0-022d283a2db7", Enable: true}
	settings := fmt.Sprintf(`{"clients":[{"email":%q,"enable":true}]}`, client.Email)
	inbounds := []model.Inbound{
		{UserId: 1, Enable: true, Tag: "home", Protocol: model.VLESS, Settings: settings},
		{UserId: 1, Enable: true, Tag: "sibling", Protocol: model.VLESS, Settings: settings},
		{UserId: 1, Enable: false, Tag: "disabled", Protocol: model.VLESS, Settings: settings},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	for _, ib := range inbounds {
		if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{client}); err != nil {
			t.Fatal(err)
		}
	}
	traffic := xray.ClientTraffic{InboundId: inbounds[0].Id, Email: client.Email, Total: 100, Up: 1, Down: 1}
	if err := db.Create(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	now := db.NowFunc()
	globals := []model.ClientGlobalTraffic{
		{MasterGuid: "a", Email: client.Email, Up: 59, Down: 1, UpdatedAt: now.UnixMilli()},
		{MasterGuid: "b", Email: client.Email, Up: 1, Down: 41, UpdatedAt: now.UnixMilli()},
		{MasterGuid: "stale", Email: client.Email, Up: 1000, Down: 1000, UpdatedAt: now.Add(-24 * time.Hour).UnixMilli()},
	}
	if err := db.Create(&globals).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	rows, err := svc.GetInboundSummaries(t.Context(), 1)
	if err != nil || len(rows) != 3 {
		t.Fatalf("got %v, %v; want three rows", rows, err)
	}
	for _, row := range rows {
		want := inboundsummary.Counts{Total: 1, Depleted: 1}
		if !row.Enable {
			want = inboundsummary.Counts{Total: 1, Disabled: 1}
		}
		if row.Counts != want {
			t.Errorf("%s: got %+v want %+v", row.Tag, row.Counts, want)
		}
	}
	if err := db.Delete(&globals[1]).Error; err != nil {
		t.Fatal(err)
	}
	rows, err = svc.GetInboundSummaries(t.Context(), 1)
	if err != nil || len(rows) != 3 {
		t.Fatalf("stale overlay affected sibling: %v, %v", rows, err)
	}
	for _, row := range rows {
		if row.Enable && row.Counts.Active != 1 {
			t.Errorf("stale overlay still depleted %s: %+v", row.Tag, row.Counts)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.GetInboundSummaries(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled summary returned %v, want canceled", err)
	}
}

func TestInboundSummaryDistinguishesUnknownOnlineFromZero(t *testing.T) {
	ib := &model.Inbound{Tag: "used", Enable: true}
	for _, tc := range []struct {
		name                    string
		tags                    []string
		observed, emails, known bool
		attribution             string
	}{
		{name: "no sample", attribution: "unavailable"},
		{name: "measured idle", observed: true, emails: true, tags: []string{}, known: true, attribution: "inbound"},
		{name: "partial other inbound", observed: true, emails: true, tags: []string{xray.PartialInboundActivityTag, "other"}, attribution: "unavailable"},
		{name: "partial covered", observed: true, emails: true, tags: []string{xray.PartialInboundActivityTag, "used"}, known: true, attribution: "inbound"},
		{name: "legacy", observed: true, emails: true, known: true, attribution: "node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			known, attribution := inboundSummaryOnline(ib, tc.observed, tc.tags, tc.emails)
			if known != tc.known || attribution != tc.attribution {
				t.Fatalf("got %v, %q; want %v, %q", known, attribution, tc.known, tc.attribution)
			}
		})
	}
}
