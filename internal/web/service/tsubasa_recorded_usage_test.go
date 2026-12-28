package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestTsubasaRecordedUsageIsLocalAndHistoryIsScoped(t *testing.T) {
	f := newQuotaFixture(t)
	a := f.clients[0]
	for _, row := range []any{
		&model.ClientGlobalTraffic{MasterGuid: "stale-master-fixture", Email: a.Email, Up: 999, Down: 999},
		&model.NodeClientTraffic{NodeId: 999, Email: a.Email, Up: 123, Down: 456},
		&model.ClientTrafficWindow{Email: a.Email, Up: 3, Down: 4, At: 1, Reason: trafficWindowReset},
		&model.ClientChangeLog{Email: a.Email, Field: "dataLimit", OldValue: "0", NewValue: "100"},
		&model.ClientChangeLog{Email: a.Email, Field: "subId", OldValue: "old-token-fixture", NewValue: "new-token-fixture"},
	} {
		if err := f.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	traffic, local, err := TsubasaRecordedTrafficByEmail(a.Email)
	if err != nil || !local || traffic == nil || traffic.Up != 10 || traffic.Down != 20 || !traffic.Enable {
		t.Fatalf("local sampled usage replaced by unrelated overlay: %v", err)
	}
	history, local, err := TsubasaRecordedHistoryByEmail(a.Email)
	if err != nil || !local || history == nil || history.CurrentUp != 10 || history.CurrentDown != 20 ||
		history.LifetimeUp != 13 || history.LifetimeDown != 24 || len(history.Windows) != 1 ||
		len(history.Nodes) != 0 || len(history.Changes) != 1 || history.Changes[0].Field != "dataLimit" {
		t.Fatalf("history included unrelated data or lost local sampled window: %v", err)
	}
	if err := CheckClientTrafficSupport(a.Email); err == nil {
		t.Fatal("allowing recorded reads unexpectedly opened unsupported operations")
	}
	if _, local, err := TsubasaRecordedTrafficByEmail("ordinary@test.invalid"); err != nil || local {
		t.Fatalf("ordinary client did not fall through to existing read behavior: %v", err)
	}
}

func TestTsubasaRecordedUsageFailsClosedOnMissingCurrentTraffic(t *testing.T) {
	f := newQuotaFixture(t)
	a := f.clients[0]
	if err := f.db.Where("id = ?", f.stats[0].Id).Delete(&xray.ClientTraffic{}).Error; err != nil {
		t.Fatal(err)
	}
	if traffic, local, err := TsubasaRecordedTrafficByEmail(a.Email); err == nil || !local || traffic != nil {
		t.Fatal("missing local record fell back to generic recorded traffic")
	}
	if history, local, err := TsubasaRecordedHistoryByEmail(a.Email); err == nil || !local || history != nil {
		t.Fatal("missing local record fell back to generic history")
	}
}
