package service

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// TestExportImportPreservesDisabledEnable covers #6478: ExportAll keeps the
// real enable flag; ImportClients must not force enable=true.
func TestExportImportPreservesDisabledEnable(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	ib := mkInbound(t, 26001, model.VLESS, `{"clients":[]}`)
	const email = "portable@disabled"
	const subID = "sub-portable-disabled"
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client: model.Client{
			Email: email, SubID: subID, Enable: true,
			ID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		},
		InboundIds: []int{ib.Id},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	rec := lookupClientRecord(t, email)
	updated := rec.ToClient()
	updated.Enable = false
	if _, err := svc.Update(inboundSvc, rec.Id, *updated, 0); err != nil {
		t.Fatalf("Update disable: %v", err)
	}
	assertEnableEverywhere(t, svc, inboundSvc, ib.Id, email, false)

	exported, err := svc.ExportAll()
	if err != nil {
		t.Fatalf("ExportAll: %v", err)
	}
	if len(exported) != 1 {
		t.Fatalf("ExportAll len=%d, want 1", len(exported))
	}
	if exported[0].Client.Enable {
		t.Fatal("ExportAll should carry enable=false for a disabled client")
	}

	raw, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("marshal export: %v", err)
	}
	var roundTrip []ClientCreatePayload
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("unmarshal export: %v", err)
	}
	if roundTrip[0].Client.Enable {
		t.Fatal("JSON round-trip lost enable=false")
	}

	if _, err := svc.Delete(inboundSvc, rec.Id, false); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	res, _, err := svc.ImportClients(inboundSvc, roundTrip)
	if err != nil {
		t.Fatalf("ImportClients: %v", err)
	}
	if res.Created != 1 || len(res.Skipped) != 0 {
		t.Fatalf("ImportClients result=%+v", res)
	}
	assertEnableEverywhere(t, svc, inboundSvc, ib.Id, email, false)
}

func TestImportClientsPreservesOrphanDisabledEnable(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}

	items := []ClientCreatePayload{{
		Client: model.Client{
			Email: "orphan@disabled", SubID: "sub-orphan-disabled", Enable: false,
			ID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		},
		InboundIds: nil,
	}}
	res, _, err := svc.ImportClients(&InboundService{}, items)
	if err != nil {
		t.Fatalf("ImportClients orphan: %v", err)
	}
	if res.Created != 1 {
		t.Fatalf("created=%d, want 1; skipped=%v", res.Created, res.Skipped)
	}
	if got := recordEnableOf(t, svc, "orphan@disabled"); got {
		t.Fatal("orphan import forced enable=true; want false")
	}
}

func TestBulkCreatePreservesExplicitDisable(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	ib := mkInbound(t, 26002, model.VLESS, `{"clients":[]}`)
	const email = "bulk@disabled"
	res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{
		Client: model.Client{
			Email: email, SubID: "sub-bulk-disabled", Enable: false,
			ID: "cccccccc-cccc-cccc-cccc-cccccccccccc",
		},
		InboundIds: []int{ib.Id},
	}})
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	if res.Created != 1 {
		t.Fatalf("BulkCreate result=%+v", res)
	}
	assertEnableEverywhere(t, svc, inboundSvc, ib.Id, email, false)
}

func TestClientCreatePayload_OmitEnableDefaultsTrue(t *testing.T) {
	raw := []byte(`{"client":{"email":"omit@x","id":"dddddddd-dddd-dddd-dddd-dddddddddddd","subId":"sub-omit"},"inboundIds":[1]}`)
	var p ClientCreatePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !p.Client.Enable {
		t.Fatal("omitted enable must default to true")
	}

	rawFalse := []byte(`{"client":{"email":"off@x","id":"eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee","subId":"sub-off","enable":false},"inboundIds":[1]}`)
	var pFalse ClientCreatePayload
	if err := json.Unmarshal(rawFalse, &pFalse); err != nil {
		t.Fatalf("unmarshal false: %v", err)
	}
	if pFalse.Client.Enable {
		t.Fatal("explicit enable:false must stay false")
	}
}

