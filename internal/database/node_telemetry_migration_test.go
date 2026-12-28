package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestMigrateNodeTelemetryColumn(t *testing.T) {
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
	if err := tx.Exec("ALTER TABLE nodes DROP COLUMN telemetry").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateNodeTelemetryColumn(tx); err != nil {
		t.Fatal(err)
	}
	var stored model.Node
	if err := tx.First(&stored, node.Id).Error; err != nil || stored.Telemetry != nil || stored.Name != node.Name {
		t.Fatalf("legacy row after migration: %+v, %v", stored, err)
	}
	sample := model.Node{Telemetry: &model.NodeTelemetry{SampledAt: 123, LogicalCores: new(8)}}
	if err := tx.Model(&stored).Updates(sample).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateNodeTelemetryColumn(tx); err != nil {
		t.Fatal(err)
	}
	stored = model.Node{}
	if err := tx.First(&stored, node.Id).Error; err != nil ||
		stored.Telemetry == nil || stored.Telemetry.LogicalCores == nil || *stored.Telemetry.LogicalCores != 8 {
		t.Fatalf("repeat migration lost saved telemetry: %+v, %v", stored.Telemetry, err)
	}
}
