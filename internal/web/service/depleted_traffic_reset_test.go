package service

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func setInboundTrafficPolicy(t *testing.T, id int, reset string, preserve bool) {
	t.Helper()
	updates := map[string]any{"traffic_reset": reset, "preserve_client_traffic": preserve}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		t.Fatalf("set inbound traffic policy %d: %v", id, err)
	}
}

func TestDelDepletedKeepsTrafficResetClients(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}
	past := time.Now().Add(-time.Hour).UnixMilli()

	dana := model.Client{Email: "dana@x", ID: "44444444-4444-4444-4444-444444444444", SubID: "sd", Enable: true}
	erin := model.Client{Email: "erin@x", ID: "55555555-5555-5555-5555-555555555555", SubID: "se", Enable: true, TrafficReset: "monthly"}
	grace := model.Client{Email: "grace@x", ID: "77777777-7777-7777-7777-777777777777", SubID: "sg", Enable: true}
	ivan := model.Client{Email: "ivan@x", ID: "99999999-9999-9999-9999-999999999999", SubID: "si", Enable: true, TrafficReset: "monthly"}

	noResetClients := []model.Client{dana, erin, grace, ivan}
	noReset := mkInbound(t, 7634, model.VLESS, clientsSettings(t, noResetClients))
	if err := svc.SyncInbound(nil, noReset.Id, noResetClients); err != nil {
		t.Fatalf("seed noReset linkage: %v", err)
	}
	setInboundTrafficPolicy(t, noReset.Id, "never", false)

	frank := model.Client{Email: "frank@x", ID: "66666666-6666-6666-6666-666666666666", SubID: "sf", Enable: true}
	judy := model.Client{Email: "judy@x", ID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", SubID: "sj", Enable: true}
	monthlyClients := []model.Client{frank, grace, judy}
	monthly := mkInbound(t, 7635, model.VLESS, clientsSettings(t, monthlyClients))
	if err := svc.SyncInbound(nil, monthly.Id, monthlyClients); err != nil {
		t.Fatalf("seed monthly linkage: %v", err)
	}
	setInboundTrafficPolicy(t, monthly.Id, "monthly", false)

	helen := model.Client{Email: "helen@x", ID: "88888888-8888-8888-8888-888888888888", SubID: "sh", Enable: true}
	preserve := mkInbound(t, 7636, model.VLESS, clientsSettings(t, []model.Client{helen}))
	if err := svc.SyncInbound(nil, preserve.Id, []model.Client{helen}); err != nil {
		t.Fatalf("seed preserve linkage: %v", err)
	}
	setInboundTrafficPolicy(t, preserve.Id, "monthly", true)

	mkTraffic(t, noReset.Id, "dana@x", 60, 60, 100, 0, true)
	mkTraffic(t, noReset.Id, "erin@x", 60, 60, 100, 0, true)
	mkTraffic(t, noReset.Id, "grace@x", 60, 60, 100, 0, true)
	mkTraffic(t, noReset.Id, "ivan@x", 60, 60, 100, past, true)
	mkTraffic(t, monthly.Id, "frank@x", 60, 60, 100, 0, true)
	mkTraffic(t, monthly.Id, "judy@x", 10, 10, 100, past, true)
	mkTraffic(t, preserve.Id, "helen@x", 60, 60, 100, 0, true)

	deleted, _, err := svc.DelDepleted(inboundSvc)
	if err != nil {
		t.Fatalf("DelDepleted: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("expected 4 deleted depleted clients, got %d", deleted)
	}
	for _, e := range []string{"erin@x", "frank@x", "grace@x"} {
		if _, err := svc.GetRecordByEmail(nil, e); err != nil {
			t.Fatalf("%s carries a traffic reset and must survive: %v", e, err)
		}
	}
	for _, e := range []string{"dana@x", "helen@x", "ivan@x", "judy@x"} {
		if _, err := svc.GetRecordByEmail(nil, e); err == nil {
			t.Fatalf("%s must be deleted", e)
		}
	}
}

func TestDelDepletedClientsKeepsMultiInboundTrafficResetClient(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	dana := model.Client{Email: "dana@x", ID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", SubID: "sd", Enable: true}
	grace := model.Client{Email: "grace@x", ID: "cccccccc-cccc-cccc-cccc-cccccccccccc", SubID: "sg", Enable: true}

	noResetClients := []model.Client{dana, grace}
	noReset := mkInbound(t, 7637, model.VLESS, clientsSettings(t, noResetClients))
	if err := svc.SyncInbound(nil, noReset.Id, noResetClients); err != nil {
		t.Fatalf("seed noReset linkage: %v", err)
	}
	setInboundTrafficPolicy(t, noReset.Id, "never", false)

	monthly := mkInbound(t, 7638, model.VLESS, clientsSettings(t, []model.Client{grace}))
	if err := svc.SyncInbound(nil, monthly.Id, []model.Client{grace}); err != nil {
		t.Fatalf("seed monthly linkage: %v", err)
	}
	setInboundTrafficPolicy(t, monthly.Id, "monthly", false)

	mkTraffic(t, noReset.Id, "dana@x", 60, 60, 100, 0, true)
	mkTraffic(t, noReset.Id, "grace@x", 60, 60, 100, 0, true)

	if err := inboundSvc.DelDepletedClients(-1); err != nil {
		t.Fatalf("DelDepletedClients: %v", err)
	}
	if _, err := svc.GetRecordByEmail(nil, "grace@x"); err != nil {
		t.Fatalf("grace is protected by the monthly inbound and must survive: %v", err)
	}
	var graceRows, danaRows int64
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "grace@x").Count(&graceRows).Error; err != nil {
		t.Fatalf("count grace traffic: %v", err)
	}
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "dana@x").Count(&danaRows).Error; err != nil {
		t.Fatalf("count dana traffic: %v", err)
	}
	if graceRows != 1 {
		t.Fatalf("grace traffic row must survive, got %d rows", graceRows)
	}
	if danaRows != 0 {
		t.Fatalf("dana has no reset schedule and her traffic row should be removed, got %d rows", danaRows)
	}
}