func TestBulkCreate_DisabledOnNodeSkipsAddClient(t *testing.T) {
	setupBulkDB(t)
	nodeID, fake := setupNodeRuntime(t)
	ib := nodeInbound(t, nodeID, 26003, nil)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	const email = "node@disabled"
	res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{
		Client: model.Client{
			Email: email, SubID: "sub-node-disabled", Enable: false,
			ID: "ffffffff-ffff-ffff-ffff-ffffffffffff",
		},
		InboundIds: []int{ib.Id},
	}})
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	if res.Created != 1 {
		t.Fatalf("BulkCreate result=%+v", res)
	}
	if got := fake.addClient.Load(); got != 0 {
		t.Fatalf("AddClient RPCs = %d, want 0 for enable=false", got)
	}
	assertEnableEverywhere(t, svc, inboundSvc, ib.Id, email, false)
	if _, _, dirty, _, err := (&NodeService{}).NodeSyncState(nodeID); err != nil {
		t.Fatalf("NodeSyncState: %v", err)
	} else if !dirty {
		t.Fatal("disabled node create must leave node dirty for reconcile")
	}
}

func TestExportImportPreservesTrafficCounters(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	ib := mkInbound(t, 25001, model.VLESS, `{"clients":[]}`)
	const email = "portable@traffic"
	const subID = "sub-portable-traffic"
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client: model.Client{
			Email: email, SubID: subID, Enable: true,
			TotalGB: 10 << 30, ExpiryTime: 1_700_000_000_000,
		},
		InboundIds: []int{ib.Id},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	db := database.GetDB()
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Updates(map[string]any{
		"up": 111, "down": 222, "reset_count": 3, "last_online": 999,
	}).Error; err != nil {
		t.Fatalf("seed traffic: %v", err)
	}

	exported, err := svc.ExportAll()
	if err != nil {
		t.Fatalf("ExportAll: %v", err)
	}
	if len(exported) != 1 {
		t.Fatalf("ExportAll len=%d, want 1", len(exported))
	}
	if exported[0].Traffic == nil {
		t.Fatal("ExportAll missing traffic snapshot")
	}
	if exported[0].Traffic.Up != 111 || exported[0].Traffic.Down != 222 || exported[0].Traffic.ResetCount != 3 {
		t.Fatalf("exported traffic = %+v, want up=111 down=222 resetCount=3", exported[0].Traffic)
	}

	raw, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("marshal export: %v", err)
	}
	var roundTrip []ClientCreatePayload
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("unmarshal export: %v", err)
	}
	if roundTrip[0].Traffic == nil || roundTrip[0].Traffic.Up != 111 {
		t.Fatalf("JSON round-trip lost traffic: %+v", roundTrip[0].Traffic)
	}

	rec := lookupClientRecord(t, email)
	if _, err := svc.Delete(inboundSvc, rec.Id, false); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	var gone int64
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Count(&gone).Error; err != nil {
		t.Fatalf("count after delete: %v", err)
	}
	if gone != 0 {
		t.Fatalf("client_traffics still present after delete: %d", gone)
	}

	res, _, err := svc.ImportClients(inboundSvc, roundTrip)
	if err != nil {
		t.Fatalf("ImportClients: %v", err)
	}
	if res.Created != 1 || len(res.Skipped) != 0 {
		t.Fatalf("ImportClients result=%+v", res)
	}
	var restored xray.ClientTraffic
	if err := db.Where("email = ?", email).First(&restored).Error; err != nil {
		t.Fatalf("lookup restored traffic: %v", err)
	}
	if restored.Up != 111 || restored.Down != 222 || restored.ResetCount != 3 || restored.LastOnline != 999 {
		t.Fatalf("restored traffic = %+v, want up=111 down=222 resetCount=3 lastOnline=999", restored)
	}

	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Updates(map[string]any{
		"up": 5000, "down": 6000,
	}).Error; err != nil {
		t.Fatalf("bump live traffic: %v", err)
	}
	if res, _, err := svc.ImportClients(inboundSvc, roundTrip); err != nil || res.Created != 0 || len(res.Skipped) != 1 {
		t.Fatalf("second ImportClients result=%+v err=%v, want the existing client skipped", res, err)
	}
	var live xray.ClientTraffic
	if err := db.Where("email = ?", email).First(&live).Error; err != nil {
		t.Fatalf("lookup live traffic: %v", err)
	}
	if live.Up != 5000 || live.Down != 6000 {
		t.Fatalf("re-import of existing email must leave live traffic alone, got up=%d down=%d", live.Up, live.Down)
	}
}

