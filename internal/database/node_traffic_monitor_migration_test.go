package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestNodeTrafficMigrationLeavesLegacyMonitoringOffAndKeepsEdits(t *testing.T) {
	initMigrateDB(t)
	tx := GetDB().Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	t.Cleanup(func() { tx.Rollback() })
	node := model.Node{Name: "legacy", Address: "192.0.2.1", Port: 2053}
	if err := tx.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"traffic_check_interval", "traffic_failure_threshold", "traffic_probe_tag", "traffic_check_state"} {
		if err := tx.Exec("ALTER TABLE nodes DROP COLUMN " + column).Error; err != nil {
			t.Fatal(err)
		}
	}
	check := func(interval, threshold int, tag string) {
		t.Helper()
		if err := migrateNodeTrafficMonitorColumns(tx); err != nil {
			t.Fatal(err)
		}
		if !tx.Migrator().HasColumn(&model.Node{}, "traffic_check_state") {
			t.Fatal("missing transfer state")
		}
		var got model.Node
		if err := tx.First(&got, node.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.Name != node.Name || got.TrafficCheckInterval != interval || got.TrafficFailureThreshold != threshold || got.TrafficProbeTag != tag {
			t.Fatalf("migrated node %q has interval %d, threshold %d, tag %q", got.Name, got.TrafficCheckInterval, got.TrafficFailureThreshold, got.TrafficProbeTag)
		}
	}
	check(0, 10, "")
	if err := tx.Model(&node).Updates(map[string]any{
		"traffic_check_interval": 60, "traffic_failure_threshold": 4, "traffic_probe_tag": "edge-v6",
	}).Error; err != nil {
		t.Fatal(err)
	}
	check(60, 4, "edge-v6")
}
