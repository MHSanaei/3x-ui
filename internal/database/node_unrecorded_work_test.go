package database

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Only a node that was owed config and had been imported can hold inbounds deleted before that was recorded.
func TestUpgradeAsksPendingNodesForUnrecordedDeletions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x-ui.db")
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	nodes := []*model.Node{
		{Name: "pending", Address: "a", Port: 1, ApiToken: "t", ConfigDirty: true, InboundsAdoptedAt: 1},
		{Name: "never imported", Address: "b", Port: 1, ApiToken: "t", ConfigDirty: true},
		{Name: "clean", Address: "c", Port: 1, ApiToken: "t", InboundsAdoptedAt: 1},
	}
	for _, n := range nodes {
		if err := db.Create(n).Error; err != nil {
			t.Fatal(err)
		}
	}
	asked := func() []int {
		t.Helper()
		if err := CloseDB(); err != nil {
			t.Fatal(err)
		}
		if err := InitDB(path); err != nil {
			t.Fatal(err)
		}
		var ids []int
		if err := db.Model(&model.NodePendingInboundDelete{}).Where("tag = '' AND remote_id = 0").Order("node_id").Pluck("node_id", &ids).Error; err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if err := db.Migrator().DropTable(&model.NodePendingInboundDelete{}); err != nil {
		t.Fatal(err)
	}
	if got := asked(); !slices.Equal(got, []int{nodes[0].Id}) {
		t.Fatalf("asked nodes %v, want only the pending one, %d", got, nodes[0].Id)
	}
	if err := db.Where("1 = 1").Delete(&model.NodePendingInboundDelete{}).Error; err != nil {
		t.Fatal(err)
	}
	if got := asked(); len(got) != 0 {
		t.Fatalf("a second start asked nodes %v again", got)
	}
}