func TestImportClientsAppliesTrafficForOrphans(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}

	items := []ClientCreatePayload{{
		Client: model.Client{
			Email: "orphan@traffic", SubID: "sub-orphan-traffic", Enable: true,
			TotalGB: 1 << 30,
		},
		InboundIds: nil,
		Traffic: &ClientPortableTraffic{
			Up: 7, Down: 8, ResetCount: 1,
		},
	}}
	res, _, err := svc.ImportClients(&InboundService{}, items)
	if err != nil {
		t.Fatalf("ImportClients orphan: %v", err)
	}
	if res.Created != 1 {
		t.Fatalf("created=%d, want 1", res.Created)
	}
	var traf xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", "orphan@traffic").First(&traf).Error; err != nil {
		t.Fatalf("orphan traffic row missing: %v", err)
	}
	if traf.Up != 7 || traf.Down != 8 || traf.ResetCount != 1 {
		t.Fatalf("orphan traffic = %+v", traf)
	}
}

// An orphan's restored row must carry its weekly schedule, or depletedClientsClause
// treats the over-quota renewing client as depleted and DelDepleted deletes it.
func TestImportClientsOrphanTrafficKeepsWeeklyRenewal(t *testing.T) {
	const email = "weekly@orphan"
	cases := []struct {
		name string
		seed func(t *testing.T, svc *ClientService, inboundSvc *InboundService)
	}{
		{name: "no prior row", seed: func(*testing.T, *ClientService, *InboundService) {}},
		{
			name: "row kept by keepTraffic delete",
			seed: func(t *testing.T, svc *ClientService, inboundSvc *InboundService) {
				ib := mkInbound(t, 25003, model.VLESS, `{"clients":[]}`)
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: email, SubID: "sub-weekly-old", Enable: true, TotalGB: 1 << 30},
					InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatalf("Create: %v", err)
				}
				if _, err := svc.Delete(inboundSvc, lookupClientRecord(t, email).Id, true); err != nil {
					t.Fatalf("Delete keepTraffic: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			svc := &ClientService{}
			inboundSvc := &InboundService{}
			tc.seed(t, svc, inboundSvc)

			items := []ClientCreatePayload{{
				Client: model.Client{
					Email: email, SubID: "sub-weekly-orphan", Enable: true,
					TotalGB: 1 << 30, ResetWeekday: 3,
				},
				Traffic: &ClientPortableTraffic{Up: 1 << 30, Down: 1},
			}}
			if res, _, err := svc.ImportClients(inboundSvc, items); err != nil || res.Created != 1 {
				t.Fatalf("ImportClients result=%+v err=%v, want 1 created", res, err)
			}
			deleted, _, err := svc.DelDepleted(inboundSvc)
			if err != nil {
				t.Fatalf("DelDepleted: %v", err)
			}
			if deleted != 0 {
				t.Fatalf("DelDepleted deleted %d weekly-renewing client(s), want 0", deleted)
			}
			lookupClientRecord(t, email)
		})
	}
}

