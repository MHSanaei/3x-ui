package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inbounddetails"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func initInboundSummaryTestDB(t *testing.T) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("inbound_summary")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	initInboundFeaturesTestDB(t)
}

func TestInboundSummaryBackfillsSharedTrafficAndUsesFreshOverlay(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	client := model.Client{Email: "shared", ID: "f261ce67-1820-45ac-a4d0-022d283a2db7", Enable: true}
	settings := `{"clients":[{"email":"ShArEd","enable":true,"comment":"یادداشت"}]}`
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
	query, err := inbounddetails.Parse("depleted", "1", "50", "")
	if err != nil {
		t.Fatal(err)
	}
	badge, err := svc.GetInboundBadgeClients(t.Context(), 1, inbounds[1].Id, query)
	if err != nil || badge.Total != 1 || len(badge.Items) != 1 || badge.Items[0].Email != "ShArEd" {
		t.Fatalf("shared badge did not match the summary: %+v, %v", badge, err)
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

func TestInboundBadgeClientsFoldMemberAndStoredTraffic(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	now := db.NowFunc().UnixMilli()
	inbound := model.Inbound{
		UserId: 1, Tag: "folded-badge", Enable: true, Protocol: model.VLESS,
		Settings: `{"clients":[{"email":"kelvin","enable":true},{"email":"\u0130nbound","enable":true}]}`,
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	traffic := []xray.ClientTraffic{
		{InboundId: inbound.Id, Email: "Kelvin", Total: 10, Up: 10},
		{InboundId: inbound.Id, Email: "inbound", ExpiryTime: now - 1},
	}
	if err := db.Create(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	q, err := inbounddetails.Parse("depleted", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.GetInboundBadgeClients(t.Context(), 1, inbound.Id, q)
	if err != nil || page.Total != 2 || len(page.Items) != 2 ||
		page.Items[0].Email != "kelvin" || page.Items[1].Email != "İnbound" {
		t.Fatalf("badge did not preserve folded identities and original order: %+v, %v", page, err)
	}
	if err := db.Model(&inbound).Update("settings", `{"clients":[{"email":"kelvin","enable":true}]}`).Error; err != nil {
		t.Fatal(err)
	}
	page, err = svc.GetInboundBadgeClients(t.Context(), 1, inbound.Id, q)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Email != "kelvin" {
		t.Fatalf("stored Unicode traffic identity did not match an ASCII member: %+v, %v", page, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.GetInboundBadgeClients(ctx, 1, inbound.Id, q); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled badge request returned %v", err)
	}
}

func TestInboundBadgeClientsMatchSummaryForCaseVariants(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	originalClock := db.NowFunc
	now := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	db.NowFunc = func() time.Time { return now }
	t.Cleanup(func() { db.NowFunc = originalClock })

	const settings = `{"clients":[{"email":"aLiCe","enable":true}]}`
	inbounds := []model.Inbound{
		{UserId: 1, Port: 10001, Enable: true, Tag: "upper", Protocol: model.VLESS, Settings: settings},
		{UserId: 1, Port: 10002, Enable: true, Tag: "lower", Protocol: model.VLESS, Settings: settings},
		{UserId: 1, Port: 10003, Enable: true, Tag: "shared", Protocol: model.VLESS, Settings: settings},
		{
			UserId: 1, Port: 10004, Enable: true, Tag: "unicode-fallback", Protocol: model.VLESS,
			Settings: `{"clients":[{"email":"aLiCe","enable":true},{"email":"کاربر","enable":true}]}`,
		},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	clients := []model.ClientRecord{{Email: "Alice"}, {Email: "alice"}}
	if err := db.Create(&clients).Error; err != nil {
		t.Fatal(err)
	}
	links := []model.ClientInbound{
		{InboundId: inbounds[0].Id, ClientId: clients[1].Id},
		{InboundId: inbounds[1].Id, ClientId: clients[0].Id},
		{InboundId: inbounds[2].Id, ClientId: clients[1].Id},
		{InboundId: inbounds[2].Id, ClientId: clients[0].Id},
		{InboundId: inbounds[3].Id, ClientId: clients[1].Id},
		{InboundId: inbounds[3].Id, ClientId: clients[0].Id},
	}
	if err := db.Create(&links).Error; err != nil {
		t.Fatal(err)
	}
	counters := []xray.ClientTraffic{
		{InboundId: inbounds[0].Id, Email: "Alice", Total: 100},
		{InboundId: inbounds[1].Id, Email: "ALICE", Total: 100, Up: 100},
		{InboundId: inbounds[1].Id, Email: "alice", Total: 100, Up: 10},
	}
	if err := db.Create(&counters).Error; err != nil {
		t.Fatal(err)
	}
	globals := []model.ClientGlobalTraffic{
		{MasterGuid: "fresh-up", Email: "Alice", Up: 60, UpdatedAt: now.UnixMilli()},
		{MasterGuid: "fresh-down", Email: "Alice", Down: 40, UpdatedAt: now.UnixMilli()},
		{MasterGuid: "stale-lower", Email: "alice", Up: 1000, UpdatedAt: globalTrafficFreshSince(now) - 1},
	}
	if err := db.Create(&globals).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	counts, err := svc.GetInboundSummaries(t.Context(), 1)
	if err != nil || len(counts) != len(inbounds) {
		t.Fatalf("summary rows: %+v, %v", counts, err)
	}
	for _, row := range counts {
		total, depleted := 1, 0
		if row.Tag == "upper" {
			depleted = 1
		}
		if row.Tag == "unicode-fallback" {
			total = 2
		}
		if row.Counts.Total != total || row.Counts.Depleted != depleted || row.Counts.Active != total-depleted {
			t.Errorf("%s: summary counts = %+v, want %d total and %d depleted", row.Tag, row.Counts, total, depleted)
		}
		for _, check := range []struct {
			category inbounddetails.Category
			count    int
		}{{inbounddetails.Active, total - depleted}, {inbounddetails.Depleted, depleted}} {
			page, err := svc.GetInboundBadgeClients(t.Context(), 1, row.ID, inbounddetails.Query{Category: check.category, Page: 1, PageSize: 50})
			if err != nil || !page.Available || page.Total != check.count || len(page.Items) != check.count || page.ObservedAt != now.UnixMilli() {
				t.Errorf("%s/%s badge = %+v, %v, want %d matches", row.Tag, check.category, page, err, check.count)
			}
		}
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

func TestInboundSummaryUsesEffectiveHostingGUID(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	proc := useOnlineTestProcess(t)
	const nodeID = 5
	legacy := model.Inbound{
		UserId: 1, Tag: "legacy", Enable: true, Protocol: model.VLESS, NodeID: new(nodeID),
		Settings: `{"clients":[{"email":"client","enable":true}]}`,
	}
	chained := legacy
	chained.Tag, chained.OriginNodeGuid = "chained", "leaf"
	inbounds := []model.Inbound{legacy, chained}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	for _, ib := range inbounds {
		if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{{Email: "client", Enable: true}}); err != nil {
			t.Fatal(err)
		}
	}
	guid := synthNodeGuid(nodeID)
	svc := &InboundService{}
	for _, tc := range []struct {
		name        string
		legacyTags  []string
		age         time.Duration
		want        *int
		attribution string
	}{
		{name: "legacy", want: new(1), attribution: "node"},
		{name: "measured zero", legacyTags: []string{}, want: new(0), attribution: "inbound"},
		{name: "partial", legacyTags: []string{"other", xray.PartialInboundActivityTag}, attribution: "unavailable"},
		{name: "stale", legacyTags: []string{"legacy"}, age: time.Hour, attribution: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Add(-tc.age)
			tree := map[string][]string{guid: {"client", "client"}, "leaf": {"client", "CLIENT", "unrelated"}}
			tags := map[string][]string{guid: tc.legacyTags, "leaf": {"chained"}}
			proc.BeginNodeOnlinePoll(nodeID).Publish(proc, tree, tags, guid, 1, now, "")
			rows, err := svc.GetInboundSummaries(t.Context(), 1)
			if err != nil || len(rows) != 2 {
				t.Fatalf("summary = %+v, %v", rows, err)
			}
			for _, row := range rows {
				want, attribution := tc.want, tc.attribution
				if row.Tag == "chained" && tc.age == 0 {
					want, attribution = new(1), "inbound"
				}
				if row.OnlineAttribution != attribution || (row.Online == nil) != (want == nil) ||
					(want != nil && *row.Online != *want) {
					t.Errorf("%s: online=%v attribution=%q, want %v %q", row.Tag, row.Online, row.OnlineAttribution, want, attribution)
				}
			}
		})
	}
}

func TestInboundSummaryReadOnlyAndCancellable(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	if err := db.Where("key = ?", "panelGuid").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{UserId: 1, Tag: "local", Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	process := useOnlineTestProcess(t)
	process.RecordXrayOnlineSample(nil, nil, time.Now().UnixMilli(), onlineGracePeriodMs)
	svc := &InboundService{}
	rows, err := svc.GetInboundSummaries(t.Context(), 1)
	if err != nil || len(rows) != 1 || rows[0].Online == nil || *rows[0].Online != 0 {
		t.Fatalf("cold summary = %+v, %v", rows, err)
	}
	var persisted int64
	if err := db.Model(&model.Setting{}).Where("key = ?", "panelGuid").Count(&persisted).Error; err != nil || persisted != 0 {
		t.Fatalf("cold GET persisted GUID: count=%d error=%v", persisted, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var observed context.Context
	if err := db.Callback().Query().Before("gorm:query").Register("test:cancel_summary_settings", func(tx *gorm.DB) {
		if tx.Statement.Table == "settings" {
			observed = tx.Statement.Context
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if rows, err := svc.GetInboundSummaries(ctx, 1); observed != ctx || rows != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-flight cancellation: propagated=%v rows=%v error=%v", observed == ctx, rows, err)
	}
}

func TestInboundSummaryRejectsIncompleteGlobalOverlay(t *testing.T) {
	for _, stage := range []string{"freshness probe", "second batch"} {
		t.Run(stage, func(t *testing.T) {
			initInboundSummaryTestDB(t)
			db := database.GetDB()
			clients := make([]inboundsummary.Membership, sqlInChunk+1)
			traffic := make([]xray.ClientTraffic, len(clients))
			for i := range clients {
				email := fmt.Sprintf("overlay-%04d@example.test", i)
				clients[i] = inboundsummary.Membership{Email: email, Enabled: true}
				traffic[i] = xray.ClientTraffic{Email: email, Up: 1, Total: 2}
			}
			settings, err := json.Marshal(map[string]any{"clients": clients})
			if err != nil {
				t.Fatal(err)
			}
			ib := model.Inbound{UserId: 1, Tag: "overlay", Protocol: model.VLESS, Enable: true, Settings: string(settings)}
			if err := db.Create(&ib).Error; err != nil {
				t.Fatal(err)
			}
			for i := range traffic {
				traffic[i].InboundId = ib.Id
			}
			if err := db.CreateInBatches(&traffic, 100).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.ClientGlobalTraffic{MasterGuid: "master", Email: clients[0].Email, Up: 2, UpdatedAt: time.Now().UnixMilli()}).Error; err != nil {
				t.Fatal(err)
			}
			injected := errors.New("injected global traffic read error")
			batches := 0
			if stage == "freshness probe" {
				if err := db.Callback().Row().Before("gorm:row").Register("test:fail_overlay_probe", func(tx *gorm.DB) {
					if strings.Contains(tx.Statement.SQL.String(), "client_global_traffics") {
						_ = tx.AddError(injected)
					}
				}); err != nil {
					t.Fatal(err)
				}
			} else if err := db.Callback().Query().Before("gorm:query").Register("test:fail_overlay_batch", func(tx *gorm.DB) {
				if tx.Statement.Table == "client_global_traffics" {
					batches++
					if batches == 2 {
						_ = tx.AddError(injected)
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			if rows, err := (&InboundService{}).GetInboundSummaries(t.Context(), 1); rows != nil || !errors.Is(err, injected) {
				t.Fatalf("partial summary = %d rows, %v; want injected failure at %s", len(rows), err, stage)
			}
		})
	}
}

func TestInboundSummaryMatchesLegacyProjection(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	inbounds := []model.Inbound{
		{
			UserId: 1, Tag: "shadowsocks", Protocol: model.Shadowsocks, Enable: true,
			Settings:       `{"clients":[null,42,{"email":"full","enable":true},{"email":"stays","enable":"true"},{"email":"off","enable":-0},{}]}`,
			StreamSettings: `{"security":"tls"}`,
		},
		{UserId: 1, Tag: "tunnel", Protocol: model.Tunnel, Settings: `{"allowedNetwork":"tcp,udp"}`},
		{UserId: 1, Tag: "mixed", Protocol: model.Mixed, Settings: `{"udp":true}`},
		{UserId: 1, Tag: "malformed", Protocol: model.VLESS, Enable: true, Settings: `{broken`},
		{UserId: 1, Tag: "null-only", Protocol: model.VLESS, Enable: true, Settings: `{"clients":[null]}`},
		{
			UserId: 1, Tag: "null-with-objects", Protocol: model.VLESS, Enable: true,
			Settings: `{"clients":[null,{"email":"active","enable":true},{},null]}`,
		},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbounds[0].Id, Email: "FULL", Up: 1, Down: 1, Total: 2}).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	legacy, err := svc.GetInboundsSlim(1)
	if err != nil || len(legacy) != len(inbounds) {
		t.Fatalf("legacy = %v, %v", legacy, err)
	}
	var projection struct {
		Clients []json.RawMessage `json:"clients"`
		Network string            `json:"network"`
	}
	if err := json.Unmarshal([]byte(legacy[0].Settings), &projection); err != nil || len(projection.Clients) != 4 ||
		len(legacy[0].ClientStats) != 1 || legacy[0].ClientStats[0].Up+legacy[0].ClientStats[0].Down != 2 {
		t.Fatalf("unexpected legacy projection: %s (%v)", legacy[0].Settings, err)
	}
	rows, err := svc.GetInboundSummaries(t.Context(), 1)
	if err != nil || len(rows) != len(legacy) {
		t.Fatalf("summary = %v, %v", rows, err)
	}
	want := inboundsummary.Counts{Total: len(projection.Clients), Active: 1, Disabled: 1, Depleted: 1}
	if rows[0].Counts != want || rows[0].Security != "tls" || rows[0].Network != projection.Network ||
		rows[1].Network != "tcp,udp" || !rows[2].UDPSupported || rows[3].Counts != (inboundsummary.Counts{}) {
		t.Fatalf("summary does not preserve legacy counts or protocol hints: %+v", rows)
	}
	for i, want := range []inboundsummary.Counts{{}, {Total: 2, Active: 1}} {
		index := i + 4
		t.Run(inbounds[index].Tag, func(t *testing.T) {
			var slim struct {
				Clients []json.RawMessage `json:"clients"`
			}
			if err := json.Unmarshal([]byte(legacy[index].Settings), &slim); err != nil {
				t.Fatal(err)
			}
			if len(slim.Clients) != want.Total || rows[index].Counts != want {
				t.Fatalf("legacy total=%d summary=%+v, want %+v", len(slim.Clients), rows[index].Counts, want)
			}
			// Exercise the parser before the slim projection has removed null entries.
			members, _ := decodeInboundSummarySettings(inbounds[index].Settings)
			if count := len(members); count != want.Total {
				t.Fatalf("raw roster total=%d, want legacy total %d", count, want.Total)
			}
		})
	}
	t.Run("cache order and revision", testInboundSummaryCacheOrder)
	t.Run("legacy traffic without email", testInboundSummaryIgnoresTrafficWithoutEmail)
}

func testInboundSummaryIgnoresTrafficWithoutEmail(t *testing.T) {
	db := database.GetDB().WithContext(t.Context())
	const owner = 92
	const meteredEmail = "legacy-null-metered"
	inbounds := []model.Inbound{
		{
			UserId: owner, Tag: "nullable-counter", Protocol: model.VLESS, Enable: true,
			Settings: `{"clients":[{"email":"` + meteredEmail + `","enable":true}]}`,
		},
		{
			UserId: owner, Tag: "null-only-counter", Protocol: model.VLESS, Enable: true,
			Settings: `{"clients":[{"email":"unmetered","enable":true}]}`,
		},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	for _, ib := range inbounds {
		if err := db.Exec("INSERT INTO client_traffics (inbound_id, email, up, total) VALUES (?, ?, ?, ?)",
			ib.Id, nil, 100, 100).Error; err != nil {
			t.Fatal(err)
		}
	}
	traffic := []xray.ClientTraffic{
		{InboundId: inbounds[0].Id, Email: meteredEmail, Up: 9, Down: 1, Total: 10},
		{InboundId: inbounds[0].Id, Email: "", Up: 100, Total: 100},
	}
	if err := db.Create(&traffic).Error; err != nil {
		t.Fatal(err)
	}

	now := db.NowFunc()
	freshSince := globalTrafficFreshSince(now)
	index, err := buildInboundDisplayTrafficIndex(db, []int{inbounds[0].Id, inbounds[1].Id}, freshSince)
	if err != nil {
		t.Fatal(err)
	}
	if len(index.counters) != 1 {
		t.Fatalf("got %d indexed counters, want only the named counter", len(index.counters))
	}
	wantTraffic := inboundsummary.Traffic{Up: 9, Down: 1, Total: 10}
	if got := index.lookupFor(inbounds[0].Id)(meteredEmail); got != wantTraffic {
		t.Fatalf("named counter = %+v, want %+v", got, wantTraffic)
	}

	svc := &InboundService{}
	rows, err := svc.GetInboundSummaries(t.Context(), owner)
	if err != nil || len(rows) != 2 {
		t.Fatalf("summary returned %d rows, error %v", len(rows), err)
	}
	wantCounts := map[int]inboundsummary.Counts{
		inbounds[0].Id: {Total: 1, Depleted: 1},
		inbounds[1].Id: {Total: 1, Active: 1},
	}
	for _, row := range rows {
		if want, ok := wantCounts[row.ID]; !ok || row.Counts != want {
			t.Fatalf("inbound %d counts = %+v, want %+v", row.ID, row.Counts, want)
		}
	}
	query, err := inbounddetails.Parse("depleted", "1", "50", "")
	if err != nil {
		t.Fatal(err)
	}
	badge, err := svc.legacyInboundBadgePage(db, &inbounds[0], query, nil, now.UnixMilli(), freshSince, 0, 0)
	if err != nil || badge.total != 1 || len(badge.items) != 1 || badge.items[0].Email != meteredEmail {
		t.Fatalf("legacy badge = %+v, err = %v; want the named depleted member", badge, err)
	}
}

func testInboundSummaryCacheOrder(t *testing.T) {
	db := database.GetDB()
	const owner = 91
	const settings = `{"clients":[{"email":"x","Enable":true},{"Email":"y","Enable":true},{"Email":"ignored","email":"z","enable":false,"enabl\u0065":"true"},{"email":"depleted","enable":1},{"email":"off","enable":0},{"email":7,"enable":true},null,42,{}]}`
	inbound := model.Inbound{UserId: owner, Tag: "cache-order", Protocol: model.VLESS, Enable: true, Settings: settings}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: "depleted", Up: 2, Total: 2}).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	want := inboundsummary.Counts{Total: 7, Active: 1, Disabled: 2, Depleted: 1}
	read := func(want inboundsummary.Counts) inboundsummary.Row {
		t.Helper()
		rows, err := svc.GetInboundSummaries(t.Context(), owner)
		if err != nil || len(rows) != 1 {
			t.Fatalf("summary rows = %v, err = %v", rows, err)
		}
		if rows[0].Counts != want {
			t.Fatalf("summary counts = %+v, want %+v", rows[0].Counts, want)
		}
		return rows[0]
	}
	cold := read(want)
	read(want)

	var row model.Inbound
	if err := db.First(&row, inbound.Id).Error; err != nil {
		t.Fatal(err)
	}
	key := slimSettingsKey{db, row.Id, row.SnapshotRevision}
	slimSettingsCache.Lock()
	elem := slimSettingsCache.entries[key]
	if elem != nil {
		slimSettingsCache.bytes -= slimSettingsCache.recency.Remove(elem).(slimSettingsEntry).bytes
		delete(slimSettingsCache.entries, key)
	}
	slimSettingsCache.Unlock()
	if elem == nil {
		t.Fatal("summary did not populate the revision cache")
	}
	if rows, err := svc.GetInboundsSlim(owner); err != nil || len(rows) != 1 {
		t.Fatalf("could not prime Slim: %v", err)
	}
	for range 2 {
		got := read(want)
		if !reflect.DeepEqual(got.Online, cold.Online) || got.OnlineAttribution != cold.OnlineAttribution ||
			got.NextRefreshAt != cold.NextRefreshAt {
			t.Fatalf("presence or scheduling changed: cold %+v, Slim-primed %+v", cold, got)
		}
	}
	if err := db.Exec("UPDATE inbounds SET settings = ? WHERE id = ?",
		`{"clients":[{"email":"x","enable":true}]}`, inbound.Id).Error; err != nil {
		t.Fatal(err)
	}
	read(inboundsummary.Counts{Total: 1, Active: 1})
}

func TestInboundDisplayTrafficIndexSparseFallbackAndMultiUserIsolation(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	ownerIb := model.Inbound{
		UserId: 1, Tag: "u1-home", Enable: true, Protocol: model.VLESS,
		Settings: `{"clients":[{"email":"shared@example.test","enable":true}]}`,
	}
	siblingIb := model.Inbound{
		UserId: 1, Tag: "u1-sibling", Enable: true, Protocol: model.VLESS,
		Settings: `{"clients":[{"email":"shared@example.test","enable":true}]}`,
	}
	otherUserIb := model.Inbound{
		UserId: 2, Tag: "u2-other", Enable: true, Protocol: model.VLESS,
		Settings: `{"clients":[{"email":"other@example.test","enable":true}]}`,
	}
	for _, ib := range []*model.Inbound{&ownerIb, &siblingIb, &otherUserIb} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	shared := model.ClientRecord{Email: "shared@example.test", Enable: true}
	other := model.ClientRecord{Email: "other@example.test", Enable: true}
	if err := db.Create(&shared).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	links := []model.ClientInbound{
		{InboundId: ownerIb.Id, ClientId: shared.Id},
		{InboundId: siblingIb.Id, ClientId: shared.Id},
		{InboundId: otherUserIb.Id, ClientId: other.Id},
	}
	if err := db.Create(&links).Error; err != nil {
		t.Fatal(err)
	}
	traffics := []xray.ClientTraffic{
		{InboundId: ownerIb.Id, Email: shared.Email, Total: 100, Up: 100, Enable: true},
		{InboundId: otherUserIb.Id, Email: other.Email, Total: 100, Up: 100, Enable: true},
	}
	if err := db.Create(&traffics).Error; err != nil {
		t.Fatal(err)
	}

	idx, err := buildInboundDisplayTrafficIndex(db, []int{ownerIb.Id, siblingIb.Id}, globalTrafficFreshSince(db.NowFunc()))
	if err != nil {
		t.Fatalf("buildInboundDisplayTrafficIndex: %v", err)
	}
	if got := idx.lookupFor(siblingIb.Id)("shared@example.test"); got.Up != 100 || got.Total != 100 {
		t.Fatalf("shared sibling traffic = %+v, want up=100 total=100", got)
	}
	if got := idx.lookupFor(siblingIb.Id)("other@example.test"); got != (inboundsummary.Traffic{}) {
		t.Fatalf("other user traffic leaked into user 1 index: %+v", got)
	}
	if idx.linkedBits == nil {
		t.Fatal("dense builder did not allocate a bitset")
	}
	idx, err = buildInboundDisplayTrafficIndexWithBudget(db, []int{ownerIb.Id, siblingIb.Id}, globalTrafficFreshSince(db.NowFunc()), 0)
	if err != nil {
		t.Fatal(err)
	}
	if idx.linkedSparse == nil || idx.linkedBits != nil {
		t.Fatal("builder did not select sparse storage")
	}
	if got := idx.lookupFor(siblingIb.Id)("shared@example.test"); got.Up != 100 || got.Total != 100 {
		t.Fatalf("sparse fallback traffic = %+v, want up=100 total=100", got)
	}
}

func TestInboundSummaryFallbackMetadata(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	master := model.Inbound{
		UserId: 1, Tag: "master", Protocol: model.VLESS,
		Settings:       `{"clients":[],"fallbacks":[{"dest":80},{"dest":"@ws"},{"dest":"@remote"}]}`,
		StreamSettings: `{"network":"tcp","security":"tls"}`,
	}
	ws := model.Inbound{
		UserId: 1, Tag: "ws", Listen: "@ws", Protocol: model.VLESS,
		Settings:       `{"clients":[{"email":"fixture@example.test","enable":true}]}`,
		StreamSettings: `{"network":"ws","wsSettings":{"path":"/ws"},"tlsSettings":{"serverName":"child.example.test","alpn":["http/1.1"],"privateKey":"not-in-summary"}}`,
	}
	remote := model.Inbound{UserId: 1, Tag: "remote", Listen: "@remote", Protocol: model.VLESS, NodeID: new(7)}
	managed := model.Inbound{UserId: 1, Tag: "managed", Listen: "@ws", Protocol: model.VLESS}
	for _, ib := range []*model.Inbound{&master, &ws, &remote, &managed} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.InboundFallback{MasterId: master.Id, ChildId: managed.Id, Path: "/managed"}).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	for range 2 {
		rows, err := svc.GetInboundSummaries(t.Context(), 1)
		if err != nil || len(rows) != 4 {
			t.Fatalf("summary rows: %d, %v", len(rows), err)
		}
		byTag := make(map[string]inboundsummary.Row, len(rows))
		for _, row := range rows {
			byTag[row.Tag] = row
		}
		got := byTag["ws"]
		want := inboundsummary.InboundSummaryFallbackDefaults{Name: "child.example.test", ALPN: "http/1.1", Path: "/ws"}
		if got.LegacyFallbackMasterID != master.Id || got.FallbackDefaults == nil || *got.FallbackDefaults != want {
			t.Fatalf("unexpected fallback metadata: %+v, %+v", got, got.FallbackDefaults)
		}
		if row := byTag["managed"]; row.FallbackParent == nil || row.FallbackParent.Path != "/managed" || row.LegacyFallbackMasterID != 0 {
			t.Fatalf("managed fallback must take precedence: %+v", row)
		}
		if byTag["remote"].LegacyFallbackMasterID != 0 {
			t.Fatal("local fallback leaked to a remote node")
		}
		wire, err := json.Marshal(rows)
		if err != nil || strings.Contains(string(wire), "not-in-summary") {
			t.Fatalf("unexpected summary payload: %v", err)
		}
	}
}

func TestTsubasaInboundSummaryConfiguredTransport(t *testing.T) {
	for _, tc := range []struct{ settings, want string }{
		{`{}`, "udp"},
		{`{"server":{"transport":"udp"}}`, "udp"},
		{`{"server":{"transport":"faketcp"}}`, "faketcp"},
		{`{"server":{"transport":"auto"}}`, "auto"},
		{`{"server":{"transport":"invalid"}}`, "unknown"},
	} {
		ib := &model.Inbound{Protocol: model.Tsubasa, Settings: tc.settings, StreamSettings: `{"network":"tcp","security":"reality"}`}
		row := inboundSummaryMetadata(ib, nil)
		if row.Network != tc.want || row.Security != "" {
			t.Fatalf("network=%q security=%q; want %q and no Xray security", row.Network, row.Security, tc.want)
		}
		if row.TsubasaRunning == nil || row.TsubasaAvailable == nil {
			t.Fatal("missing independent sidecar status")
		}
	}
}

func TestTsubasaInboundSummaryPortRange(t *testing.T) {
	for _, tc := range []struct {
		settings string
		want     int
	}{
		{`{}`, 0},
		{`{"server":{"portEnd":15300}}`, 0},
		{`{"server":{"portEnd":15307}}`, 15307},
		{`{"server":{"portEnd":15331}}`, 15331},
		{`{"server":{"portEnd":15332}}`, 0},
		{`{"server":{"portEnd":"bad"}}`, 0},
	} {
		row := inboundSummaryMetadata(&model.Inbound{Protocol: model.Tsubasa, Port: 15300, Settings: tc.settings}, nil)
		got := 0
		if row.TsubasaPortEnd != nil {
			got = *row.TsubasaPortEnd
		}
		if got != tc.want {
			t.Fatalf("settings %s: got %d want %d", tc.settings, got, tc.want)
		}
	}
}
