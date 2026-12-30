package service

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
)

func TestSetPostgresAutoMaintenanceEnabledPreservesScheduleAndUnrelatedSettings(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	svc := &SettingService{}

	// Seed an unrelated setting and a custom maintenance schedule.
	if err := svc.saveSetting("remarkTemplate", "-custom-remark"); err != nil {
		t.Fatal(err)
	}
	if err := svc.saveSetting(pgmaintenance.TimeSettingKey, "04:45"); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPostgresAutoMaintenanceEnabled(true); err != nil {
		t.Fatalf("SetPostgresAutoMaintenanceEnabled(true): %v", err)
	}

	got, err := svc.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if got.PostgresAutoMaintenanceEnabled == nil || !*got.PostgresAutoMaintenanceEnabled {
		t.Fatalf("PostgresAutoMaintenanceEnabled = %v, want true", got.PostgresAutoMaintenanceEnabled)
	}
	if got.PostgresAutoMaintenanceTime == nil || *got.PostgresAutoMaintenanceTime != "04:45" {
		t.Fatalf("PostgresAutoMaintenanceTime = %v, want 04:45", got.PostgresAutoMaintenanceTime)
	}
	if got.RemarkTemplate != "-custom-remark" {
		t.Fatalf("unrelated RemarkTemplate changed to %q", got.RemarkTemplate)
	}

	// Simulate an unrelated concurrent setting update and re-enable idempotently.
	if err := svc.saveSetting("remarkTemplate", "-concurrent-edit"); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPostgresAutoMaintenanceEnabled(true); err != nil {
		t.Fatalf("repeat SetPostgresAutoMaintenanceEnabled(true): %v", err)
	}
	got, err = svc.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if got.RemarkTemplate != "-concurrent-edit" {
		t.Fatalf("concurrent unrelated setting overwritten: got %q", got.RemarkTemplate)
	}
}
