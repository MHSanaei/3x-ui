package service

import (
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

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
	if err := db.Create(&xray.ClientTraffic{Email: client.Email, InboundId: ib.Id, Enable: true}).Error; err != nil {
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
	if err := db.Exec("UPDATE client_inbounds SET flow_override = ? WHERE inbound_id = ? AND client_id = ?", "xtls-rprx-vision", ib.Id, client.Id).Error; err != nil {
		t.Fatal(err)
	}
	changed, err := nodeTrafficSnapshot(db, 1, warm.Revision, "serving")
	if err != nil || changed.Structure == nil || changed.Revision == warm.Revision {
		t.Fatalf("link edit not invalidated: %v", err)
	}
	if err := db.Exec("DELETE FROM inbound_membership_revisions WHERE inbound_id = ?", ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	log.statements = nil
	fallback, err := nodeTrafficSnapshot(measured, 1, changed.Revision, "serving")
	if err != nil || fallback.Structure == nil || fallback.Revision == changed.Revision {
		t.Fatalf("missing token not invalidated: %v", err)
	}
	found := false
	for _, q := range log.statements {
		if strings.Contains(strings.ToLower(q), "ci.*, c.snapshot_revision") {
			found = true
		}
	}
	if !found {
		t.Fatal("missing token did not use full projection")
	}
	again, err := nodeTrafficSnapshot(db, 1, fallback.Revision, "serving")
	if err != nil || again.Structure != nil || again.Revision != fallback.Revision {
		t.Fatalf("unchanged fallback: %v", err)
	}
}
