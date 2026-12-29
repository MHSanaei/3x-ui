package database

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// An older build added its own n<id>- tags to a node's selection. A tag of a server below the node, which
// looks the same, is the node's and has to stay as it is.
func TestSelectionStoredByPanelTagIsReadAsTheNodesTag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x-ui.db")
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	node := model.Node{Name: "n", Guid: "node-guid", InboundSyncMode: "selected", InboundTags: []string{
		"in-80-tcp", "n1-in-443-tcp", "in-443-tcp", "n1-in-444-tcp", "n1-in-445-tcp", "n1-unknown",
	}}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	for tag, server := range map[string]string{"in-80-tcp": "node-guid", "n1-in-443-tcp": "node-guid", "n1-in-444-tcp": "", "n1-in-445-tcp": "below-guid"} {
		if err := db.Create(&model.Inbound{Tag: tag, NodeID: &node.Id, OriginNodeGuid: server, Protocol: model.VLESS}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Where("seeder_name = ?", "NodeSelectionOwnTags").Delete(&model.HistoryOfSeeders{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	var stored model.Node
	if err := db.Take(&stored, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{"in-80-tcp", "in-443-tcp", "in-444-tcp", "n1-in-445-tcp", "n1-unknown"}
	if !slices.Equal(stored.InboundTags, want) {
		t.Fatalf("selection = %q, want %q", stored.InboundTags, want)
	}
}
