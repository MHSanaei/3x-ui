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

func TestOfflinePanelServiceConfigOverrides(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "x-ui")
	const dsn = "postgres://panel:SecretPass999@127.0.0.1:55432/xui?sslmode=disable"
	if err := os.WriteFile(envPath, []byte("XUI_DB_TYPE=postgres\nXUI_DB_DSN="+dsn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	conflictEnv := filepath.Join(dir, "override.env")
	if err := os.WriteFile(conflictEnv, []byte("XUI_DB_DSN=postgres://panel:OtherSecret@127.0.0.1:55433/other?sslmode=disable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	matchingEnv := filepath.Join(dir, "extra-ok.env")
	if err := os.WriteFile(matchingEnv, []byte("OTHER_KEY=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := verifyOfflinePanelServiceConfig(envPath, "postgres", dsn, "not-found", "", ""); err != nil {
		t.Fatalf("not-found service rejected: %v", err)
	}
	if err := verifyOfflinePanelServiceConfig(envPath, "postgres", dsn, "loaded", "", envPath+" (ignore_errors=yes) "+matchingEnv+" (ignore_errors=yes)"); err != nil {
		t.Fatalf("matching offline unit rejected: %v", err)
	}
	for _, tc := range []struct {
		name      string
		loadState string
		envProp   string
		envFiles  string
	}{
		{name: "masked service", loadState: "masked", envFiles: envPath + " (ignore_errors=yes)"},
		{name: "conflicting Environment DSN", loadState: "loaded", envProp: "XUI_DB_DSN=postgres://panel:OtherSecret@127.0.0.1:55433/other", envFiles: envPath + " (ignore_errors=yes)"},
		{name: "conflicting Environment type", loadState: "loaded", envProp: "XUI_DB_TYPE=sqlite", envFiles: envPath + " (ignore_errors=yes)"},
		{name: "conflicting additional EnvironmentFile", loadState: "loaded", envFiles: envPath + " (ignore_errors=yes) " + conflictEnv + " (ignore_errors=no)"},
		{name: "missing reference to installed env file", loadState: "loaded", envFiles: matchingEnv + " (ignore_errors=yes)"},
		{name: "malformed Environment quotes", loadState: "loaded", envProp: `XUI_DB_TYPE="postgres`, envFiles: envPath + " (ignore_errors=yes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyOfflinePanelServiceConfig(envPath, "postgres", dsn, tc.loadState, tc.envProp, tc.envFiles)
			if err == nil {
				t.Fatalf("%s was unexpectedly accepted", tc.name)
			}
			if strings.Contains(err.Error(), "SecretPass999") || strings.Contains(err.Error(), "OtherSecret") {
				t.Fatalf("%s leaked credentials: %v", tc.name, err)
			}
		})
	}
}

func TestComputeTraverseACLSpecPreservesMasks(t *testing.T) {
	for _, tc := range []struct {
		name string
		acl  string
		want string
	}{
		{
			name: "plain 0700 directory without mask",
			acl:  "user::rwx\ngroup::---\nother::---\n",
			want: "u:xui-pg-maintenance:--x,m::--x",
		},
		{
			name: "redundant mask::--- left after setfacl -x with group::---",
			acl:  "user::rwx\ngroup::---\nmask::---\nother::---\n",
			want: "u:xui-pg-maintenance:--x,m::--x",
		},
		{
			name: "non-x mask with no latent x preserves r bit",
			acl:  "user::rwx\ngroup::r--\ngroup:dba:r--\nmask::r--\nother::---\n",
			want: "u:xui-pg-maintenance:--x,m::r-x",
		},
		{
			name: "existing x mask unchanged",
			acl:  "user::rwx\ngroup::r-x\ngroup:dba:r-x\nmask::r-x\nother::---\n",
			want: "u:xui-pg-maintenance:--x",
		},
		{
			name: "default ACL entries ignored when checking access mask",
			acl:  "user::rwx\ngroup::---\nmask::---\nother::---\ndefault:user::rwx\ndefault:group::r-x\ndefault:mask::r-x\ndefault:other::---\n",
			want: "u:xui-pg-maintenance:--x,m::--x",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := computeTraverseACLSpec(tc.acl, "xui-pg-maintenance")
			if err != nil || got != tc.want {
				t.Fatalf("computeTraverseACLSpec = %q, %v; want %q", got, err, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name string
		acl  string
	}{
		{
			name: "restrictive mask with latent owning group x",
			acl:  "user::rwx\ngroup::rwx\t#effective:rw-\nmask::rw-\nother::---\n",
		},
		{
			name: "restrictive mask with latent named group x",
			acl:  "user::rwx\ngroup::---\ngroup:dba:--x\t#effective:---\nmask::---\nother::---\n",
		},
		{
			name: "restrictive mask with latent named user x",
			acl:  "user::rwx\ngroup::---\nuser:alice:r-x\t#effective:r--\nmask::r--\nother::---\n",
		},
		{
			name: "existing deliberate runner ACL entry",
			acl:  "user::rwx\nuser:xui-pg-maintenance:---\ngroup::---\nmask::---\nother::---\n",
		},
		{
			name: "unsupported ACL tag",
			acl:  "user::rwx\nspecial::r-x\ngroup::---\nother::---\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := computeTraverseACLSpec(tc.acl, "xui-pg-maintenance"); err == nil {
				t.Fatalf("%s was unexpectedly accepted: %q", tc.name, got)
			}
		})
	}
}

func TestTraverseACLOnDisposableDirectory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux POSIX ACL tools")
	}
	if _, err := exec.LookPath("getfacl"); err != nil {
		t.Skip("getfacl not installed")
	}
	if _, err := exec.LookPath("setfacl"); err != nil {
		t.Skip("setfacl not installed")
	}
	dir := filepath.Join(t.TempDir(), "pgdata")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Reproduce leftover mask::--- after removing a previous user ACL, plus a default ACL that must stay intact.
	if out, err := exec.Command("setfacl", "-m", "u:nobody:--x,d:u::rwx,d:g::---,d:o::---", dir).CombinedOutput(); err != nil {
		t.Skipf("filesystem does not support POSIX ACLs: %s (%v)", strings.TrimSpace(string(out)), err)
	}
	if out, err := exec.Command("setfacl", "-x", "u:nobody", dir).CombinedOutput(); err != nil {
		t.Fatalf("setfacl -x: %s (%v)", strings.TrimSpace(string(out)), err)
	}
	before, err := exec.Command("getfacl", "-cp", "--", dir).Output()
	if err != nil {
		t.Fatalf("getfacl before: %v", err)
	}
	spec, err := computeTraverseACLSpec(string(before), "nobody")
	if err != nil {
		t.Fatalf("computeTraverseACLSpec on leftover mask::--- failed: %v\nACL:\n%s", err, string(before))
	}
	if out, err := exec.Command("setfacl", "-n", "-m", spec, dir).CombinedOutput(); err != nil {
		t.Fatalf("setfacl -n -m %s: %s (%v)", spec, strings.TrimSpace(string(out)), err)
	}
	after, err := exec.Command("getfacl", "-cp", "--", dir).Output()
	if err != nil {
		t.Fatalf("getfacl after: %v", err)
	}
	aclText := string(after)
	if !strings.Contains(aclText, "user:nobody:--x") || !strings.Contains(aclText, "group::---") || !strings.Contains(aclText, "default:group::---") {
		t.Fatalf("unexpected resulting ACL:\n%s", aclText)
	}
}

func TestEnsureTraverseACLWithRealRunnerPermissions(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("requires root on a disposable Linux test host")
	}
	for _, tool := range []string{"runuser", "getfacl", "setfacl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is unavailable: %v", tool, err)
		}
	}
	dir, err := os.MkdirTemp("/var/tmp", "xui-traverse-acl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })

	host := &hostPrepHelper{}
	for range 2 {
		if err := host.ensureTraverseACL(t.Context(), "nobody", dir, false); err != nil {
			t.Fatal(err)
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

	// Install a controlled fake systemctl in PATH so enableVerifiedPostgresMaintenance runs end-to-end.
	fakeBin := t.TempDir()
	timerStateFile := filepath.Join(fakeBin, "timer.state")
	fakeSystemctl := filepath.Join(fakeBin, "systemctl")
	script := "#!/bin/sh\n" +
		"mode=$(cat '" + timerStateFile + "' 2>/dev/null || echo off)\n" +
		"case \"$1:$mode\" in\n" +
		"  is-enabled:enabled-active|is-enabled:enabled-inactive) exit 0 ;;\n" +
		"  is-active:enabled-active) exit 0 ;;\n" +
		"  *) exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(fakeSystemctl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeTimerState := func(mode string) {
		t.Helper()
		if err := os.WriteFile(timerStateFile, []byte(mode), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTimerState("enabled-active")

	// Before enrollment: production entrypoint must refuse and keep switch disabled.
	if err := enableVerifiedPostgresMaintenance(ctx, panelDSN, "", nil); err == nil {
		t.Fatal("enabled setting on unenrolled host")
	}
	if err := database.OpenInitializedDB(filepath.Join(t.TempDir(), "unused.db")); err != nil {
		t.Fatal(err)
	}
	before, err := (&service.SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if before.PostgresAutoMaintenanceEnabled != nil && *before.PostgresAutoMaintenanceEnabled {
		t.Fatal("failed CLI enable mutated setting")
	}

	// Enroll target, then verify production entrypoint rejects unobserved, timer-off, mismatch, stale switch, and restore.
	t.Setenv(pgmaintenance.DSNEnv, panelDSN)
	t.Setenv(pgmaintenance.DataDirEnv, dataDir)
	t.Setenv(pgmaintenance.PGRepackEnv, toolPath)
	cfg, err := pgmaintenance.LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	enrollment, _, err := pgmaintenance.Enroll(ctx, cfg)
	if err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	if err := enableVerifiedPostgresMaintenance(ctx, panelDSN, "", nil); err == nil || !strings.Contains(err.Error(), "fresh healthy observation") {
		t.Fatalf("enable without a runner observation = %v", err)
	}
	if _, err := pgmaintenance.NewRunner().Run(ctx); err != nil {
		t.Fatalf("disabled runner observation: %v", err)
	}

	// Disabled or inactive timer must be rejected by the production entrypoint.
	for _, mode := range []string{"off", "enabled-inactive"} {
		writeTimerState(mode)
		if err := enableVerifiedPostgresMaintenance(ctx, panelDSN, "", nil); err == nil || !strings.Contains(err.Error(), "timer must be enabled and active") {
			t.Fatalf("activation with timer=%s = %v, want timer refusal", mode, err)
		}
	}
	writeTimerState("enabled-active")

	// Target mismatch must be rejected.
	if err := enableVerifiedPostgresMaintenance(ctx, panelDSN, "1:1:1", nil); err == nil || !strings.Contains(err.Error(), "no longer matches setup preflight") {
		t.Fatalf("activation with target mismatch = %v", err)
	}

	expectedTarget := pgmaintenance.SetupTargetKey(enrollment.SystemIdentifier, enrollment.DatabaseOID, enrollment.RelationOID)
	expectedEnabled := true
	if err := enableVerifiedPostgresMaintenance(ctx, panelDSN, expectedTarget, &expectedEnabled); err == nil || !strings.Contains(err.Error(), "setting changed during setup") {
		t.Fatalf("activation with stale switch = %v", err)
	}

	if err := database.OpenInitializedDB(filepath.Join(t.TempDir(), "unused.db")); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkPostgresRestorePending(database.GetDB()); err != nil {
		t.Fatal(err)
	}
	if err := enableVerifiedPostgresMaintenance(ctx, panelDSN, expectedTarget, nil); err == nil || !strings.Contains(err.Error(), "restore") {
		t.Fatalf("activation during pending restore = %v", err)
	}
	if err := database.OpenInitializedDB(filepath.Join(t.TempDir(), "unused.db")); err != nil {
		t.Fatal(err)
	}
	if pending, err := database.PostgresRestorePending(database.GetDB()); err != nil || !pending {
		t.Fatalf("activation altered the pending restore marker: pending=%v, err=%v", pending, err)
	}
	if err := database.GetDB().Exec("DELETE FROM xui_maintenance.restore_pending").Error; err != nil {
		t.Fatal(err)
	}

	expectedDisabled := false
	if err := enableVerifiedPostgresMaintenance(ctx, panelDSN, expectedTarget, &expectedDisabled); err != nil {
		t.Fatalf("enableVerifiedPostgresMaintenance after verified observation: %v", err)
	}
	if err := database.OpenInitializedDB(filepath.Join(t.TempDir(), "unused.db")); err != nil {
		t.Fatal(err)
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
