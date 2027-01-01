package service

import (
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func countClientRecords(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := database.GetDB().Model(&model.ClientRecord{}).Count(&n).Error; err != nil {
		t.Fatalf("count client records: %v", err)
	}
	return n
}

func TestUpdateInboundClientRenameDoesNotDuplicateRecord(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	source := []model.Client{{Email: "old@x", ID: "aaaaaaaa-0000-0000-0000-000000000001", SubID: "sub-old", Enable: true}}
	ib := mkInbound(t, 22001, model.VLESS, clientsSettings(t, source))
	if err := svc.SyncInbound(nil, ib.Id, source); err != nil {
		t.Fatalf("seed linkage: %v", err)
	}
	origId := lookupClientRecord(t, "old@x").Id

	renamed := source
	renamed[0].Email = "new@x"
	if _, err := svc.UpdateInboundClient(inboundSvc, &model.Inbound{
		Id:       ib.Id,
		Settings: clientsSettings(t, renamed),
	}, "old@x"); err != nil {
		t.Fatalf("UpdateInboundClient: %v", err)
	}

	if n := countClientRecords(t); n != 1 {
		t.Fatalf("client records after rename = %d, want 1", n)
	}
	rec := lookupClientRecord(t, "new@x")
	if rec.Id != origId {
		t.Fatalf("record id after rename = %d, want %d", rec.Id, origId)
	}
}

func TestUpdateInboundClientCaseOnlyRenameDoesNotDuplicateRecord(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	source := []model.Client{{Email: "test", ID: "aaaaaaaa-0000-0000-0000-000000000002", SubID: "sub-case", Enable: true}}
	ib := mkInbound(t, 22002, model.VLESS, clientsSettings(t, source))
	if err := svc.SyncInbound(nil, ib.Id, source); err != nil {
		t.Fatalf("seed linkage: %v", err)
	}
	origId := lookupClientRecord(t, "test").Id

	updated := source[0]
	updated.Email = "Test"
	if _, err := svc.Update(inboundSvc, origId, updated, 0); err != nil {
		t.Fatalf("Update case-only email: %v", err)
	}

	if n := countClientRecords(t); n != 1 {
		t.Fatalf("client records after case-only rename = %d, want 1", n)
	}
	rec := lookupClientRecord(t, "Test")
	if rec.Id != origId {
		t.Fatalf("record id after case-only rename = %d, want %d", rec.Id, origId)
	}
	if rec.Email != "Test" {
		t.Fatalf("email after case-only rename = %q, want %q", rec.Email, "Test")
	}
}

// The IP-limit job keys its tracking rows on the casing Xray reports, so an
// inbound whose settings JSON drifted in case leaves a row under each spelling.
func TestUpdateInboundClientCaseOnlyRenameSurvivesExistingClientIpsRow(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	source := []model.Client{{Email: "Sanaei", ID: "aaaaaaaa-0000-0000-0000-000000000009", SubID: "sub-ips", Enable: true}}
	ib := mkInbound(t, 22011, model.VLESS, clientsSettings(t, source))
	if err := svc.SyncInbound(nil, ib.Id, source); err != nil {
		t.Fatalf("seed linkage: %v", err)
	}
	for _, email := range []string{"Sanaei", "sanaei"} {
		row := &model.InboundClientIps{ClientEmail: email, Ips: `[{"ip":"1.2.3.4","timestamp":1700000000}]`}
		if err := database.GetDB().Create(row).Error; err != nil {
			t.Fatalf("seed client ips for %q: %v", email, err)
		}
	}

	lowered := source
	lowered[0].Email = "sanaei"
	if _, err := svc.UpdateInboundClient(inboundSvc, &model.Inbound{
		Id:       ib.Id,
		Settings: clientsSettings(t, lowered),
	}, "sanaei"); err != nil {
		t.Fatalf("UpdateInboundClient with a colliding client ips row: %v", err)
	}

	var rows []model.InboundClientIps
	if err := database.GetDB().Find(&rows).Error; err != nil {
		t.Fatalf("read client ips: %v", err)
	}
	if len(rows) != 1 || rows[0].ClientEmail != "sanaei" {
		t.Fatalf("client ips rows after rename = %+v, want a single row for %q", rows, "sanaei")
	}
}

func TestClientUpdateDuplicateSubIDDoesNotRenameEmail(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	source := []model.Client{
		{Email: "keep@x", ID: "aaaaaaaa-0000-0000-0000-000000000003", SubID: "sub-keep", Enable: true},
		{Email: "other@x", ID: "aaaaaaaa-0000-0000-0000-000000000004", SubID: "sub-other", Enable: true},
	}
	ib := mkInbound(t, 22003, model.VLESS, clientsSettings(t, source))
	if err := svc.SyncInbound(nil, ib.Id, source); err != nil {
		t.Fatalf("seed linkage: %v", err)
	}
	origId := lookupClientRecord(t, "keep@x").Id
	origSettings := mustInboundSettings(t, inboundSvc, ib.Id)

	updated := source[0]
	updated.Email = "kept@x"
	updated.SubID = "sub-other"
	if _, err := svc.Update(inboundSvc, origId, updated, 0); err == nil {
		t.Fatalf("Update with colliding subId succeeded, want error")
	}

	rec := lookupClientRecord(t, "keep@x")
	if rec.Id != origId {
		t.Fatalf("record id changed after rejected update")
	}
	if got := mustInboundSettings(t, inboundSvc, ib.Id); got != origSettings {
		t.Fatalf("inbound settings changed after rejected update")
	}
}

func TestClientUpdateKeepsSharedSubIDEditable(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	source := []model.Client{
		{Email: "a@node", ID: "aaaaaaaa-0000-0000-0000-000000000005", SubID: "sub-shared", Enable: true},
		{Email: "b@node", ID: "aaaaaaaa-0000-0000-0000-000000000006", SubID: "sub-shared", Enable: true},
	}
	ib := mkInbound(t, 22004, model.VLESS, clientsSettings(t, source))
	if err := svc.SyncInbound(nil, ib.Id, source); err != nil {
		t.Fatalf("seed linkage: %v", err)
	}
	first := lookupClientRecord(t, "a@node")
	if first.SubID != "sub-shared" || lookupClientRecord(t, "b@node").SubID != "sub-shared" {
		t.Fatalf("seed did not produce a shared subId")
	}

	updated := source[0]
	updated.TotalGB = 42
	if _, err := svc.Update(inboundSvc, first.Id, updated, 0); err != nil {
		t.Fatalf("Update of a client whose subId is already shared: %v", err)
	}
	if got := lookupClientRecord(t, "a@node").TotalGB; got != 42 {
		t.Fatalf("totalGB after update = %d, want 42", got)
	}

	omitted := source[0]
	omitted.SubID = ""
	omitted.TotalGB = 43
	if _, err := svc.Update(inboundSvc, first.Id, omitted, 0); err != nil {
		t.Fatalf("Update with subId omitted entirely: %v", err)
	}
	other := lookupClientRecord(t, "b@node")
	if other.SubID != "sub-shared" {
		t.Fatalf("other client subId = %q, want %q", other.SubID, "sub-shared")
	}
}

func mustInboundSettings(t *testing.T, inboundSvc *InboundService, id int) string {
	t.Helper()
	ib, err := inboundSvc.GetInbound(id)
	if err != nil {
		t.Fatalf("GetInbound %d: %v", id, err)
	}
	return ib.Settings
}

func TestClientRenameAndSubIDRotationMoveClusterRowsAndReapUnownedHwids(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	srcMulti := []model.Client{{Email: "old-multi@x", ID: "aaaaaaaa-0000-0000-0000-000000000021", SubID: "sub-multi-old", Enable: true}}
	ibMulti1 := mkInbound(t, 22021, model.VLESS, clientsSettings(t, srcMulti))
	ibMulti2 := mkInbound(t, 22022, model.VLESS, clientsSettings(t, srcMulti))
	srcSingle := []model.Client{{Email: "old-single@x", ID: "aaaaaaaa-0000-0000-0000-000000000025", SubID: "sub-single", Enable: true}}
	ibSingle := mkInbound(t, 22025, model.VLESS, clientsSettings(t, srcSingle))
	srcBatch := []model.Client{
		{Email: "a@batch", ID: "aaaaaaaa-0000-0000-0000-000000000031", SubID: "sub-shared", Enable: true},
		{Email: "b@batch", ID: "aaaaaaaa-0000-0000-0000-000000000032", SubID: "sub-shared", Enable: true},
	}
	ibBatch := mkInbound(t, 22031, model.VLESS, clientsSettings(t, srcBatch))

	t.Run("attached_multi_inbound_rename_and_subid_rotation", func(t *testing.T) {
		const oldEmail, newEmail = "old-multi@x", "new-multi@x"
		const oldSub, newSub = "sub-multi-old", "sub-multi-new"
		const globalStamp = int64(1700000000123)
		if err := svc.SyncInbound(nil, ibMulti1.Id, srcMulti); err != nil {
			t.Fatal(err)
		}
		if err := svc.SyncInbound(nil, ibMulti2.Id, srcMulti); err != nil {
			t.Fatal(err)
		}

		for _, row := range []any{
			&xray.ClientTraffic{InboundId: ibMulti1.Id, Email: oldEmail, Enable: true, Up: 250, Down: 500},
			&model.InboundClientIps{ClientEmail: oldEmail, Ips: `[{"ip":"1.1.1.1","timestamp":1700000000}]`},
			&model.NodeClientTraffic{NodeId: 1, Email: oldEmail, Up: 100, Down: 200},
			&model.NodeClientTraffic{NodeId: 2, Email: oldEmail, Up: 150, Down: 300},
			&model.NodeClientTraffic{NodeId: 1, Email: newEmail, Up: 9, Down: 9},
			&model.ClientGlobalTraffic{MasterGuid: "m1", Email: oldEmail, Up: 500, Down: 900},
			&model.ClientGlobalTraffic{MasterGuid: "m1", Email: newEmail, Up: 1, Down: 1},
			&model.NodeClientIp{NodeGuid: "n1", Email: oldEmail, Ips: `[{"ip":"2.2.2.2","timestamp":1700000000}]`},
			&model.NodeClientIp{NodeGuid: "n1", Email: newEmail, Ips: `[]`},
			&model.ClientHwid{SubID: oldSub, HwidHash: "hw-multi"},
		} {
			if err := db.Create(row).Error; err != nil {
				t.Fatalf("seed %T: %v", row, err)
			}
		}
		if err := db.Model(&model.ClientGlobalTraffic{}).Where("email = ?", oldEmail).UpdateColumn("updated_at", globalStamp).Error; err != nil {
			t.Fatal(err)
		}

		rec := lookupClientRecord(t, oldEmail)
		upd := srcMulti[0]
		upd.Email = newEmail
		upd.SubID = newSub
		if _, err := svc.Update(inboundSvc, rec.Id, upd, 0); err != nil {
			t.Fatalf("Update: %v", err)
		}

		for _, check := range []struct {
			name  string
			model any
			col   string
		}{
			{"client_traffics", &xray.ClientTraffic{}, "email"},
			{"inbound_client_ips", &model.InboundClientIps{}, "client_email"},
			{"node_client_traffics", &model.NodeClientTraffic{}, "email"},
			{"client_global_traffics", &model.ClientGlobalTraffic{}, "email"},
			{"node_client_ips", &model.NodeClientIp{}, "email"},
		} {
			var oldCnt, newCnt int64
			if err := db.Model(check.model).Where(check.col+" = ?", oldEmail).Count(&oldCnt).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(check.model).Where(check.col+" = ?", newEmail).Count(&newCnt).Error; err != nil {
				t.Fatal(err)
			}
			if oldCnt != 0 || newCnt == 0 {
				t.Fatalf("%s counts after rename: old=%d new=%d", check.name, oldCnt, newCnt)
			}
		}

		var nodeRows []model.NodeClientTraffic
		if err := db.Where("email = ?", newEmail).Order("node_id").Find(&nodeRows).Error; err != nil {
			t.Fatal(err)
		}
		if len(nodeRows) != 2 || nodeRows[0].Up != 100 || nodeRows[1].Up != 150 {
			t.Fatalf("renamed multi-inbound node baselines = %+v, want 2 preserved rows (100, 150)", nodeRows)
		}
		var g model.ClientGlobalTraffic
		if err := db.Where("master_guid = ? AND email = ?", "m1", newEmail).First(&g).Error; err != nil {
			t.Fatalf("read renamed global traffic: %v", err)
		}
		if g.Up != 500 || g.UpdatedAt != globalStamp {
			t.Fatalf("renamed global row = %+v, want Up=500 UpdatedAt=%d", g, globalStamp)
		}
		var hwidCnt int64
		if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", oldSub).Count(&hwidCnt).Error; err != nil || hwidCnt != 0 {
			t.Fatalf("old sub_id hwid count = %d (err=%v), want 0", hwidCnt, err)
		}
	})

	t.Run("single_inbound_rename_moves_cluster_rows", func(t *testing.T) {
		const oldEmail, newEmail = "old-single@x", "new-single@x"
		if err := svc.SyncInbound(nil, ibSingle.Id, srcSingle); err != nil {
			t.Fatal(err)
		}
		for _, row := range []any{
			&xray.ClientTraffic{InboundId: ibSingle.Id, Email: oldEmail, Enable: true, Up: 40},
			&model.NodeClientTraffic{NodeId: 11, Email: oldEmail, Up: 40},
			&model.ClientGlobalTraffic{MasterGuid: "m11", Email: oldEmail, Up: 40},
			&model.NodeClientIp{NodeGuid: "n11", Email: oldEmail, Ips: `[{"ip":"5.5.5.5","timestamp":1700000000}]`},
		} {
			if err := db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}

		renamed := []model.Client{srcSingle[0]}
		renamed[0].Email = newEmail
		if _, err := svc.UpdateInboundClient(inboundSvc, &model.Inbound{Id: ibSingle.Id, Settings: clientsSettings(t, renamed)}, oldEmail); err != nil {
			t.Fatalf("UpdateInboundClient: %v", err)
		}
		for _, check := range []struct {
			name  string
			model any
		}{
			{"node_client_traffics", &model.NodeClientTraffic{}},
			{"client_global_traffics", &model.ClientGlobalTraffic{}},
			{"node_client_ips", &model.NodeClientIp{}},
		} {
			var oldCnt, newCnt int64
			if err := db.Model(check.model).Where("email = ?", oldEmail).Count(&oldCnt).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(check.model).Where("email = ?", newEmail).Count(&newCnt).Error; err != nil {
				t.Fatal(err)
			}
			if oldCnt != 0 || newCnt != 1 {
				t.Fatalf("%s counts after single-inbound rename: old=%d new=%d, want old=0 new=1", check.name, oldCnt, newCnt)
			}
		}
	})

	t.Run("no_inbound_rename_and_subid_rotation", func(t *testing.T) {
		const oldEmail, newEmail = "old-noib@x", "new-noib@x"
		const oldSub, newSub = "sub-noib-old", "sub-noib-new"
		rec := &model.ClientRecord{Email: oldEmail, UUID: "11111111-1111-1111-1111-111111111122", SubID: oldSub, TotalGB: 5, Enable: true}
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
		for _, row := range []any{
			&xray.ClientTraffic{InboundId: 99, Email: oldEmail, Enable: true, Up: 300, Down: 600, Total: 5},
			&model.InboundClientIps{ClientEmail: oldEmail, Ips: `[{"ip":"3.3.3.3","timestamp":1700000000}]`},
			&model.NodeClientTraffic{NodeId: 3, Email: oldEmail, Up: 300, Down: 600},
			&model.ClientGlobalTraffic{MasterGuid: "m2", Email: oldEmail, Up: 300, Down: 600},
			&model.NodeClientIp{NodeGuid: "n2", Email: oldEmail, Ips: `[{"ip":"4.4.4.4","timestamp":1700000000}]`},
			&model.ClientHwid{SubID: oldSub, HwidHash: "hw-noib"},
		} {
			if err := db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}

		upd := rec.ToClient()
		upd.Email = newEmail
		upd.SubID = newSub
		upd.TotalGB = 20
		if _, err := svc.Update(inboundSvc, rec.Id, *upd, 0); err != nil {
			t.Fatalf("Update no-inbound client: %v", err)
		}

		var stat xray.ClientTraffic
		if err := db.Where("email = ?", newEmail).First(&stat).Error; err != nil {
			t.Fatalf("expected renamed client_traffics row under %q: %v", newEmail, err)
		}
		if stat.Up != 300 || stat.Down != 600 || stat.Total != 20 {
			t.Fatalf("renamed no-inbound client_traffics = %+v, want Up=300 Down=600 Total=20", stat)
		}
		for _, check := range []struct {
			name  string
			model any
			col   string
		}{
			{"client_traffics", &xray.ClientTraffic{}, "email"},
			{"inbound_client_ips", &model.InboundClientIps{}, "client_email"},
			{"node_client_traffics", &model.NodeClientTraffic{}, "email"},
			{"client_global_traffics", &model.ClientGlobalTraffic{}, "email"},
			{"node_client_ips", &model.NodeClientIp{}, "email"},
		} {
			var oldCnt int64
			if err := db.Model(check.model).Where(check.col+" = ?", oldEmail).Count(&oldCnt).Error; err != nil || oldCnt != 0 {
				t.Fatalf("%s left %d rows under %q (err=%v)", check.name, oldCnt, oldEmail, err)
			}
		}
		var hwidCnt int64
		if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", oldSub).Count(&hwidCnt).Error; err != nil || hwidCnt != 0 {
			t.Fatalf("no-inbound old sub_id hwid count = %d (err=%v), want 0", hwidCnt, err)
		}
	})

	t.Run("batched_and_direct_subid_rotation_respects_shared_owners", func(t *testing.T) {
		if err := svc.SyncInbound(nil, ibBatch.Id, srcBatch); err != nil {
			t.Fatal(err)
		}
		for _, sub := range []string{"sub-shared", "sub-solo", "sub-solo-2"} {
			if err := db.Create(&model.ClientHwid{SubID: sub, HwidHash: "hw-" + sub}).Error; err != nil {
				t.Fatal(err)
			}
		}

		first := lookupClientRecord(t, "a@batch")
		upd := srcBatch[0]
		upd.SubID = "sub-solo"
		if _, err := svc.Update(inboundSvc, first.Id, upd, 0); err != nil {
			t.Fatalf("Update from shared subId: %v", err)
		}
		var sharedCnt int64
		if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", "sub-shared").Count(&sharedCnt).Error; err != nil || sharedCnt != 1 {
			t.Fatalf("shared subId hwid count = %d (err=%v), want 1", sharedCnt, err)
		}

		upd.SubID = "sub-solo-2"
		if _, err := svc.Update(inboundSvc, first.Id, upd, 0); err != nil {
			t.Fatalf("Update rotating unshared subId: %v", err)
		}
		var soloCnt int64
		if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", "sub-solo").Count(&soloCnt).Error; err != nil || soloCnt != 0 {
			t.Fatalf("rotated unshared subId hwid count = %d (err=%v), want 0", soloCnt, err)
		}

		direct := []model.Client{upd}
		direct[0].SubID = "sub-solo-3"
		if _, err := svc.UpdateInboundClient(inboundSvc, &model.Inbound{Id: ibBatch.Id, Settings: clientsSettings(t, direct)}, "a@batch"); err != nil {
			t.Fatalf("UpdateInboundClient subId rotation: %v", err)
		}
		var solo2Cnt int64
		if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", "sub-solo-2").Count(&solo2Cnt).Error; err != nil || solo2Cnt != 0 {
			t.Fatalf("direct UpdateInboundClient old subId hwid count = %d (err=%v), want 0", solo2Cnt, err)
		}
	})
}

