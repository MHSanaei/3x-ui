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

func TestInboundSummaryPreservesMembershipEnable(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	members := make([]inboundsummary.Membership, 414)
	clients := make([]model.ClientRecord, len(members))
	recordEnabled := func(i int) bool { return i == 0 || i >= 392 }
	for i := range members {
		email := fmt.Sprintf("summary-override-%d@example.test", i)
		members[i] = inboundsummary.Membership{Email: strings.ToUpper(email), Enabled: i < 392}
		clients[i] = model.ClientRecord{Email: email, Enable: recordEnabled(i)}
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
	// gorm's default:true stores an explicit false as true (#6478), so the disabled rows are restated.
	var disabledIDs []int
	for i, client := range clients {
		if !recordEnabled(i) {
			disabledIDs = append(disabledIDs, client.Id)
		}
	}
	if err := db.Model(&model.ClientRecord{}).Where("id IN ?", disabledIDs).UpdateColumn("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	var disabledRecords int64
	if err := db.Model(&model.ClientRecord{}).Where("enable = ?", false).Count(&disabledRecords).Error; err != nil {
		t.Fatal(err)
	}
	if disabledRecords != 391 {
		t.Fatalf("stored %d disabled client records, want the 391 that disagree with their membership", disabledRecords)
	}
	links := make([]model.ClientInbound, len(clients))
	for i, client := range clients {
		links[i] = model.ClientInbound{InboundId: ib.Id, ClientId: client.Id}
	}
	if err := db.CreateInBatches(&links, 100).Error; err != nil {
		t.Fatal(err)
	}
	rows, err := (&InboundService{}).GetInboundSummaries(t.Context(), 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("summary rows=%v err=%v", rows, err)
	}
	if want := (inboundsummary.Counts{Total: 414, Active: 392, Disabled: 22}); rows[0].Counts != want {
		t.Fatalf("counts = %+v, want %+v", rows[0].Counts, want)
	}
}

func TestInboundSummaryPreservesLegacySettings(t *testing.T) {
	initInboundSummaryTestDB(t)
	db := database.GetDB()
	canonical := model.ClientRecord{Email: "same@example.test", Enable: true}
	if err := db.Create(&canonical).Error; err != nil {
		t.Fatal(err)
	}
	fixtures := []struct {
		inbound model.Inbound
		link    bool
		counts  inboundsummary.Counts
		network string
		udp     bool
	}{
		{inbound: summaryFixture("trusted", `{"clients":[{"email":"same@example.test","enable":true}]}`), link: true, counts: inboundsummary.Counts{Total: 1, Active: 1}},
		{inbound: summaryFixture("different_identity", `{"clients":[{"email":"other@example.test","enable":true}]}`), link: true, counts: inboundsummary.Counts{Total: 1, Active: 1}},
		{inbound: summaryFixture("duplicates", `{"clients":[{"email":"same@example.test","enable":true},{"email":"SAME@example.test","enable":false}]}`), link: true, counts: inboundsummary.Counts{Total: 2, Active: 1, Disabled: 1}},
		{inbound: summaryFixture("missing_link", `{"clients":[{"email":"same@example.test","enable":true}]}`), counts: inboundsummary.Counts{Total: 1, Active: 1}},
		{inbound: summaryFixture("blank_email", `{"clients":[{"email":"","enable":false}]}`), counts: inboundsummary.Counts{Total: 1}},
		{inbound: summaryFixture("odd_types", `{"clients":[null,42,{"email":"abc","enable":"false"}]}`), counts: inboundsummary.Counts{Total: 1, Active: 1}},
		{inbound: summaryFixture("malformed", `{broken`)},
		{inbound: summaryFixture("escaped_key", `{"clien\u0074s":[{"email":"same@example.test","enable":true}]}`), counts: inboundsummary.Counts{Total: 1, Active: 1}},
		{inbound: summaryFixture("unicode", `{"clients":[{"email":"\u212a@example.test","enable":true}]}`), counts: inboundsummary.Counts{Total: 1, Active: 1}},
		{inbound: model.Inbound{UserId: 1, Tag: "mixed", Protocol: model.Mixed, Settings: `{"udp":true,"udp":null}`}, udp: true},
		{inbound: model.Inbound{UserId: 1, Tag: "tunnel", Protocol: model.Tunnel, Settings: `{"allowedNetwork":"tcp","allowedNetwork":null}`}, network: "tcp"},
	}
	for i := range fixtures {
		f := &fixtures[i]
		if err := db.Create(&f.inbound).Error; err != nil {
			t.Fatal(err)
		}
		if f.link {
			if err := db.Create(&model.ClientInbound{InboundId: f.inbound.Id, ClientId: canonical.Id}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	var fullReads int
	if err := db.Callback().Query().Before("gorm:query").Register("test:summary_batched_settings", func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" && len(tx.Statement.Omits) == 0 {
			fullReads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	for _, run := range []struct {
		name      string
		fullReads int
	}{{"cold", 1}, {"warm", 0}} {
		t.Run(run.name, func(t *testing.T) {
			fullReads = 0
			rows, err := svc.GetInboundSummaries(t.Context(), 1)
			if err != nil || len(rows) != len(fixtures) {
				t.Fatalf("summary rows=%d err=%v", len(rows), err)
			}
			if fullReads != run.fullReads {
				t.Errorf("full Settings queries = %d, want %d", fullReads, run.fullReads)
			}
			for i, row := range rows {
				f := fixtures[i]
				if row.ID != f.inbound.Id || row.Counts != f.counts || row.Network != f.network || row.UDPSupported != f.udp {
					t.Errorf("%s: summary = %+v, want id=%d counts=%+v network=%q udp=%t",
						f.inbound.Tag, row, f.inbound.Id, f.counts, f.network, f.udp)
				}
			}
		})
	}
}

func summaryFixture(tag, settings string) model.Inbound {
	return model.Inbound{UserId: 1, Tag: tag, Protocol: model.VLESS, Enable: true, Settings: settings}
}