// Restored counters are usage from before the import, so they must not move the
// group total at import time: a delete+re-import would otherwise count them twice.
func TestImportClientsTrafficLeavesGroupTotalUnchanged(t *testing.T) {
	t.Run("re-import after delete on the same panel", func(t *testing.T) {
		setupBulkDB(t)
		svc := &ClientService{}
		inboundSvc := &InboundService{}
		ib := mkInbound(t, 25004, model.VLESS, `{"clients":[]}`)
		const email = "grouped@traffic"
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: email, SubID: "sub-grouped", Enable: true, Group: "g"},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", email).
			Updates(map[string]any{"up": 100, "down": 200}).Error; err != nil {
			t.Fatalf("seed traffic: %v", err)
		}
		exported, err := svc.ExportAll()
		if err != nil {
			t.Fatalf("ExportAll: %v", err)
		}
		if _, err := svc.Delete(inboundSvc, lookupClientRecord(t, email).Id, false); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if g := groupByName(t, svc, "g"); g.TrafficUsed != 300 {
			t.Fatalf("group after delete = %d, want the kept 300", g.TrafficUsed)
		}

		if res, _, err := svc.ImportClients(inboundSvc, exported); err != nil || res.Created != 1 {
			t.Fatalf("ImportClients result=%+v err=%v, want 1 created", res, err)
		}
		if g := groupByName(t, svc, "g"); g.Up != 100 || g.Down != 200 {
			t.Fatalf("group after re-import up=%d down=%d, want unchanged 100/200", g.Up, g.Down)
		}
	})

	t.Run("new panel starts the group at zero", func(t *testing.T) {
		setupBulkDB(t)
		svc := &ClientService{}
		ib := mkInbound(t, 25005, model.VLESS, `{"clients":[]}`)
		items := []ClientCreatePayload{
			{Client: model.Client{Email: "attached@g", SubID: "sub-attached-g", Enable: true, Group: "g"}, InboundIds: []int{ib.Id}, Traffic: &ClientPortableTraffic{Up: 100, Down: 200}},
			{Client: model.Client{Email: "orphan@g", SubID: "sub-orphan-g", Enable: true, Group: "g"}, Traffic: &ClientPortableTraffic{Up: 10, Down: 20}},
		}
		if res, _, err := svc.ImportClients(&InboundService{}, items); err != nil || res.Created != 2 {
			t.Fatalf("ImportClients result=%+v err=%v, want 2 created", res, err)
		}
		if g := groupByName(t, svc, "g"); g.TrafficUsed != 0 {
			t.Fatalf("group after import = %d (up=%d down=%d), want 0", g.TrafficUsed, g.Up, g.Down)
		}
	})
}