func TestNodeSnapshotSubIDRotationReapsUnownedHwids(t *testing.T) {
	db, svc, snap, _ := cachedAliasFixture(t)
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "alias-client").Update("sub_id", "node-sub-old").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientHwid{SubID: "node-sub-old", HwidHash: "hw-node-old"}).Error; err != nil {
		t.Fatal(err)
	}
	snap.Inbounds[0].Settings = clientsSettings(t, []model.Client{{
		Email: "alias-client", ID: "11111111-1111-4111-8111-111111111111", SubID: "node-sub-new", Enable: true,
	}})
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatalf("SetRemoteTraffic: %v", err)
	}
	var cnt int64
	if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", "node-sub-old").Count(&cnt).Error; err != nil || cnt != 0 {
		t.Fatalf("node snapshot old subId hwid count = %d (err=%v), want 0", cnt, err)
	}
}

// namesOfClient lists every name the panel holds for its one client: record, usage row and inbound settings.
func namesOfClient(t *testing.T, inboundSvc *InboundService, inboundIDs ...int) []string {
	t.Helper()
	var names, usage []string
	db := database.GetDB()
	if err := db.Model(&model.ClientRecord{}).Pluck("email", &names).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Pluck("email", &usage).Error; err != nil {
		t.Fatal(err)
	}
	names = append(names, usage...)
	for _, id := range inboundIDs {
		inbound, err := inboundSvc.GetInbound(id)
		if err != nil {
			t.Fatal(err)
		}
		clients, err := inboundSvc.GetClients(inbound)
		if err != nil {
			t.Fatal(err)
		}
		for _, client := range clients {
			names = append(names, client.Email)
		}
	}
	return names
}

