package service

import (
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inbounddetails"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestVirtualInboundListUsesLinkedClients(t *testing.T) {
	initInboundFeaturesTestDB(t)
	db := database.GetDB()
	inbound := &model.Inbound{
		UserId: 1, Enable: true, Tag: "vpn-openvpn-count", Protocol: model.OpenVPN, Port: 1194,
		Settings: `{"transport":"udp","clients":[{"email":"stale@example.test","enable":true}]}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	client := &model.ClientRecord{Email: "vpn-client@example.test", SubID: "vpn-sub", Password: "pass", Enable: true, Comment: "VPN user"}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatalf("link client: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: client.Email, InboundId: 0, Up: 100, Total: 100}).Error; err != nil {
		t.Fatalf("create usage row: %v", err)
	}

	slim, err := (&InboundService{}).GetInboundsSlim(1)
	if err != nil || len(slim) != 1 {
		t.Fatalf("GetInboundsSlim = %v, %v", slim, err)
	}
	var settings struct {
		Clients []struct {
			Email   string `json:"email"`
			Enable  bool   `json:"enable"`
			Comment string `json:"comment"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(slim[0].Settings), &settings); err != nil {
		t.Fatalf("slim settings: %v", err)
	}
	if len(settings.Clients) != 1 || settings.Clients[0].Email != client.Email || !settings.Clients[0].Enable || settings.Clients[0].Comment != client.Comment {
		t.Fatalf("slim clients = %+v, want the linked client only", settings.Clients)
	}
	if len(slim[0].ClientStats) != 1 || slim[0].ClientStats[0].Email != client.Email {
		t.Fatalf("slim stats = %+v", slim[0].ClientStats)
	}

	summary, err := (&InboundService{}).GetInboundSummaries(t.Context(), 1)
	if err != nil || len(summary) != 1 {
		t.Fatalf("GetInboundSummaries = %v, %v", summary, err)
	}
	if summary[0].Counts.Total != 1 || summary[0].Counts.Depleted != 1 || summary[0].Counts.Active != 0 {
		t.Fatalf("summary counts = %+v, want one depleted client", summary[0].Counts)
	}

	depletedQuery, err := inbounddetails.Parse("depleted", "1", "50", "")
	if err != nil {
		t.Fatal(err)
	}
	badge, err := (&InboundService{}).GetInboundBadgeClients(t.Context(), 1, inbound.Id, depletedQuery)
	if err != nil {
		t.Fatalf("GetInboundBadgeClients: %v", err)
	}
	if !badge.Available || badge.Total != 1 || len(badge.Items) != 1 || badge.Items[0].Email != client.Email {
		t.Fatalf("badge = %+v, want the linked client", badge)
	}
}