// A duplicate email in the file is skipped, but the copy that was created must
// still get its own counters rather than none or the skipped copy's.
func TestImportClientsDuplicateEmailRestoresCreatedCopy(t *testing.T) {
	cases := []struct {
		name  string
		items func(ibID int) []ClientCreatePayload
	}{
		{
			name: "second attached copy skipped",
			items: func(ibID int) []ClientCreatePayload {
				return []ClientCreatePayload{
					{Client: model.Client{Email: "dup@traffic", SubID: "sub-dup-a", Enable: true}, InboundIds: []int{ibID}, Traffic: &ClientPortableTraffic{Up: 11, Down: 12}},
					{Client: model.Client{Email: "dup@traffic", SubID: "sub-dup-b", Enable: true}, InboundIds: []int{ibID}, Traffic: &ClientPortableTraffic{Up: 99, Down: 99}},
				}
			},
		},
		{
			name: "earlier orphan copy skipped",
			items: func(ibID int) []ClientCreatePayload {
				return []ClientCreatePayload{
					{Client: model.Client{Email: "dup@traffic", SubID: "sub-dup-b", Enable: true}, Traffic: &ClientPortableTraffic{Up: 99, Down: 99}},
					{Client: model.Client{Email: "dup@traffic", SubID: "sub-dup-a", Enable: true}, InboundIds: []int{ibID}, Traffic: &ClientPortableTraffic{Up: 11, Down: 12}},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			svc := &ClientService{}
			ib := mkInbound(t, 25002, model.VLESS, `{"clients":[]}`)

			res, _, err := svc.ImportClients(&InboundService{}, tc.items(ib.Id))
			if err != nil {
				t.Fatalf("ImportClients: %v", err)
			}
			if res.Created != 1 || len(res.Skipped) != 1 {
				t.Fatalf("ImportClients result=%+v, want 1 created and 1 skipped", res)
			}
			var row xray.ClientTraffic
			if err := database.GetDB().Where("email = ?", "dup@traffic").First(&row).Error; err != nil {
				t.Fatalf("lookup traffic: %v", err)
			}
			if row.Up != 11 || row.Down != 12 {
				t.Fatalf("traffic up=%d down=%d, want the created copy's 11/12", row.Up, row.Down)
			}
		})
	}
}

func TestImportLeavesExistingClientUntouched(t *testing.T) {
	const email = "owner@import"
	cases := []struct {
		name    string
		email   string
		targets func(t *testing.T) []int
	}{
		{name: "attached to a local inbound", email: email, targets: func(t *testing.T) []int {
			return []int{mkInbound(t, 25102, model.VLESS, `{"clients":[]}`).Id}
		}},
		{name: "attached to a node inbound", email: email, targets: func(t *testing.T) []int {
			nodeID, _ := setupNodeRuntime(t)
			return []int{nodeInbound(t, nodeID, 25103, nil).Id}
		}},
		{name: "unattached and spelled in another case", email: "Owner@Import", targets: func(*testing.T) []int { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			svc := &ClientService{}
			inboundSvc := &InboundService{}
			home := mkInbound(t, 25101, model.VLESS, `{"clients":[]}`)
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, SubID: "sub-owner", Enable: true, TotalGB: 10 << 30, Comment: "live"},
				InboundIds: []int{home.Id},
				LimitHwid:  3,
			}); err != nil {
				t.Fatalf("Create: %v", err)
			}
			before := lookupClientRecord(t, email)

			res, _, err := svc.ImportClients(inboundSvc, []ClientCreatePayload{{
				Client:     model.Client{Email: tc.email, SubID: "sub-owner", Enable: false, TotalGB: 1 << 30, Comment: "old"},
				InboundIds: tc.targets(t),
				LimitHwid:  1,
			}})
			if err != nil {
				t.Fatalf("ImportClients: %v", err)
			}
			want := []BulkCreateReport{{Email: tc.email, Reason: "email already in use: " + tc.email}}
			if res.Created != 0 || !reflect.DeepEqual(res.Skipped, want) {
				t.Fatalf("ImportClients result=%+v, want only %+v", res, want)
			}
			if after := lookupClientRecord(t, email); !reflect.DeepEqual(after, before) {
				t.Fatalf("import changed the live client:\nbefore %+v\nafter  %+v", before, after)
			}
			ids, err := svc.GetInboundIdsForEmail(nil, email)
			if err != nil || !reflect.DeepEqual(ids, []int{home.Id}) {
				t.Fatalf("inbounds after import = %v (err %v), want only %d", ids, err, home.Id)
			}
		})
	}
}

func TestExportImportKeepsExternalLinks(t *testing.T) {
	for _, attached := range []bool{true, false} {
		t.Run(fmt.Sprintf("attached=%t", attached), func(t *testing.T) {
			setupBulkDB(t)
			svc := &ClientService{}
			inboundSvc := &InboundService{}
			ib := mkInbound(t, 25110, model.VLESS, `{"clients":[]}`)
			const email = "linked@portable"
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, SubID: "sub-linked", Enable: true},
				InboundIds: []int{ib.Id},
			}); err != nil {
				t.Fatalf("Create: %v", err)
			}
			rec := lookupClientRecord(t, email)
			off := false
			if err := svc.SetExternalLinksForRecord(rec.Id, []ExternalLinkInput{
				{Kind: model.ExternalLinkKindSubscription, Value: "https://other.example/sub/abc", Remark: "Backup", NamePrefix: "B-", ExpiryTime: 1_900_000_000_000},
				{Kind: model.ExternalLinkKindLink, Value: "trojan://pw@other.example:443?security=tls#x", Enable: &off},
			}); err != nil {
				t.Fatalf("SetExternalLinksForRecord: %v", err)
			}
			if !attached {
				if _, err := svc.Detach(inboundSvc, rec.Id, []int{ib.Id}); err != nil {
					t.Fatalf("Detach: %v", err)
				}
			}

			exported, err := svc.ExportAll()
			if err != nil {
				t.Fatalf("ExportAll: %v", err)
			}
			raw, err := json.Marshal(exported)
			if err != nil {
				t.Fatalf("marshal export: %v", err)
			}
			if _, err := svc.Delete(inboundSvc, rec.Id, false); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			var items []ClientCreatePayload
			if err := json.Unmarshal(raw, &items); err != nil {
				t.Fatalf("unmarshal export: %v", err)
			}
			if res, _, err := svc.ImportClients(inboundSvc, items); err != nil || res.Created != 1 {
				t.Fatalf("ImportClients result=%+v err=%v, want 1 created", res, err)
			}

			links, err := svc.GetExternalLinksForRecord(lookupClientRecord(t, email).Id)
			if err != nil {
				t.Fatalf("GetExternalLinksForRecord: %v", err)
			}
			got := make([]string, 0, len(links))
			for _, l := range links {
				got = append(got, fmt.Sprintf("%s|%s|%s|%s|%d|%t", l.Kind, l.Value, l.Remark, l.NamePrefix, l.ExpiryTime, *l.Enable))
			}
			want := []string{
				"subscription|https://other.example/sub/abc|Backup|B-|1900000000000|true",
				"link|trojan://pw@other.example:443?security=tls#x|||0|false",
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("external links after re-import = %q, want %q", got, want)
			}
		})
	}
}

