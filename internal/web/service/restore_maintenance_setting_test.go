package service

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
)

func TestImportSQLiteIntoPostgresDisablesAutoMaintenance(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to run real SQLite-to-PostgreSQL imports")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	t.Setenv("XUI_DB_TYPE", "sqlite")
	t.Setenv("XUI_DB_DSN", "")
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	sourcePath := config.GetDBPath()
	dbtest.InitDB(t, sourcePath)
	seedSQLiteImportSettings(t, map[string]string{
		"webPort":                       "2053",
		"remarkTemplate":                "source",
		pgmaintenance.EnabledSettingKey: "true",
		pgmaintenance.TimeSettingKey:    "04:05",
	}, "source-template")
	if err := database.CloseDB(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, keep := range []bool{true, false} {
		t.Run(map[bool]string{true: "keep", false: "replace"}[keep], func(t *testing.T) {
			sqliteImportPostgresDestination(t, dsn)
			sqliteImportTestCore(t)
			seedPanelSettings(t, map[string]string{
				"webPort":                       "2053",
				"remarkTemplate":                "destination",
				pgmaintenance.EnabledSettingKey: "true",
				pgmaintenance.TimeSettingKey:    "05:06",
			})
			uploadPath := filepath.Join(t.TempDir(), "backup.db")
			if err := os.WriteFile(uploadPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			upload, err := os.Open(uploadPath)
			if err != nil {
				t.Fatal(err)
			}
			defer upload.Close()
			if err := (&ServerService{}).ImportDB(upload, keep); err != nil {
				t.Fatalf("ImportDB(keep=%t): %v", keep, err)
			}
			settings, err := (&SettingService{}).GetAllSetting()
			if err != nil {
				t.Fatal(err)
			}
			if settings.PostgresAutoMaintenanceEnabled == nil || *settings.PostgresAutoMaintenanceEnabled {
				t.Fatalf("restored auto maintenance stayed enabled: %+v", settings.PostgresAutoMaintenanceEnabled)
			}
			if settings.PostgresAutoMaintenanceTime == nil || *settings.PostgresAutoMaintenanceTime != pgmaintenance.DefaultTime && *settings.PostgresAutoMaintenanceTime != "04:05" && *settings.PostgresAutoMaintenanceTime != "05:06" {
				t.Fatalf("restored maintenance time invalid: %+v", settings.PostgresAutoMaintenanceTime)
			}
		})
	}
}

func TestRestorePostgresDumpDisablesAutoMaintenance(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if adminDSN == "" {
		t.Skip("set XUI_TEST_PG_DSN to run real PostgreSQL restores")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	sourceDSN := pgThrowawayDatabase(t, adminDSN, "xui_maint_restore_source")
	openPgPanelDatabase(t, sourceDSN)
	sqliteImportTestCore(t)
	seedPanelSettings(t, map[string]string{
		"webPort":                       "2053",
		"remarkTemplate":                "source",
		pgmaintenance.EnabledSettingKey: "true",
		pgmaintenance.TimeSettingKey:    "04:05",
	})
	if err := database.GetDB().Create(&model.User{Username: "source-user", Password: "test-password"}).Error; err != nil {
		t.Fatal(err)
	}
	dump, err := (&ServerService{}).exportPostgresDB()
	if err != nil {
		t.Fatalf("exportPostgresDB: %v", err)
	}
	destinationDSN := pgThrowawayDatabase(t, adminDSN, "xui_maint_restore_destination")
	openPgPanelDatabase(t, destinationDSN)
	sqliteImportTestCore(t)
	seedPanelSettings(t, map[string]string{
		"webPort":                       "2053",
		"remarkTemplate":                "destination",
		pgmaintenance.EnabledSettingKey: "true",
		pgmaintenance.TimeSettingKey:    "05:06",
	})
	uploadPath := filepath.Join(t.TempDir(), "backup.dump")
	if err := os.WriteFile(uploadPath, dump, 0o600); err != nil {
		t.Fatal(err)
	}
	upload, err := os.Open(uploadPath)
	if err != nil {
		t.Fatal(err)
	}
	defer upload.Close()
	if err := (&ServerService{}).ImportDB(upload, false); err != nil {
		t.Fatalf("ImportDB: %v", err)
	}
	settings, err := (&SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.PostgresAutoMaintenanceEnabled == nil || *settings.PostgresAutoMaintenanceEnabled {
		t.Fatalf("restored PostgreSQL dump kept automatic maintenance enabled: %+v", settings.PostgresAutoMaintenanceEnabled)
	}
}

func TestFailedRestorePreservesAutoMaintenanceSetting(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if adminDSN == "" {
		t.Skip("set XUI_TEST_PG_DSN to run real PostgreSQL restores")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	sourceDSN := pgThrowawayDatabase(t, adminDSN, "xui_maint_failed_restore")
	openPgPanelDatabase(t, sourceDSN)
	sqliteImportTestCore(t)
	seedPanelSettings(t, map[string]string{
		"webPort":                       "2053",
		pgmaintenance.EnabledSettingKey: "true",
		pgmaintenance.TimeSettingKey:    "04:05",
	})
	ctx := context.Background()
	lease, err := database.AcquirePostgresMaintenance(ctx, sourceDSN, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	if err := (&ServerService{}).reopenPostgresAfterImport(lease, false, hostBoundSnapshot{}); err != nil {
		t.Fatalf("reopen after failed restore: %v", err)
	}
	settings, err := (&SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.PostgresAutoMaintenanceEnabled == nil || !*settings.PostgresAutoMaintenanceEnabled {
		t.Fatalf("failed restore changed automatic maintenance setting: %+v", settings.PostgresAutoMaintenanceEnabled)
	}
}
