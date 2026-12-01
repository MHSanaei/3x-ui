package service

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Collect the rows GORM actually scanned for the status query, through the
// same service path used by the Nodes endpoint and heartbeat.
type dashboardStatusTrace struct {
	logger.Interface
	rows, queries int64
}

func (l *dashboardStatusTrace) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, rows := fc()
	if strings.Contains(sql, "client_inbounds") && strings.Contains(sql, "client_traffics") {
		l.rows += rows
		l.queries++
	}
}

func installDashboardStatusTrace(t testing.TB, db *gorm.DB) *dashboardStatusTrace {
	t.Helper()
	original := db.Logger
	trace := &dashboardStatusTrace{Interface: original}
	db.Logger = trace
	t.Cleanup(func() { db.Logger = original })
	return trace
}

func TestNodeDashboardAggregatesClientStatuses(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("node_dashboard_counts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupConflictDB(t)
	db := database.GetDB()
	selfGuid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		t.Fatal(err)
	}
	nodes := []model.Node{
		{Name: "A", Guid: "clone"},
		{Name: "B", Guid: "clone"},
		{Name: "C", Guid: selfGuid},
		{Name: "D"},
		{Name: "empty", Guid: "empty"},
	}
	if err := db.Create(&nodes).Error; err != nil {
		t.Fatal(err)
	}
	ibs := []model.Inbound{
		{Tag: "a", NodeID: &nodes[0].Id, OriginNodeGuid: "clone"},
		{Tag: "a-other", NodeID: &nodes[0].Id, OriginNodeGuid: "clone"},
		{Tag: "a-leaf", NodeID: &nodes[0].Id, OriginNodeGuid: "leaf"},
		{Tag: "b", NodeID: &nodes[1].Id, OriginNodeGuid: "clone"},
		{Tag: "b-leaf", NodeID: &nodes[1].Id, OriginNodeGuid: "leaf"},
		{Tag: "c", NodeID: &nodes[2].Id, OriginNodeGuid: selfGuid},
		{Tag: "c-empty", NodeID: &nodes[2].Id, OriginNodeGuid: selfGuid},
		{Tag: "d", NodeID: &nodes[3].Id},
		{Tag: "local"},
	}
	if err := db.Create(&ibs).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for _, c := range []struct {
		email    string
		disabled bool
		traffic  *xray.ClientTraffic
		inbounds []int
	}{
		{"exhausted", true, &xray.ClientTraffic{Up: 60, Down: 40, Total: 100}, []int{0, 1, 2, 4, 5, 8}},
		{"expired", false, &xray.ClientTraffic{ExpiryTime: now, Total: 999}, []int{0, 3, 7}},
		{"paused", true, nil, []int{0, 1, 4, 7}},
		{"fresh", false, nil, []int{2, 3, 5, 7}},
		{"unlimited", false, &xray.ClientTraffic{Up: 100, Total: 0}, []int{3, 5, 8}},
		{"below", false, &xray.ClientTraffic{Up: 59, Down: 40, Total: 100, ExpiryTime: now + 3_600_000}, []int{1}},
		{"large-usage", false, &xray.ClientTraffic{Up: math.MaxInt64, Down: 1, Total: math.MaxInt64}, []int{7}},
		{"large-under-quota", false, &xray.ClientTraffic{Up: math.MaxInt64 - 2, Down: 1, Total: math.MaxInt64}, []int{7}},
		{"negative-quota", false, &xray.ClientTraffic{Down: 1, Total: math.MinInt64}, []int{7}},
		{"local-only", false, nil, []int{8}},
	} {
		row := model.ClientRecord{Email: c.email, Enable: true}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		if c.disabled {
			if err := db.Model(&row).Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
		}
		for _, i := range c.inbounds {
			if err := db.Create(&model.ClientInbound{ClientId: row.Id, InboundId: ibs[i].Id}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if c.traffic != nil {
			c.traffic.InboundId, c.traffic.Email = 99999, c.email
			if err := db.Create(c.traffic).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	// ClientCount historically includes an orphaned membership. It must
	// remain in the total without acquiring an active/disabled status.
	if err := db.Create(&model.ClientInbound{ClientId: 99999, InboundId: ibs[1].Id}).Error; err != nil {
		t.Fatal(err)
	}

	nodeDescendantsMu.Lock()
	originalDescendants := nodeDescendantsCache
	nodeDescendantsCache = make(map[int][]model.NodeSummary)
	nodeDescendantsMu.Unlock()
	t.Cleanup(func() {
		nodeDescendantsMu.Lock()
		nodeDescendantsCache = originalDescendants
		nodeDescendantsMu.Unlock()
	})
	trace := installDashboardStatusTrace(t, db)
	type counts struct{ inbounds, clients, depleted, disabled, active int }
	check := func(t *testing.T, want map[string]counts, maxRows int64) {
		t.Helper()
		trace.rows, trace.queries = 0, 0
		got, err := (&NodeService{}).GetNodeTree()
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("got %d nodes, want %d", len(got), len(want))
		}
		for _, n := range got {
			actual := counts{n.InboundCount, n.ClientCount, n.DepletedCount, n.DisabledCount, n.ActiveCount}
			expected, ok := want[n.Name]
			if !ok || actual != expected {
				t.Errorf("node %s counts %+v, want %+v", n.Name, actual, expected)
			}
		}
		if trace.queries != 1 || trace.rows < 1 || trace.rows > maxRows {
			t.Errorf("status query scanned %d rows in %d queries, want one query with at most %d aggregate rows", trace.rows, trace.queries, maxRows)
		}
	}
	t.Run("flat", func(t *testing.T) {
		check(t, map[string]counts{"A": {3, 6, 2, 1, 2}, "B": {2, 5, 2, 1, 2}, "C": {2, 3, 1, 0, 2}, "D": {1, 6, 2, 1, 3}, "empty": {}}, 4)
	})
	t.Run("chained", func(t *testing.T) {
		nodeDescendantsMu.Lock()
		nodeDescendantsCache[nodes[0].Id] = []model.NodeSummary{{Guid: "leaf", Name: "descendant"}}
		nodeDescendantsMu.Unlock()
		check(t, map[string]counts{
			"A": {2, 6, 2, 1, 1}, "B": {1, 5, 1, 0, 2}, "C": {2, 3, 1, 0, 2}, "D": {1, 6, 2, 1, 3}, "empty": {},
			"descendant": {2, 0, 1, 1, 1},
		}, 6)
	})
}
