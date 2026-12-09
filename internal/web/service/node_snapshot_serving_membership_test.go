package service

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestServingSnapshotReusesStructureAcrossLifecycleChanges(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "serving-lifecycle.db"))
	ib := model.Inbound{UserId: 1, Tag: "lifecycle", Protocol: model.VLESS, Settings: `{"clients":[{"email":"shared","id":"uuid","custom":{"preserved":true}}]}`}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	client := model.ClientRecord{Email: "shared", UUID: "uuid", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{InboundId: ib.Id, ClientId: client.Id}).Error; err != nil {
		t.Fatal(err)
	}
	stats := xray.ClientTraffic{InboundId: ib.Id, Email: client.Email, Enable: true, Up: 12}
	if err := db.Create(&stats).Error; err != nil {
		t.Fatal(err)
	}
	opts := nodeSnapshotOptions{knownStructureRevision: "0", omitLastOnline: true}
	first, err := nodeTrafficSnapshot(db, 1, "", "serving", opts)
	if err != nil || first.Structure == nil || first.StructureRevision == "" || first.Structure.Inbounds[0].Settings != ib.Settings {
		t.Fatalf("cold snapshot: %v", err)
	}
	opts.knownStructureRevision = first.StructureRevision
	if err := db.Model(&stats).Updates(map[string]any{"enable": false, "reset_count": 2, "up": 31}).Error; err != nil {
		t.Fatal(err)
	}
	log := &snapshotReadLog{Interface: logger.Discard}
	measured := db.Session(&gorm.Session{Logger: log})
	warm, err := nodeTrafficSnapshot(measured, 1, first.Revision, "serving", opts)
	if err != nil || warm.Structure != nil || warm.Revision == first.Revision || warm.StructureRevision != first.StructureRevision ||
		len(warm.Clients) != 1 || warm.Clients[0].Enable || warm.Clients[0].ResetCount != 2 || warm.Clients[0].Up != 31 {
		t.Fatalf("lifecycle snapshot: %+v, %v", warm, err)
	}
	for _, q := range log.statements {
		if strings.Contains(strings.ToLower(q), "settings") || strings.Contains(q, "SELECT ci.inbound_id, c.email") {
			t.Fatal("lifecycle-only poll materialized structure")
		}
	}
	legacy, err := nodeTrafficSnapshot(db, 1, first.Revision, "serving")
	if err != nil || legacy.Structure == nil || legacy.StructureRevision != "" || legacy.Revision != warm.Revision ||
		!reflect.DeepEqual(legacy.Clients, warm.Clients) {
		t.Fatalf("legacy snapshot: %v", err)
	}
	// A change in the counter roster, the peer or the configured membership
	// requires the full structure even when the caller has a valid old token.
	if err := db.Model(&stats).Update("email", "reassigned").Error; err != nil {
		t.Fatal(err)
	}
	roster, err := nodeTrafficSnapshot(db, 1, warm.Revision, "serving", opts)
	if err != nil || roster.Structure == nil || roster.StructureRevision == opts.knownStructureRevision {
		t.Fatalf("counter roster change: %v", err)
	}
	opts.knownStructureRevision = roster.StructureRevision
	other, err := nodeTrafficSnapshot(db, 1, roster.Revision, "other", opts)
	if err != nil || other.Structure == nil || other.StructureRevision == opts.knownStructureRevision {
		t.Fatalf("peer identity change: %v", err)
	}
	if err := db.Where("inbound_id = ? AND client_id = ?", ib.Id, client.Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	detached, err := nodeTrafficSnapshot(db, 1, roster.Revision, "serving", opts)
	if err != nil || detached.Structure == nil || len(detached.Structure.Attachments) != 0 {
		t.Fatalf("membership removal: %v", err)
	}
}

func TestServingSnapshotMembershipTokensAndFallback(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "serving-membership.db"))
	ib := model.Inbound{UserId: 1, Tag: "serving-token", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[{"email":"serving-client","id":"uuid","enable":true}]}`}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	client := model.ClientRecord{Email: "serving-client", UUID: "uuid", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	link := model.ClientInbound{InboundId: ib.Id, ClientId: client.Id}
	if err := db.Create(&link).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: client.Email, InboundId: ib.Id, Enable: true, LastOnline: 17}).Error; err != nil {
		t.Fatal(err)
	}
	first, err := nodeTrafficSnapshot(db, 1, "", "serving")
	if err != nil || first.Structure == nil {
		t.Fatalf("initial structure: %v", err)
	}
	log := &snapshotReadLog{Interface: logger.Discard}
	measured := db.Session(&gorm.Session{Logger: log})
	warm, err := nodeTrafficSnapshot(measured, 1, first.Revision, "serving")
	if err != nil || warm.Structure != nil || warm.Revision != first.Revision {
		t.Fatalf("warm structure: %v", err)
	}
	for _, q := range log.statements {
		if strings.Contains(strings.ToLower(q), "ci.*, c.snapshot_revision") {
			t.Fatalf("trusted tokens performed full membership projection: %s", q)
		}
	}
	log.statements = nil
	compact, err := nodeTrafficSnapshot(measured, 1, first.Revision, "serving", nodeSnapshotOptions{omitLastOnline: true})
	if err != nil || compact.Structure != nil || compact.Revision != first.Revision ||
		!reflect.DeepEqual(compact.Clients, warm.Clients) ||
		!reflect.DeepEqual(compact.InboundTraffic, warm.InboundTraffic) ||
		warm.LastOnlineMap[client.Email] != 17 || compact.LastOnlineMap != nil {
		t.Fatalf("lean response lost counter or revision semantics: %+v, %v", compact, err)
	}
	for _, q := range log.statements {
		if strings.Contains(strings.ToLower(q), "select email, last_online") {
			t.Fatalf("negotiated snapshot loaded a redundant last-online map: %s", q)
		}
	}
	if err := db.Exec("UPDATE client_inbounds SET flow_override = ? WHERE inbound_id = ? AND client_id = ?", "xtls-rprx-vision", ib.Id, client.Id).Error; err != nil {
		t.Fatal(err)
	}
	changed, err := nodeTrafficSnapshot(db, 1, warm.Revision, "serving")
	if err != nil || changed.Structure == nil || changed.Revision == warm.Revision {
		t.Fatalf("link edit not invalidated: %v", err)
	}
	for _, tc := range []struct {
		name, mutation string
	}{
		{"missing", "DELETE FROM inbound_membership_revisions WHERE inbound_id = ?"},
		{"malformed", "INSERT INTO inbound_membership_revisions (inbound_id, revision) VALUES (?, '0123456789abcdef0123456789abcdez')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Exec(tc.mutation, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			log.statements = nil
			fallback, err := nodeTrafficSnapshot(measured, 1, changed.Revision, "serving")
			if err != nil || fallback.Structure == nil || fallback.Revision == changed.Revision {
				t.Fatalf("untrusted token did not invalidate: %v", err)
			}
			found := false
			for _, q := range log.statements {
				found = found || strings.Contains(strings.ToLower(q), "ci.*, c.snapshot_revision")
			}
			if !found {
				t.Fatal("untrusted token did not use full projection")
			}
			again, err := nodeTrafficSnapshot(db, 1, fallback.Revision, "serving")
			if err != nil || again.Structure != nil || again.Revision != fallback.Revision {
				t.Fatalf("unchanged fallback: %v", err)
			}
		})
	}
}
