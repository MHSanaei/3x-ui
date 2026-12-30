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
			Select("id, inbound_id, email, enable, up, down, total, expiry_time, reset, reset_day, reset_weekday, reset_max, reset_count, counter_epoch, last_online").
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

func TestMasterSnapshotClientVersionsMatchesLegacyExists(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "master-client-versions-equiv.db"))

	nodeA, nodeB, nodeEmpty := 11, 12, 99
	ibLocal := model.Inbound{UserId: 1, Tag: "local", Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true}
	ibA1 := model.Inbound{UserId: 1, NodeID: &nodeA, Tag: "a-1", Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true}
	ibA2 := model.Inbound{UserId: 1, NodeID: &nodeA, Tag: "a-2", Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true}
	ibBActive := model.Inbound{UserId: 1, NodeID: &nodeB, Tag: "b-active", Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true}
	ibBDisabled := model.Inbound{UserId: 1, NodeID: &nodeB, Tag: "b-disabled", Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: false}
	ibGone := model.Inbound{UserId: 1, NodeID: &nodeB, Tag: "b-gone", Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true}
	for _, ib := range []*model.Inbound{&ibLocal, &ibA1, &ibA2, &ibBActive, &ibBDisabled, &ibGone} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}

	cSameSingle := model.ClientRecord{Email: "same-single@example.test", UUID: "u1", Enable: true}
	cSameMulti := model.ClientRecord{Email: "same-multi@example.test", UUID: "u2", Enable: true}
	cWithLocal := model.ClientRecord{Email: "with-local@example.test", UUID: "u3", Enable: true}
	cWithOther := model.ClientRecord{Email: "with-other@example.test", UUID: "u4", Enable: true}
	cWithDisabled := model.ClientRecord{Email: "with-disabled@example.test", UUID: "u5", Enable: true}
	cWithDangling := model.ClientRecord{Email: "with-dangling@example.test", UUID: "u6", Enable: true}
	cOutsideOnly := model.ClientRecord{Email: "outside-only@example.test", UUID: "u7", Enable: true}
	for _, c := range []*model.ClientRecord{&cSameSingle, &cSameMulti, &cWithLocal, &cWithOther, &cWithDisabled, &cWithDangling, &cOutsideOnly} {
		if err := db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}

	for _, link := range []model.ClientInbound{
		{InboundId: ibA1.Id, ClientId: cSameSingle.Id},
		{InboundId: ibA1.Id, ClientId: cSameMulti.Id},
		{InboundId: ibA2.Id, ClientId: cSameMulti.Id},
		{InboundId: ibA1.Id, ClientId: cWithLocal.Id},
		{InboundId: ibLocal.Id, ClientId: cWithLocal.Id},
		{InboundId: ibA1.Id, ClientId: cWithOther.Id},
		{InboundId: ibBActive.Id, ClientId: cWithOther.Id},
		{InboundId: ibA1.Id, ClientId: cWithDisabled.Id},
		{InboundId: ibBDisabled.Id, ClientId: cWithDisabled.Id},
		{InboundId: ibA1.Id, ClientId: cWithDangling.Id},
		{InboundId: ibGone.Id, ClientId: cWithDangling.Id},
		{InboundId: ibBActive.Id, ClientId: cOutsideOnly.Id},
	} {
		if err := db.Create(&link).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Remove ibGone directly so cWithDangling retains a dangling client_inbounds row.
	if err := db.Exec("DELETE FROM inbounds WHERE id = ?", ibGone.Id).Error; err != nil {
		t.Fatal(err)
	}

	compare := func(label string, targetNode int) []snapshotClientVersion {
		t.Helper()
		got, err := masterSnapshotClientVersions(db, targetNode)
		if err != nil {
			t.Fatalf("%s masterSnapshotClientVersions: %v", label, err)
		}
		var want []snapshotClientVersion
		if err := db.Raw(`SELECT c.id AS client_id, c.snapshot_revision, EXISTS (
			SELECT 1 FROM client_inbounds other
			JOIN inbounds host ON host.id = other.inbound_id
			WHERE other.client_id = c.id AND (host.node_id IS NULL OR host.node_id <> ?)
		) AS elsewhere
		FROM (
			SELECT DISTINCT ci.client_id FROM client_inbounds ci
			JOIN inbounds ib ON ib.id = ci.inbound_id WHERE ib.node_id = ?
		) attached JOIN clients c ON c.id = attached.client_id
		ORDER BY c.id`, targetNode, targetNode).Scan(&want).Error; err != nil {
			t.Fatalf("%s legacy query: %v", label, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s mismatch:\ngot  %+v\nwant %+v", label, got, want)
		}
		return got
	}

	rowsA := compare("nodeA", nodeA)
	byID := make(map[int]bool, len(rowsA))
	for _, r := range rowsA {
		byID[r.ClientID] = r.Elsewhere
	}
	if len(rowsA) != 6 {
		t.Fatalf("nodeA count = %d, want 6 (%+v)", len(rowsA), rowsA)
	}
	if byID[cSameSingle.Id] || byID[cSameMulti.Id] || byID[cWithDangling.Id] {
		t.Fatalf("expected elsewhere=false for same-node/dangling clients: %+v", byID)
	}
	if !byID[cWithLocal.Id] || !byID[cWithOther.Id] || !byID[cWithDisabled.Id] {
		t.Fatalf("expected elsewhere=true for local/other/disabled outside links: %+v", byID)
	}
	if _, found := byID[cOutsideOnly.Id]; found {
		t.Fatal("outside-only client must not appear in target node versions")
	}

	compare("nodeB", nodeB)
	if empty := compare("nodeEmpty", nodeEmpty); len(empty) != 0 {
		t.Fatalf("nodeEmpty expected 0 rows, got %+v", empty)
	}

	// Zero outside inbounds: all remaining inbounds belong to nodeA (empty ARRAY case on Postgres).
	if err := db.Exec("DELETE FROM inbounds WHERE node_id IS NULL OR node_id <> ?", nodeA).Error; err != nil {
		t.Fatal(err)
	}
	allLocal := compare("nodeA-no-outside", nodeA)
	for _, r := range allLocal {
		if r.Elsewhere {
			t.Fatalf("expected elsewhere=false when no outside inbound exists: %+v", allLocal)
		}
	}
}
