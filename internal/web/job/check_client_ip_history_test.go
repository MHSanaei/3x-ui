package job

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestCheckClientIpJobRetainsHistoryWithoutBanningHistoricalIPs(t *testing.T) {
	setupIntegrationDB(t)
	db := database.GetDB()

	settingSvc := &service.SettingService{}
	all, err := settingSvc.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	limit := 5
	all.ClientIpHistoryLimit = &limit
	if err := settingSvc.UpdateAllSetting(all, service.SecretClears{}); err != nil {
		t.Fatalf("save clientIpHistoryLimit: %v", err)
	}

	seedInboundWithClient(t, "inbound-hist", "hist-client@example.com", 1)

	now := time.Now().Unix()
	staleBase := now - ipStaleAfterSeconds - 600
	seedEntries := []model.ClientIpEntry{
		{IP: "198.51.100.1", Timestamp: staleBase + 10},
		{IP: "198.51.100.2", Timestamp: staleBase + 20},
		{IP: "198.51.100.3", Timestamp: staleBase + 30},
		{IP: "198.51.100.4", Timestamp: staleBase + 40},
	}
	rawSeed, err := model.MarshalClientIpEntries(seedEntries)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.InboundClientIps{
		ClientEmail: "hist-client@example.com",
		Ips:         rawSeed,
	}).Error; err != nil {
		t.Fatal(err)
	}

	j := &CheckClientIpJob{}
	observed := map[string]map[string]int64{
		"hist-client@example.com": {
			"203.0.113.10": now,
		},
	}
	if triggered := j.processObserved(observed, true, true); triggered {
		t.Fatal("historical IPs must not trigger limit_ip bans")
	}

	var row model.InboundClientIps
	if err := db.Where("client_email = ?", "hist-client@example.com").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	var stored []model.ClientIpEntry
	if err := json.Unmarshal([]byte(row.Ips), &stored); err != nil {
		t.Fatalf("unmarshal stored ips: %v", err)
	}
	if len(stored) != 5 {
		t.Fatalf("stored count = %d (%+v), want 5 (4 historical + 1 live)", len(stored), stored)
	}

	// Adding a second new IP when limit is 5 evicts the oldest historical IP (.1).
	observed2 := map[string]map[string]int64{
		"hist-client@example.com": {
			"203.0.113.11": now + 1,
		},
	}
	if triggered := j.processObserved(observed2, false, true); triggered {
		t.Fatal("collection-only scan should not trigger ban")
	}
	if err := db.Where("client_email = ?", "hist-client@example.com").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	stored = nil
	if err := json.Unmarshal([]byte(row.Ips), &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 5 {
		t.Fatalf("stored count after 6th IP = %d (%+v), want 5", len(stored), stored)
	}
	for _, e := range stored {
		if e.IP == "198.51.100.1" {
			t.Fatalf("oldest historical IP 198.51.100.1 should have been evicted: %+v", stored)
		}
	}
}
