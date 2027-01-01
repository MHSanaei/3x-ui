package service

import (
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

func TestUsageSetByHandIsRefused(t *testing.T) {
	outOfRange := fmt.Sprintf("upload and download must be between 0 and %d bytes", database.TrafficMax)
	for _, tc := range []struct {
		name, email string
		up, down    int64
		want        string
	}{
		{"for a client without counters", "nobody", 1, 1, "no traffic counters for client nobody"},
		{"when negative", "alice", -1, 5, outOfRange},
		{"above what a counter holds", "alice", 5, database.TrafficMax + 1, outOfRange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := initTrafficTestDB(t)
			seedClientRow(t, "alice", 1, 10, 20, 0)
			_, err := (&ClientService{}).SetTrafficByEmail(&InboundService{}, tc.email, tc.up, tc.down)
			if err == nil || err.Error() != tc.want {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			assertUpDown(t, readTraffic(t, db, "alice"), 10, 20, "after a refused value")
		})
	}
}

// TestGroupTotalSurvivesUsageLoweredByHand: a lowered member took its old usage out of the group's total,
// and after a group reset the total stood at zero until the group had used as much again.
func TestGroupTotalSurvivesUsageLoweredByHand(t *testing.T) {
	initTrafficTestDB(t)
	svc := &ClientService{}
	seedGroupedClient(t, "alice", "vip", 100, 100)
	seedGroupedClient(t, "bob", "vip", 50, 50)
	if err := svc.ResetGroupTraffic("vip"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetTrafficByEmail(&InboundService{}, "alice", 10, 0); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Exec("UPDATE client_traffics SET up = up + 7, down = down + 8").Error; err != nil {
		t.Fatal(err)
	}
	if got := groupByName(t, svc, "vip"); got.Up != 14 || got.Down != 16 {
		t.Errorf("group = %d up, %d down; want the 14/16 used since its reset", got.Up, got.Down)
	}
}
