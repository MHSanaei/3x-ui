package service

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
)

func TestPostgresBackupRestoreWithExtensionsAsPanelRole(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if adminDSN == "" {
		t.Skip("set XUI_TEST_PG_DSN to run real PostgreSQL backup/restore tests")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	t.Setenv(pgmaintenance.StateDirEnv, t.TempDir())
	parsed, err := url.Parse(adminDSN)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Skip("XUI_TEST_PG_DSN must be a postgres:// URL for the extension restore test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin PostgreSQL: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })

	suffix := fmt.Sprintf("%d_%d", os.Getpid(), time.Now().UnixNano())
	roleName := "xui_panel_role_" + suffix
	rolePassword := "panel-role-password"
	sourceDB := "xui_panel_source_" + suffix
	destDB := "xui_panel_dest_" + suffix
	roleIdent := pgx.Identifier{roleName}.Sanitize()

	createDatabase := func(name string) {
		t.Helper()
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+" OWNER "+roleIdent); err != nil {
			t.Fatalf("create database %s: %v", name, err)
		}
	}
	if _, err := admin.Exec(ctx, "CREATE ROLE "+roleIdent+" LOGIN PASSWORD '"+rolePassword+"' NOSUPERUSER"); err != nil {
		t.Fatalf("create non-superuser panel role: %v", err)
	}
	t.Cleanup(func() {
		_ = database.CloseDB()
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelCleanup()
		conn, err := pgx.Connect(cleanupCtx, adminDSN)
		if err != nil {
			t.Errorf("cleanup connect: %v", err)
			return
		}
		defer conn.Close(cleanupCtx)
		for _, name := range []string{sourceDB, destDB} {
			if _, err := conn.Exec(cleanupCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
				t.Errorf("drop database %s: %v", name, err)
			}
		}
		if _, err := conn.Exec(cleanupCtx, "DROP ROLE IF EXISTS "+roleIdent); err != nil {
			t.Errorf("drop role: %v", err)
		}
	})
	createDatabase(sourceDB)
	createDatabase(destDB)
	roleURL := *parsed
	roleURL.User = url.UserPassword(roleName, rolePassword)
	roleDSN := func(dbname string) string {
		u := roleURL
		u.Path = "/" + dbname
		return u.String()
	}
	execAsAdmin := func(dbname string, statements ...string) {
		t.Helper()
		u := *parsed
		u.Path = "/" + dbname
		conn, err := pgx.Connect(ctx, u.String())
		if err != nil {
			t.Fatalf("admin connect %s: %v", dbname, err)
		}
		defer conn.Close(context.Background())
		for _, statement := range statements {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatalf("admin provision %s in %s: %v", statement, dbname, err)
			}
		}
	}
	for _, name := range []string{sourceDB, destDB} {
		execAsAdmin(name, "CREATE EXTENSION pg_repack", "CREATE EXTENSION pgstattuple")
	}

	// These restores start the fake core more than once. Give the fixture its
	// own API port so another test process cannot bind the default listener.
	apiPort := freeLoopbackPort(t)
	openPgPanelDatabase(t, roleDSN(sourceDB))
	sqliteImportTestCore(t)
	storeTemplateOnPort(t, apiPort, directOut, "")
	if err := database.GetDB().Exec(`CREATE EXTENSION hstore;
		CREATE TABLE public.extension_dependency(val hstore);
		INSERT INTO public.extension_dependency VALUES ('source=>preserved')`).Error; err != nil {
		t.Fatal(err)
	}
	seedPanelSettings(t, map[string]string{
		"webPort":                       "2053",
		"remarkTemplate":                "host extension restore",
		pgmaintenance.EnabledSettingKey: "true",
		pgmaintenance.TimeSettingKey:    "03:15",
	})
	if err := database.GetDB().Create(&model.User{Username: "extension-user", Password: "test-password"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Exec(`INSERT INTO public.clients(email, sub_id, uuid, comment, enable)
		VALUES ('extension-client@example.test', 'ext-sub', '00000000-0000-4000-8000-000000000001', 'kept', true)`).Error; err != nil {
		t.Fatalf("seed clients: %v", err)
	}
	var roleIsSuper bool
	if err := database.GetDB().Raw(`SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&roleIsSuper).Error; err != nil {
		t.Fatal(err)
	}
	if roleIsSuper {
		t.Fatal("panel role unexpectedly has superuser")
	}
	dump, err := (&ServerService{}).exportPostgresDB()
	if err != nil {
		t.Fatalf("exportPostgresDB as panel role with extensions installed: %v", err)
	}
	if len(dump) == 0 {
		t.Fatal("panel role backup is empty")
	}
	// Only a DBA can create pg_prewarm. The archive must fail atomically when
	// the destination lacks it and the importing database owner cannot create it.
	execAsAdmin(sourceDB, "CREATE EXTENSION pg_prewarm")
	restrictedDump, err := (&ServerService{}).exportPostgresDB()
	if err != nil {
		t.Fatal(err)
	}

	openPgPanelDatabase(t, roleDSN(destDB))
	sqliteImportTestCore(t)
	storeTemplateOnPort(t, apiPort, directOut, "")
	seedPanelSettings(t, map[string]string{
		"webPort":                       "2053",
		"remarkTemplate":                "destination before restore",
		pgmaintenance.EnabledSettingKey: "true",
		pgmaintenance.TimeSettingKey:    "05:00",
	})
	uploadPath := filepath.Join(t.TempDir(), "panel-role.dump")
	if err := os.WriteFile(uploadPath, dump, 0o600); err != nil {
		t.Fatal(err)
	}
	upload, err := os.Open(uploadPath)
	if err != nil {
		t.Fatal(err)
	}
	defer upload.Close()
	if err := database.GetDB().Create(&model.User{Username: "destination-only", Password: "test-password"}).Error; err != nil {
		t.Fatal(err)
	}
	restrictedPath := filepath.Join(t.TempDir(), "restricted.dump")
	if err := os.WriteFile(restrictedPath, restrictedDump, 0o600); err != nil {
		t.Fatal(err)
	}
	restricted, err := os.Open(restrictedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()
	if err := (&ServerService{}).ImportDB(restricted, false); err == nil ||
		!strings.Contains(err.Error(), "pg_prewarm") || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("restore with unauthorized extension = %v", err)
	}
	if settings, err := (&SettingService{}).GetAllSetting(); err != nil ||
		settings.RemarkTemplate != "destination before restore" || settings.PostgresAutoMaintenanceEnabled == nil || !*settings.PostgresAutoMaintenanceEnabled {
		t.Fatalf("failed restore changed destination settings: %v", err)
	}
	var users int64
	if err := database.GetDB().Model(&model.User{}).Where("username = ?", "destination-only").Count(&users).Error; err != nil || users != 1 {
		t.Fatalf("failed restore changed destination users: %d, %v", users, err)
	}
	if pending, err := database.PostgresRestorePending(database.GetDB()); err != nil || pending {
		t.Fatalf("failed restore changed pending state: %t, %v", pending, err)
	}
	if err := (&ServerService{}).ImportDB(upload, false); err != nil {
		t.Fatalf("restore without a preinstalled trusted hstore: %v", err)
	}
	var newlyInstalled string
	if err := database.GetDB().Raw("SELECT val -> 'source' FROM public.extension_dependency").Scan(&newlyInstalled).Error; err != nil || newlyInstalled != "preserved" {
		t.Fatalf("new extension dependency was lost: %q, %v", newlyInstalled, err)
	}
	if _, err := upload.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if err := (&ServerService{}).ImportDB(upload, false); err != nil {
		t.Fatalf("restore backup as non-superuser panel role with extensions installed: %v", err)
	}
	var dependentValue string
	if err := database.GetDB().Raw("SELECT val -> 'source' FROM public.extension_dependency").Scan(&dependentValue).Error; err != nil || dependentValue != "preserved" {
		t.Fatalf("unrelated extension dependency was lost: %q, %v", dependentValue, err)
	}
	settings, err := (&SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.PostgresAutoMaintenanceEnabled == nil || *settings.PostgresAutoMaintenanceEnabled {
		t.Fatalf("restored automatic maintenance stayed enabled: %+v", settings.PostgresAutoMaintenanceEnabled)
	}
	if settings.RemarkTemplate != "host extension restore" {
		t.Fatalf("restored remark template = %q", settings.RemarkTemplate)
	}
	var restoredUser int64
	if err := database.GetDB().Model(&model.User{}).Where("username = ?", "extension-user").Count(&restoredUser).Error; err != nil {
		t.Fatal(err)
	}
	if restoredUser != 1 {
		t.Fatalf("restored users = %d, want 1", restoredUser)
	}
	var extensionVersions []string
	if err := database.GetDB().Raw(`SELECT extname || '=' || extversion FROM pg_extension
		WHERE extname IN ('pg_repack', 'pgstattuple') ORDER BY extname`).Scan(&extensionVersions).Error; err != nil {
		t.Fatal(err)
	}
	if len(extensionVersions) != 2 || !strings.HasPrefix(extensionVersions[0], "pg_repack=") || !strings.HasPrefix(extensionVersions[1], "pgstattuple=") {
		t.Fatalf("host extensions changed after restore: %v", extensionVersions)
	}
}