func TestImportClientsSkipsInvalidExternalLinkBeforeCreating(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	ib := mkInbound(t, 25111, model.VLESS, `{"clients":[]}`)
	var items []ClientCreatePayload
	raw := fmt.Sprintf(`[{"client":{"email":"bad@link","subId":"sub-bad-link"},"inboundIds":[%d],
		"externalLinks":[{"kind":"subscription","value":"ftp://other.example/x"}]}]`, ib.Id)
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	res, _, err := svc.ImportClients(&InboundService{}, items)
	if err != nil {
		t.Fatalf("ImportClients: %v", err)
	}
	if res.Created != 0 || len(res.Skipped) != 1 || res.Skipped[0].Email != "bad@link" {
		t.Fatalf("ImportClients result=%+v, want bad@link skipped", res)
	}
	var n int64
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", "bad@link").Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("skipped client left %d records (err %v), want 0", n, err)
	}
}

// An unattached client goes through the same checks and the same group row as an attached one.
func TestImportUnattachedFollowsCreateRules(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	if err := svc.CreateGroup("VIP", nil); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	res, _, err := svc.ImportClients(&InboundService{}, []ClientCreatePayload{
		{Client: model.Client{Email: "negative@import", SubID: "sub-neg", Enable: true, TotalGB: -1}},
		{Client: model.Client{Email: "member@import", SubID: "sub-member", Enable: true, Group: " vip "}},
		{Client: model.Client{Email: "MEMBER@import", SubID: "sub-member-2", Enable: true}},
	})
	if err != nil {
		t.Fatalf("ImportClients: %v", err)
	}
	want := []BulkCreateReport{
		{Email: "negative@import", Reason: "totalGB must be >= 0"},
		{Email: "MEMBER@import", Reason: "email already in use: MEMBER@import"},
	}
	if res.Created != 1 || !reflect.DeepEqual(res.Skipped, want) {
		t.Fatalf("ImportClients result=%+v, want 1 created and %+v", res, want)
	}
	if got := lookupClientRecord(t, "member@import").Group; got != "VIP" {
		t.Fatalf("group of the imported client = %q, want the existing VIP", got)
	}
}

