package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A client with a traffic reset period comes back on its reset day, so the
// purge must keep it the way it keeps auto-renew clients (#7634). The period
// is not carried on client_traffics — it lives on the client itself (#5497)
// or on its inbound — so the predicate has to reach those tables.
func TestDepletedClauseExcludesTrafficResetClients(t *testing.T) {
	if !strings.Contains(depletedClientsClause, "clients") || !strings.Contains(depletedClientsClause, "traffic_reset") {
		t.Fatalf("predicate ignores the client's traffic reset period: %q", depletedClientsClause)
	}
	if !strings.Contains(depletedClientsClause, "inbounds") {
		t.Fatalf("predicate ignores the inbound's traffic reset period: %q", depletedClientsClause)
	}
}

func TestDelDepletedKeepsTrafficResetClients(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	// dana has no reset schedule; erin resets monthly on her own (on an inbound
	// without a schedule); frank's inbound resets monthly. All sit past quota.
	source := []model.Client{
		{Email: "dana@x", ID: "44444444-4444-4444-4444-444444444444", SubID: "sd", Enable: true},
		{Email: "erin@x", ID: "55555555-5555-5555-5555-555555555555", SubID: "se", Enable: true, TrafficReset: "monthly"},
	}
	noReset := mkInbound(t, 7634, model.VLESS, clientsSettings(t, source))
	if err := svc.SyncInbound(nil, noReset.Id, source); err != nil {
		t.Fatalf("seed linkage: %v", err)
	}

	frank := model.Client{Email: "frank@x", ID: "66666666-6666-6666-6666-666666666666", SubID: "sf", Enable: true}
	monthly := mkInbound(t, 7635, model.VLESS, clientsSettings(t, []model.Client{frank}))
	if err := svc.SyncInbound(nil, monthly.Id, []model.Client{frank}); err != nil {
		t.Fatalf("seed linkage: %v", err)
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", monthly.Id).Update("traffic_reset", "monthly").Error; err != nil {
		t.Fatalf("set inbound reset: %v", err)
	}

	mkTraffic(t, noReset.Id, "dana@x", 60, 60, 100, 0, true)
	mkTraffic(t, noReset.Id, "erin@x", 60, 60, 100, 0, true)
	mkTraffic(t, monthly.Id, "frank@x", 60, 60, 100, 0, true)

	deleted, _, err := svc.DelDepleted(inboundSvc)
	if err != nil {
		t.Fatalf("DelDepleted: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected only the schedule-free client deleted, got %d", deleted)
	}
	for _, e := range []string{"erin@x", "frank@x"} {
		if _, err := svc.GetRecordByEmail(nil, e); err != nil {
			t.Fatalf("%s carries a traffic reset and must survive: %v", e, err)
		}
	}
	if _, err := svc.GetRecordByEmail(nil, "dana@x"); err == nil {
		t.Fatalf("dana has no reset schedule and should be deleted")
	}
}