func TestRenameReachesEveryInboundOfTheClientOrNone(t *testing.T) {
	const refusedTag = `{"email":"robert","totalGB":5000,"adTag":"not-hex"}`
	for _, tc := range []struct {
		name, body string
		second     model.Protocol
		onlyFirst  bool
		wantName   string
		wantQuota  int64
		wantErr    string
	}{
		{"edit limited to one inbound", `{"email":"robert","totalGB":5000}`, model.VLESS, true, "robert", 5000, ""},
		{"only the case changes", `{"email":"Bob"}`, model.VLESS, true, "Bob", 1000, ""},
		{"a name one inbound refuses", `{"email":"bo:b"}`, model.MASQUE, false, "bob", 1000, `client email "bo:b" cannot contain ":"`},
		{"another field one inbound refuses", refusedTag, model.MTProto, false, "robert", 5000, "ad tag must be 32 hex characters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			svc, inboundSvc := &ClientService{}, &InboundService{}
			core := &recordingBatchRuntime{}
			useTestRuntimeManager(t).SetLocalRuntimeOverride(core)
			first := mkInbound(t, 22051, model.VLESS, `{"decryption":"none","clients":[]}`)
			second := mkInbound(t, 22052, tc.second, `{"decryption":"none","clients":[]}`)
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: "bob", SubID: "sub-bob", Enable: true, TotalGB: 1000},
				InboundIds: []int{first.Id, second.Id},
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := inboundSvc.AddTraffic(nil, []*xray.ClientTraffic{{Email: "bob", Up: 400, Down: 500}}); err != nil {
				t.Fatal(err)
			}
			core.resetCounts()

			var only []int
			if tc.onlyFirst {
				only = []int{first.Id}
			}
			_, err := svc.UpdateByEmailJSON(inboundSvc, "bob", []byte(tc.body), only...)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("update error = %v, want %q", err, tc.wantErr)
			}

			want := []string{tc.wantName, tc.wantName, tc.wantName, tc.wantName}
			if got := namesOfClient(t, inboundSvc, first.Id, second.Id); !slices.Equal(got, want) {
				t.Fatalf("names after the update = %q, want %q", got, want)
			}
			if got := lookupClientRecord(t, tc.wantName).TotalGB; got != tc.wantQuota {
				t.Errorf("quota = %d, want %d", got, tc.wantQuota)
			}
			if tc.onlyFirst && !slices.Equal(core.removedEmails, []string{"bob", "bob"}) {
				t.Errorf("the core dropped %q, want bob on both inbounds", core.removedEmails)
			}
			if tc.onlyFirst && !slices.Equal(core.addedEmails, []string{tc.wantName, tc.wantName}) {
				t.Errorf("the core got %q, want %s on both inbounds", core.addedEmails, tc.wantName)
			}

			// A save of the other inbound must find the client there, not make a second one.
			saved, err := inboundSvc.GetInbound(second.Id)
			if err != nil {
				t.Fatal(err)
			}
			saved.Remark = "saved again"
			if _, _, err := inboundSvc.UpdateInbound(saved); err != nil {
				t.Fatal(err)
			}
			if got := namesOfClient(t, inboundSvc, first.Id, second.Id); !slices.Equal(got, want) {
				t.Errorf("names after saving the other inbound = %q, want %q", got, want)
			}
			var usage xray.ClientTraffic
			if err := database.GetDB().Where("email = ?", tc.wantName).First(&usage).Error; err != nil {
				t.Fatal(err)
			}
			if usage.Up+usage.Down != 900 {
				t.Errorf("usage = %d, want 900", usage.Up+usage.Down)
			}
		})
	}
}