// TestImportHoldsCountersWithinTheirRange: a counter past the cap makes sums overflow, and a
// negative one hands out traffic nobody granted. Every other writer clamps both.
func TestImportHoldsCountersWithinTheirRange(t *testing.T) {
	setupBulkDB(t)
	svc, inboundSvc := &ClientService{}, &InboundService{}
	if _, _, err := svc.ImportClients(inboundSvc, []ClientCreatePayload{{
		Client:  model.Client{Email: "client", SubID: "client", Enable: true},
		Traffic: &ClientPortableTraffic{Up: math.MaxInt64, Down: -500},
	}}); err != nil {
		t.Fatal(err)
	}
	inbound := &model.Inbound{
		Up: math.MaxInt64, Down: -500, Enable: true, Port: 42001, Protocol: model.VLESS, Tag: "in-42001",
		Settings:    `{"decryption":"none","clients":[{"id":"b831381d-6324-4d53-ad4f-8cda48b30811","email":"inbound-client","enable":true}]}`,
		ClientStats: []xray.ClientTraffic{{Email: "inbound-client", Enable: true, Up: math.MaxInt64, Down: -500}},
	}
	if _, _, err := inboundSvc.AddInbound(inbound); err != nil {
		t.Fatal(err)
	}

	db := database.GetDB()
	for _, email := range []string{"client", "inbound-client"} {
		var row xray.ClientTraffic
		if err := db.Where("email = ?", email).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Up != database.TrafficMax || row.Down != 0 {
			t.Errorf("%s counts %d up, %d down; want %d and 0", email, row.Up, row.Down, database.TrafficMax)
		}
	}
	var stored model.Inbound
	if err := db.First(&stored, inbound.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Up != database.TrafficMax || stored.Down != 0 {
		t.Errorf("the inbound counts %d up, %d down; want %d and 0", stored.Up, stored.Down, database.TrafficMax)
	}
}

// A client one inbound refuses still exists on the others, so the import has to give it the device limit,
// the counters and the links it was exported with: a second import leaves it alone.
func TestImportRestoresAClientThatOneInboundRefused(t *testing.T) {
	setupBulkDB(t)
	svc, inboundSvc := &ClientService{}, &InboundService{}
	onNode := mkNodeInbound(t, 46010, model.VLESS, `{"clients":[],"decryption":"none"}`)
	refusing := mkInbound(t, 46011, model.MASQUE, `{"clients":[]}`)
	const email = "part:one@x" // MASQUE takes no ":"
	enable := true
	res, _, err := svc.ImportClients(inboundSvc, []ClientCreatePayload{{
		Client:        model.Client{Email: email, SubID: "part-sub", Enable: true, TotalGB: 1000},
		InboundIds:    []int{onNode.Id, refusing.Id},
		LimitHwid:     2,
		Traffic:       &ClientPortableTraffic{Up: 400, Down: 500},
		ExternalLinks: []ExternalLinkInput{{Kind: "subscription", Value: "https://example.com/s", Enable: &enable}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 0 || len(res.Skipped) != 1 || !strings.HasPrefix(res.Skipped[0].Reason, "created, but not on every inbound: ") {
		t.Errorf("result %+v, want the client reported as created on a part of its inbounds", res)
	}
	record, usage := lookupClientRecord(t, email), trafficOf(t, email)
	var links int64
	if err := database.GetDB().Model(&model.ClientExternalLink{}).Where("client_id = ?", record.Id).Count(&links).Error; err != nil {
		t.Fatal(err)
	}
	if record.LimitHwid != 2 || usage.Up != 400 || usage.Down != 500 || links != 1 {
		t.Errorf("device limit %d, up %d, down %d, %d links; want 2, 400, 500, 1", record.LimitHwid, usage.Up, usage.Down, links)
	}
	if on, err := svc.GetInboundIdsForRecord(record.Id); err != nil || !slices.Equal(on, []int{onNode.Id}) {
		t.Errorf("on inbounds %v (%v), want only %d", on, err, onNode.Id)
	}
}

// Each inbound has a password, a flow and a tunnel peer of its own for a client, and its owner's links and
// configs hold those, so a restored client needs every one of them back.
func TestExportImportRestoresWhatEachInboundHasForTheClient(t *testing.T) {
	const email = "several@x"
	for _, withNode := range []bool{false, true} {
		t.Run(fmt.Sprintf("node=%t", withNode), func(t *testing.T) {
			setupBulkDB(t)
			svc, inboundSvc := &ClientService{}, &InboundService{}
			ids := []int{
				mkInbound(t, 24301, model.Trojan, `{"clients":[]}`).Id,
				mkInbound(t, 24302, model.Shadowsocks, `{"method":"2022-blake3-aes-128-gcm","password":"MTIzNDU2Nzg5MDEyMzQ1Ng==","network":"tcp","clients":[]}`).Id,
				mkInbound(t, 24303, model.Shadowsocks, `{"method":"2022-blake3-aes-256-gcm","password":"`+coreCheckKey+`","network":"tcp","clients":[]}`).Id,
				mkInbound(t, 24304, model.TUIC, `{"clients":[]}`).Id,
			}
			wireguard := mkInbound(t, 24305, model.WireGuard, wgServerSettings()).Id
			amnezia := mkInbound(t, 24306, model.AmneziaWG, awgPlacementSettings).Id
			withFlow := mkInbound(t, 24307, model.VLESS, `{"decryption":"none","clients":[]}`).Id
			withoutFlow := mkInbound(t, 24308, model.VLESS, `{"decryption":"none","clients":[]}`).Id
			if err := database.GetDB().Model(&model.Inbound{}).Where("id IN ?", []int{withFlow, withoutFlow}).
				Update("stream_settings", `{"network":"tcp","security":"reality"}`).Error; err != nil {
				t.Fatal(err)
			}
			ids = append(ids, wireguard, amnezia, withFlow, withoutFlow)
			if withNode {
				ids = append(ids, mkNodeInbound(t, 24309, model.Trojan, `{"clients":[]}`).Id)
			}
			if res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{
				Client:     model.Client{Email: email, SubID: "sub-several", Enable: true, Flow: "xtls-rprx-vision"},
				InboundIds: ids,
			}}); err != nil || res.Created != 1 {
				t.Fatalf("BulkCreate = %+v, %v", res, err)
			}
			for _, edit := range []struct {
				inbound int
				body    string
			}{
				{withoutFlow, `{"flow":""}`},
				{wireguard, `{"preSharedKey":"` + coreCheckKey + `","keepAlive":25}`},
				{amnezia, `{"forwardedPorts":"24390"}`},
			} {
				if _, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(edit.body), edit.inbound); err != nil {
					t.Fatalf("edit %s: %v", edit.body, err)
				}
			}
			type state struct {
				clients   map[int]model.Client
				passwords map[int]string
				flows     map[int]string
				password  string
			}
			read := func() state {
				t.Helper()
				rec := lookupClientRecord(t, email)
				now := state{clients: make(map[int]model.Client), password: rec.Password}
				for _, id := range ids {
					c := inboundClientByEmail(t, id, email)
					c.UpdatedAt = 0
					if id != wireguard && id != amnezia {
						c = model.Client{Email: c.Email, Password: c.Password, Flow: c.Flow, Enable: c.Enable, SubID: c.SubID}
					}
					now.clients[id] = c
				}
				var err error
				if now.passwords, err = loadInboundPasswords(database.GetDB(), rec.Id); err != nil {
					t.Fatal(err)
				}
				if now.flows, err = inboundFlowOverrides(rec.Id); err != nil {
					t.Fatal(err)
				}
				return now
			}
			before := read()

			exported, err := svc.ExportAll()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(exported)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Delete(inboundSvc, lookupClientRecord(t, email).Id, false); err != nil {
				t.Fatal(err)
			}
			var items []ClientCreatePayload
			if err := json.Unmarshal(raw, &items); err != nil {
				t.Fatal(err)
			}
			if res, _, err := svc.ImportClients(inboundSvc, items); err != nil || res.Created != 1 {
				t.Fatalf("ImportClients = %+v, %v", res, err)
			}

			after := read()
			for _, id := range ids {
				if !reflect.DeepEqual(after.clients[id], before.clients[id]) {
					t.Errorf("inbound %d has %+v, want %+v", id, after.clients[id], before.clients[id])
				}
			}
			if !reflect.DeepEqual(after.passwords, before.passwords) || !reflect.DeepEqual(after.flows, before.flows) || after.password != before.password {
				t.Errorf("links have %v, %v and the record %q, want %v, %v and %q",
					after.passwords, after.flows, after.password, before.passwords, before.flows, before.password)
			}
		})
	}
}
