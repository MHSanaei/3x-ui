package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
)

func TestInboundSummarySQLPreservesMembershipEnable(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	members := make([]inboundsummary.Membership, 414)
	clients := make([]model.ClientRecord, len(members))
	for i := range members {
		email := fmt.Sprintf("summary-override-%d@example.test", i)
		members[i] = inboundsummary.Membership{Email: strings.ToUpper(email), Enabled: i < 392}
		clients[i] = model.ClientRecord{Email: email, Enable: i == 0 || i >= 392}
	}
	raw, err := json.Marshal(map[string]any{"clients": members})
	if err != nil {
		t.Fatal(err)
	}
	ib := model.Inbound{UserId: 1, Tag: "enable-overrides", Protocol: model.VLESS, Enable: true, Settings: string(raw)}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInBatches(&clients, 50).Error; err != nil {
		t.Fatal(err)
	}
	links := make([]model.ClientInbound, len(clients))
	for i, client := range clients {
		links[i] = model.ClientInbound{InboundId: ib.Id, ClientId: client.Id}
	}
	if err := db.CreateInBatches(&links, 100).Error; err != nil {
		t.Fatal(err)
	}
	var settingsReads int
	if err := db.Callback().Query().After("gorm:query").Register("test:summary_full_settings", func(tx *gorm.DB) {
		sql := tx.Statement.SQL.String()
		if tx.Statement.Table == "inbounds" && (strings.HasPrefix(sql, "SELECT *") || len(tx.Statement.Selects) == 1 && tx.Statement.Selects[0] == "settings") {
			settingsReads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := (&InboundService{}).GetInboundSummaries(t.Context(), 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("summary rows=%v err=%v", rows, err)
	}
	if want := inboundsummary.Rollup(true, members, nil, rows[0].ObservedAt, 0, 0); rows[0].Counts != want {
		t.Fatalf("counts = %+v, want %+v", rows[0].Counts, want)
	}
	if settingsReads != 0 {
		t.Fatalf("trusted summary loaded full Settings %d times", settingsReads)
	}
}

func TestInboundSummarySQLUsesLegacyOnlyForUntrustedRoster(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	canonical := model.ClientRecord{Email: "same@example.test", Enable: true}
	if err := db.Create(&canonical).Error; err != nil {
		t.Fatal(err)
	}
	fixtures := []struct {
		tag      string
		settings string
		link     bool
	}{
		{"trusted", `{"clients":[{"email":"same@example.test","enable":true}]}`, true},
		{"different_identity", `{"clients":[{"email":"other@example.test","enable":true}]}`, true},
		{"duplicates", `{"clients":[{"email":"same@example.test","enable":true},{"email":"SAME@example.test","enable":false}]}`, true},
		{"missing_link", `{"clients":[{"email":"same@example.test","enable":true}]}`, false},
		{"blank_email", `{"clients":[{"email":"","enable":false}]}`, false},
		{"odd_types", `{"clients":[null,42,{"email":"abc","enable":"false"}]}`, false},
		{"malformed", `{broken`, false},
		{"escaped_key", `{"clien\u0074s":[{"email":"same@example.test","enable":true}]}`, false},
		{"unicode", `{"clients":[{"email":"K@example.test","enable":true}]}`, false},
	}
	ids := make(map[int]inboundsummary.Counts, len(fixtures))
	for _, f := range fixtures {
		ib := model.Inbound{UserId: 1, Tag: f.tag, Protocol: model.VLESS, Enable: true, Settings: f.settings}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		if f.link {
			if err := db.Create(&model.ClientInbound{InboundId: ib.Id, ClientId: canonical.Id}).Error; err != nil {
				t.Fatal(err)
			}
		}
		ids[ib.Id] = inboundsummary.Rollup(true, inboundSummaryMemberships(slimSettingsClients(f.settings)), nil, 0, 0, 0)
	}
	var legacyReads int
	if err := db.Callback().Query().After("gorm:query").Register("test:summary_legacy_settings", func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" && len(tx.Statement.Selects) == 1 && tx.Statement.Selects[0] == "settings" {
			legacyReads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := (&InboundService{}).GetInboundSummaries(t.Context(), 1)
	if err != nil || len(rows) != len(fixtures) {
		t.Fatalf("summary rows=%d err=%v", len(rows), err)
	}
	if legacyReads != len(fixtures)-1 {
		t.Fatalf("legacy tried %d inbounds, want %d", legacyReads, len(fixtures)-1)
	}
	for _, row := range rows {
		if row.Counts != ids[row.ID] {
			t.Errorf("inbound %d: got %+v want %+v", row.ID, row.Counts, ids[row.ID])
		}
	}
}
