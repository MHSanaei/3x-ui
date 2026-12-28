package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// An older build stored the list it had pushed to a node in the inbound's settings, where it outlived its rows.
func TestManagedFallbacksLeaveTheSettingsOfNodeInbounds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x-ui.db")
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	node := model.Node{Name: "n"}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	const listed = `{"clients":[{"email":"a"}],"decryption":"none","fallbacks":[{"dest":"127.0.0.1:8080"}]}`
	const bare = `{"clients":[{"email":"a"}],"decryption":"none"}`
	cases := []struct {
		tag     string
		nodeID  *int
		managed bool
		want    string
	}{
		{"managed", &node.Id, true, bare},
		{"typed-in", &node.Id, false, listed},
		{"local", nil, true, listed},
	}
	for i, tc := range cases {
		ib := model.Inbound{Tag: tc.tag, Port: 1000 + i, NodeID: tc.nodeID, Protocol: model.VLESS, Settings: listed}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		if tc.managed {
			if err := db.Create(&model.InboundFallback{MasterId: ib.Id, Dest: "127.0.0.1:8080"}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.Where("seeder_name = ?", "NodeFallbacksOutOfSettings").Delete(&model.HistoryOfSeeders{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		var stored model.Inbound
		if err := db.Where("tag = ?", tc.tag).Take(&stored).Error; err != nil || stored.Settings != tc.want {
			t.Errorf("%s: settings = %s (%v), want %s", tc.tag, stored.Settings, err, tc.want)
		}
	}
}
