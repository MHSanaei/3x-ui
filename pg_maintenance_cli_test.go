package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestSetupRejectsChangedPanelDatabaseEnvironment(t *testing.T) {
	const configured = "postgres://panel:test@127.0.0.1:55432/xui"
	valid := "XUI_DB_TYPE=postgres\x00XUI_DB_DSN=" + configured + "\x00API_TOKEN=unused\x00"
	if err := matchPanelDatabaseEnv([]byte(valid), "postgres", configured); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{
		strings.Replace(valid, "55432", "55433", 1),
		strings.Replace(valid, "TYPE=postgres", "TYPE=sqlite", 1),
		"XUI_DB_TYPE=postgres\x00",
		valid + "XUI_DB_DSN=" + configured + "\x00",
	} {
		if err := matchPanelDatabaseEnv([]byte(input), "postgres", configured); err == nil || strings.Contains(err.Error(), configured) {
			t.Fatal("unsafe running configuration was accepted or exposed")
		}
	}
}

func TestCLISettingEnablePostgresAutoMaintenanceRejectsSQLite(t *testing.T) {
	t.Setenv("XUI_DB_TYPE", "sqlite")
	t.Setenv("XUI_DB_DSN", "")
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))

	err := enablePostgresAutoMaintenanceSetting()
	if err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("enable on SQLite = %v, want PostgreSQL refusal", err)
	}
	got, err := (&service.SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if got.PostgresAutoMaintenanceEnabled != nil && *got.PostgresAutoMaintenanceEnabled {
		t.Fatal("SQLite refusal still enabled postgresAutoMaintenanceEnabled")
	}
}

func TestCLISettingEnablePostgresAutoMaintenance(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux host")
	}
	rootDSN := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if rootDSN == "" {
		t.Skip("set XUI_TEST_PG_DSN to run PostgreSQL CLI maintenance setting test")
	}
	toolPath, err := exec.LookPath("pg_repack")
	if err != nil {
		t.Skip("requires pg_repack executable")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	rootConn, err := pgx.Connect(ctx, rootDSN)
	if err != nil {
		t.Fatal(err)
	}
	dbName := fmt.Sprintf("xui_cli_maint_%d_%d", os.Getpid(), time.Now().UnixNano()%100000)
	quotedDB := pgx.Identifier{dbName}.Sanitize()
	if _, err := rootConn.Exec(ctx, "CREATE DATABASE "+quotedDB); err != nil {
		_ = rootConn.Close(context.Background())
		t.Fatalf("create disposable database: %v", err)
	}
	_ = rootConn.Close(context.Background())
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer ccancel()
		c, err := pgx.Connect(cctx, rootDSN)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close(cctx)
		if _, err := c.Exec(cctx, "DROP DATABASE IF EXISTS "+quotedDB+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	u, err := url.Parse(rootDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + dbName
	adminDSN := u.String()
	adminConn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer adminConn.Close(context.Background())

	t.Setenv("XUI_DB_TYPE", "postgres")
	t.Setenv("XUI_DB_DSN", adminDSN)
	if err := database.InitDB(filepath.Join(t.TempDir(), "unused.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	// Create extensions and transfer ownership to restricted panel owner.
	for _, ext := range []string{"pgstattuple", "pg_repack"} {
		if _, err := adminConn.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS "+ext); err != nil {
			t.Fatalf("create extension %s: %v", ext, err)
		}
	}
	panelDSN, dataDir := testpg.MaintenanceOwner(t, adminConn, adminDSN)
	if _, err := adminConn.Exec(ctx, `ALTER TABLE public.settings OWNER TO CURRENT_USER`); err == nil {
		// Transfer settings back to restricted owner via MaintenanceOwner's user.
		if cfg, parseErr := pgmaintenance.ParseTrustedDSN(panelDSN); parseErr == nil {
			_, _ = adminConn.Exec(ctx, "ALTER TABLE public.settings OWNER TO "+pgx.Identifier{cfg.User}.Sanitize())
		}
	}
	_ = database.CloseDB()

	t.Setenv("XUI_DB_TYPE", "postgres")
	t.Setenv("XUI_DB_DSN", panelDSN)
	stateDir := t.TempDir()
	t.Setenv(pgmaintenance.StateDirEnv, stateDir)
	if err := database.OpenInitializedDB(filepath.Join(t.TempDir(), "unused.db")); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: pgmaintenance.TimeSettingKey, Value: "05:20"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "remarkTemplate", Value: "-keep-me"}).Error; err != nil {
		t.Fatal(err)
	}

	// Before enrollment: must refuse and keep switch disabled.
	if err := enablePostgresAutoMaintenanceSetting(); err == nil {
		t.Fatal("enabled setting on unenrolled host")
	}
	before, err := (&service.SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if before.PostgresAutoMaintenanceEnabled != nil && *before.PostgresAutoMaintenanceEnabled {
		t.Fatal("failed CLI enable mutated setting")
	}

	// Enroll target, then enable via CLI path and verify schedule & unrelated settings preserved.
	t.Setenv(pgmaintenance.DSNEnv, panelDSN)
	t.Setenv(pgmaintenance.DataDirEnv, dataDir)
	t.Setenv(pgmaintenance.PGRepackEnv, toolPath)
	cfg, err := pgmaintenance.LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pgmaintenance.Enroll(ctx, cfg); err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	if err := enablePostgresAutoMaintenanceSetting(); err == nil || !strings.Contains(err.Error(), "fresh healthy observation") {
		t.Fatalf("enable without a runner observation = %v", err)
	}
	if _, err := pgmaintenance.NewRunner().Run(ctx); err != nil {
		t.Fatalf("disabled runner observation: %v", err)
	}
	expectedEnabled := true
	if err := activatePostgresMaintenance(ctx, panelDSN, "", &expectedEnabled); err == nil || !strings.Contains(err.Error(), "setting changed during setup") {
		t.Fatalf("activation with stale switch = %v", err)
	}
	if err := database.MarkPostgresRestorePending(database.GetDB()); err != nil {
		t.Fatal(err)
	}
	if err := enablePostgresAutoMaintenanceSetting(); err == nil || !strings.Contains(err.Error(), "restore") {
		t.Fatalf("activation during pending restore = %v", err)
	}
	if pending, err := database.PostgresRestorePending(database.GetDB()); err != nil || !pending {
		t.Fatalf("activation altered the pending restore marker: pending=%v, err=%v", pending, err)
	}
	if err := database.GetDB().Exec("DELETE FROM xui_maintenance.restore_pending").Error; err != nil {
		t.Fatal(err)
	}
	if err := enablePostgresAutoMaintenanceSetting(); err != nil {
		t.Fatalf("enablePostgresAutoMaintenanceSetting after enroll: %v", err)
	}
	after, err := (&service.SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if after.PostgresAutoMaintenanceEnabled == nil || !*after.PostgresAutoMaintenanceEnabled {
		t.Fatalf("enabled = %v, want true", after.PostgresAutoMaintenanceEnabled)
	}
	if after.PostgresAutoMaintenanceTime == nil || *after.PostgresAutoMaintenanceTime != "05:20" {
		t.Fatalf("schedule = %v, want 05:20", after.PostgresAutoMaintenanceTime)
	}
	if after.RemarkTemplate != "-keep-me" {
		t.Fatalf("unrelated setting altered: %q", after.RemarkTemplate)
	}
}
