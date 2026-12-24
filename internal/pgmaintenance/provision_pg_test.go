package pgmaintenance

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

func TestEnrollmentObservationPrerequisites(t *testing.T) {
	now := time.Now().UTC()
	e := Enrollment{SystemIdentifier: "1234", DatabaseOID: 42, EnrolledUTC: now.Add(-time.Minute)}
	for _, tc := range []struct {
		name     string
		observed time.Time
		outcome  string
		want     bool
	}{
		{"new", time.Time{}, OutcomeReady, false},
		{"old enrollment", now.Add(-2 * time.Minute), OutcomeCompletedVerified, false},
		{"future", now.Add(time.Second), OutcomeReady, false},
		{"failed", now, OutcomePreflightFailed, false},
		{"skipped", now, OutcomeCleanSkip, false},
		{"ready", now, OutcomeReady, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := State{EnrolledTarget: TargetKey(e), Outcome: tc.outcome, LastObservedUTC: tc.observed}
			if got := healthyEnrollmentObservation(e, state, now); got != tc.want {
				t.Fatalf("observation accepted = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestReadPanelDBEnvAndFunctionDefValidation(t *testing.T) {
	t.Run("missing env file defaults to sqlite", func(t *testing.T) {
		dbType, dsn, err := ReadPanelDBEnv(filepath.Join(t.TempDir(), "missing"))
		if err != nil || dbType != "sqlite" || dsn != "" {
			t.Fatalf("missing env = (%q, %q, %v), want (sqlite, '', nil)", dbType, dsn, err)
		}
	})

	t.Run("parses postgres env without shell evaluation", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "should-not-exist")
		envFile := filepath.Join(t.TempDir(), "x-ui")
		content := "XUI_DB_TYPE=postgres\nXUI_DB_DSN='postgres://xui:pass$(touch " + marker + ")@127.0.0.1:5432/xui?sslmode=disable'\n"
		if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		dbType, dsn, err := ReadPanelDBEnv(envFile)
		if err != nil || dbType != "postgres" || !strings.Contains(dsn, "touch ") {
			t.Fatalf("ReadPanelDBEnv = (%q, %q, %v)", dbType, dsn, err)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("ReadPanelDBEnv evaluated shell payload: %v", statErr)
		}
	})

	t.Run("validates exact data directory function definition", func(t *testing.T) {
		valid := []string{
			"CREATE OR REPLACE FUNCTION pg_catalog.xui_maintenance_data_directory() RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path TO 'pg_catalog', 'pg_temp' RETURN current_setting('data_directory'::text)",
			"CREATE OR REPLACE FUNCTION pg_catalog.xui_maintenance_data_directory() RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path TO 'pg_catalog', 'pg_temp' AS $function$ SELECT pg_catalog.current_setting('data_directory'); $function$",
		}
		for _, def := range valid {
			if !ValidDataDirectoryFunctionDef(def) {
				t.Fatalf("rejected valid function definition: %s", def)
			}
		}
		invalid := []string{
			"CREATE OR REPLACE FUNCTION pg_catalog.xui_maintenance_data_directory() RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path TO 'pg_catalog', 'pg_temp' RETURN '/tmp/fake'",
			"CREATE OR REPLACE FUNCTION pg_catalog.xui_maintenance_data_directory() RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path TO 'pg_catalog', 'pg_temp' AS $function$ SELECT current_setting('data_directory'); SELECT pg_sleep(1) $function$",
		}
		for _, def := range invalid {
			if ValidDataDirectoryFunctionDef(def) {
				t.Fatalf("accepted unexpected function definition: %s", def)
			}
		}
	})
}

func setupDisposableProvisionDB(t *testing.T, roleSQL string, createPublicTables bool) (adminConn *pgx.Conn, adminDSN, panelDSN, roleName, dbName, dataDir string) {
	t.Helper()
	if runtime.GOOS != "linux" || isContainerHost() {
		t.Skip("requires non-container Linux host")
	}
	db := newMaintenanceTestDB(t)
	adminConn = db.conn
	adminDSN = db.dsn
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := adminConn.QueryRow(ctx, "SHOW data_directory").Scan(&dataDir); err != nil {
		t.Fatal(err)
	}
	dbName = db.dbname
	roleName = "prov_" + dbName
	quotedRole := pgx.Identifier{roleName}.Sanitize()
	quotedDB := pgx.Identifier{dbName}.Sanitize()
	const password = "Provision-Secret-Password-9876"
	if _, err := adminConn.Exec(ctx, "CREATE ROLE "+quotedRole+" "+roleSQL+" PASSWORD '"+password+"'"); err != nil {
		t.Fatalf("create test role: %v", err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		c, err := pgx.Connect(cctx, adminDSN)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close(cctx)
		for _, q := range []string{
			"ALTER DATABASE " + quotedDB + " OWNER TO CURRENT_USER",
			"DROP OWNED BY " + quotedRole,
			"DROP ROLE " + quotedRole,
		} {
			if _, err := c.Exec(cctx, q); err != nil {
				t.Error(err)
			}
		}
	})
	if _, err := adminConn.Exec(ctx, "ALTER DATABASE "+quotedDB+" OWNER TO "+quotedRole); err != nil {
		t.Fatal(err)
	}
	if createPublicTables {
		for _, q := range []string{
			`CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL)`,
			`CREATE TABLE public.clients (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE, sub_id text NOT NULL, uuid text NOT NULL, comment text NOT NULL, enable boolean NOT NULL DEFAULT true)`,
			"ALTER TABLE public.settings OWNER TO " + quotedRole,
			"ALTER TABLE public.clients OWNER TO " + quotedRole,
			"ALTER SEQUENCE public.settings_id_seq OWNER TO " + quotedRole,
			"ALTER SEQUENCE public.clients_id_seq OWNER TO " + quotedRole,
			`INSERT INTO public.settings(key, value) VALUES ('postgresAutoMaintenanceEnabled', 'false'), ('postgresAutoMaintenanceTime', '04:15')`,
		} {
			if _, err := adminConn.Exec(ctx, q); err != nil {
				t.Fatalf("seed table (%s): %v", q, err)
			}
		}
	}
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(roleName, password)
	panelDSN = u.String()
	return adminConn, adminDSN, panelDSN, roleName, dbName, dataDir
}

func makeAdminReqFromSession(t *testing.T, session *PreflightSession, dataDir, toolVersion string) AdminRequest {
	t.Helper()
	return AdminRequest{
		Port:            session.Config.Port,
		Database:        session.Config.Database,
		PanelRole:       session.Config.User,
		PanelPID:        session.PanelPID,
		PanelDBOID:      session.DatabaseOID,
		PanelRelOID:     session.RelationOID,
		PanelMajor:      session.ServerMajor,
		PanelAppName:    session.AppName,
		IsUnixSocket:    session.Config.IsUnixSocket(),
		SocketHost:      session.Config.Host,
		ExplicitDataDir: dataDir,
		ToolVersion:     toolVersion,
	}
}

func TestPreflightAndProvisionRestrictedOwner(t *testing.T) {
	adminConn, _, panelDSN, roleName, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
	stateDir := t.TempDir()
	t.Setenv(StateDirEnv, stateDir)
	toolPath := pgRepackPathForTest(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	toolVer, err := ReadPgRepackBinaryVersion(ctx, toolPath)
	if err != nil {
		t.Fatalf("ReadPgRepackBinaryVersion: %v", err)
	}

	session, err := OpenPreflightSession(ctx, panelDSN)
	if err != nil {
		t.Fatalf("OpenPreflightSession: %v", err)
	}
	defer session.Close()
	if session.Settings.Enabled || session.Settings.Time != "04:15" {
		t.Fatalf("unexpected preflight settings: %+v", session.Settings)
	}

	req := makeAdminReqFromSession(t, session, dataDir, "")
	inspected, err := InspectLocalClusterAsAdmin(ctx, req)
	if err != nil {
		t.Fatalf("InspectLocalClusterAsAdmin: %v", err)
	}
	if inspected.PgstattupleInstalled || inspected.PgRepackInstalled || inspected.DataDirFuncValid {
		t.Fatalf("fresh DB unexpectedly reported pre-installed objects: %+v", inspected)
	}
	if inspected.DataDir == "" || inspected.SystemIdentifier == "" || len(inspected.ACLPaths) < 2 {
		t.Fatalf("incomplete admin inspect result: %+v", inspected)
	}

	req.ToolVersion = toolVer
	prov, err := ProvisionDatabaseAsAdmin(ctx, req)
	if err != nil {
		t.Fatalf("ProvisionDatabaseAsAdmin: %v", err)
	}
	if !prov.PgstattupleInstalled || !prov.PgRepackInstalled || prov.PgRepackVersion != toolVer || !prov.DataDirFuncValid {
		t.Fatalf("provision did not install expected objects: %+v", prov)
	}
	session.Close()

	var publicExec, roleExec bool
	if err := adminConn.QueryRow(ctx, `SELECT
		pg_catalog.has_function_privilege('public', 'pg_catalog.xui_maintenance_data_directory()', 'EXECUTE'),
		pg_catalog.has_function_privilege($1, 'pg_catalog.xui_maintenance_data_directory()', 'EXECUTE')`,
		roleName).Scan(&publicExec, &roleExec); err != nil {
		t.Fatal(err)
	}
	if publicExec || !roleExec {
		t.Fatalf("xui_maintenance_data_directory privileges: public=%t role=%t, want false/true", publicExec, roleExec)
	}

	t.Setenv(DSNEnv, panelDSN)
	t.Setenv(DataDirEnv, prov.DataDir)
	t.Setenv(PGRepackEnv, toolPath)
	cfg, err := LoadRunnerConfig()
	if err != nil {
		t.Fatalf("LoadRunnerConfig: %v", err)
	}
	enrollment, state, err := Enroll(ctx, cfg)
	if err != nil {
		t.Fatalf("Enroll after provision: %v", err)
	}

	// Verify HostStatus never leaks secrets and requires a fresh observation before Ready.
	envFile := filepath.Join(t.TempDir(), "x-ui")
	if err := os.WriteFile(envFile, []byte("XUI_DB_TYPE=postgres\nXUI_DB_DSN="+panelDSN+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stBefore := InspectHostStatus(ctx, envFile)
	if !stBefore.EnrolledMatchesPanel || stBefore.RunnerObservedFresh || stBefore.PanelStatus != StatusDisabled {
		t.Fatalf("status before enable/observation = %+v", stBefore)
	}
	if strings.Contains(stBefore.PreflightGuidance, "Provision-Secret-Password") {
		t.Fatalf("status leaked credentials: %+v", stBefore)
	}

	// Seed a verified success + cooldown and confirm repeat provision + enroll preserves them.
	observedAt := time.Now().UTC().Truncate(time.Second)
	state.Outcome = OutcomeCompletedVerified
	state.LastAttemptLocalDate = "2026-12-24"
	state.LastAttemptUTC = observedAt.Add(-time.Minute)
	state.LastSuccessUTC = observedAt.Add(-time.Minute)
	state.LastObservedUTC = observedAt
	if err := WriteState(StatePath(), state); err != nil {
		t.Fatal(err)
	}
	session2, err := OpenPreflightSession(ctx, panelDSN)
	if err != nil {
		t.Fatalf("repeat OpenPreflightSession: %v", err)
	}
	defer session2.Close()
	if _, err := ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session2, dataDir, toolVer)); err != nil {
		t.Fatalf("repeat ProvisionDatabaseAsAdmin: %v", err)
	}
	session2.Close()
	_, reEnrolled, err := Enroll(ctx, cfg)
	if err != nil {
		t.Fatalf("repeat Enroll: %v", err)
	}
	if reEnrolled.EnrolledTarget != TargetKey(enrollment) || !reEnrolled.LastSuccessUTC.Equal(state.LastSuccessUTC) ||
		reEnrolled.LastAttemptLocalDate != "2026-12-24" || reEnrolled.Outcome != OutcomeCompletedVerified {
		t.Fatalf("repeat enroll lost cooldown/verified state: got=%+v want=%+v", reEnrolled, state)
	}
}

func TestPreflightRejectsPrivilegedCustomSchemaAndUnexpectedObjects(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	t.Run("remote DSN rejected without leaking password", func(t *testing.T) {
		t.Setenv(StateDirEnv, t.TempDir())
		_, err := OpenPreflightSession(ctx, "postgres://xui:SuperSecretValue123@192.0.2.10:5432/xui?sslmode=disable")
		var se *SetupError
		if !errors.As(err, &se) || se.Reason != "invalid_or_remote_dsn" {
			t.Fatalf("remote DSN err = %v, want SetupError(invalid_or_remote_dsn)", err)
		}
		if strings.Contains(err.Error(), "SuperSecretValue123") {
			t.Fatalf("error leaked password: %v", err)
		}
	})

	t.Run("privileged legacy roles rejected before provisioning", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			roleSQL string
		}{
			{name: "superuser", roleSQL: "LOGIN SUPERUSER"},
			{name: "createrole", roleSQL: "LOGIN NOSUPERUSER CREATEROLE"},
			{name: "createdb", roleSQL: "LOGIN NOSUPERUSER CREATEDB"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(StateDirEnv, t.TempDir())
				_, _, panelDSN, _, _, _ := setupDisposableProvisionDB(t, tc.roleSQL, true)
				_, err := OpenPreflightSession(ctx, panelDSN)
				var se *SetupError
				if !errors.As(err, &se) || se.Reason != "privileged_role_rejected" {
					t.Fatalf("%s err = %v, want SetupError(privileged_role_rejected)", tc.name, err)
				}
			})
		}
	})

	t.Run("custom non-public clients schema rejected safely", func(t *testing.T) {
		t.Setenv(StateDirEnv, t.TempDir())
		adminConn, _, panelDSN, roleName, _, _ := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", false)
		quotedRole := pgx.Identifier{roleName}.Sanitize()
		for _, q := range []string{
			"CREATE SCHEMA custom_app AUTHORIZATION " + quotedRole,
			"ALTER ROLE " + quotedRole + " SET search_path = custom_app, public",
			"CREATE TABLE custom_app.clients (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE)",
			"ALTER TABLE custom_app.clients OWNER TO " + quotedRole,
		} {
			if _, err := adminConn.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		_, err := OpenPreflightSession(ctx, panelDSN)
		var se *SetupError
		if !errors.As(err, &se) || se.Reason != "custom_clients_schema_unsupported" {
			t.Fatalf("custom schema err = %v, want SetupError(custom_clients_schema_unsupported)", err)
		}
	})

	t.Run("unexpected repack schema and data_dir function are not replaced", func(t *testing.T) {
		t.Setenv(StateDirEnv, t.TempDir())
		adminConn, _, panelDSN, _, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
		if _, err := adminConn.Exec(ctx, `CREATE SCHEMA repack; CREATE TABLE repack.sentinel(id int);`); err != nil {
			t.Fatal(err)
		}
		session, err := OpenPreflightSession(ctx, panelDSN)
		if err != nil {
			t.Fatalf("OpenPreflightSession: %v", err)
		}
		defer session.Close()
		_, err = InspectLocalClusterAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, ""))
		var se *SetupError
		if !errors.As(err, &se) || se.Reason != "unexpected_repack_schema" {
			t.Fatalf("unexpected repack schema err = %v, want unexpected_repack_schema", err)
		}
		var sentinelExists bool
		if err := adminConn.QueryRow(ctx, `SELECT to_regclass('repack.sentinel') IS NOT NULL`).Scan(&sentinelExists); err != nil || !sentinelExists {
			t.Fatalf("unexpected repack schema was modified: exists=%t err=%v", sentinelExists, err)
		}
		if _, err := adminConn.Exec(ctx, `DROP SCHEMA repack CASCADE`); err != nil {
			t.Fatal(err)
		}
		if _, err := adminConn.Exec(ctx, `CREATE FUNCTION pg_catalog.xui_maintenance_data_directory() RETURNS text
			LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
			RETURN '/tmp/unexpected-sentinel'`); err != nil {
			t.Fatal(err)
		}
		_, err = InspectLocalClusterAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, ""))
		if !errors.As(err, &se) || se.Reason != "unexpected_data_directory_function" {
			t.Fatalf("unexpected data_dir func err = %v, want unexpected_data_directory_function", err)
		}
		var retVal string
		if err := adminConn.QueryRow(ctx, `SELECT pg_catalog.xui_maintenance_data_directory()`).Scan(&retVal); err != nil || retVal != "/tmp/unexpected-sentinel" {
			t.Fatalf("unexpected data_dir function was replaced: %q, %v", retVal, err)
		}
	})
}

func TestProvisionAndEnrollCoordinateWithActiveOperations(t *testing.T) {
	adminConn, adminDSN, panelDSN, roleName, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
	stateDir := t.TempDir()
	t.Setenv(StateDirEnv, stateDir)
	toolPath := pgRepackPathForTest(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	toolVer, err := ReadPgRepackBinaryVersion(ctx, toolPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pre-existing backup (shared backup/compaction lock before host lock exists) blocks provisioning.
	backupCoord, err := database.AcquirePostgresCoordination(ctx, adminDSN, false)
	if err != nil {
		t.Fatalf("hold backup coordination: %v", err)
	}
	session, err := OpenPreflightSession(ctx, panelDSN)
	if err != nil {
		_ = backupCoord.Close()
		t.Fatalf("OpenPreflightSession: %v", err)
	}
	provCtx, cancelProv := context.WithTimeout(ctx, 400*time.Millisecond)
	_, err = ProvisionDatabaseAsAdmin(provCtx, makeAdminReqFromSession(t, session, dataDir, toolVer))
	cancelProv()
	var se *SetupError
	if !errors.As(err, &se) || se.Reason != "database_operation_active" {
		session.Close()
		_ = backupCoord.Close()
		t.Fatalf("provision during active backup err = %v, want database_operation_active", err)
	}
	if err := backupCoord.Close(); err != nil {
		session.Close()
		t.Fatal(err)
	}

	// Provision cleanly once backup ends.
	prov, err := ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, toolVer))
	if err != nil {
		session.Close()
		t.Fatalf("ProvisionDatabaseAsAdmin after backup release: %v", err)
	}
	session.Close()

	// 2. Pre-existing backup also blocks first-time Enroll before host lock existed.
	t.Setenv(DSNEnv, panelDSN)
	t.Setenv(DataDirEnv, prov.DataDir)
	t.Setenv(PGRepackEnv, toolPath)
	cfg, err := LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	backupCoord2, err := database.AcquirePostgresCoordination(ctx, adminDSN, false)
	if err != nil {
		t.Fatal(err)
	}
	enrollCtx, cancelEnroll := context.WithTimeout(ctx, 400*time.Millisecond)
	_, _, err = Enroll(enrollCtx, cfg)
	cancelEnroll()
	_ = backupCoord2.Close()
	if err == nil || !errors.Is(err, database.ErrBackupCompactionBusy) {
		t.Fatalf("first-time Enroll during active backup = %v, want ErrBackupCompactionBusy", err)
	}

	if _, err := os.Lstat(hostLockPath(cfg.Host, cfg.Port, cfg.Database)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected first-time enrollment left a host lock: %v", err)
	}

	// 3. Pending restore blocks preflight and enrollment.
	quotedRole := pgx.Identifier{roleName}.Sanitize()
	if _, err := adminConn.Exec(ctx, "CREATE SCHEMA xui_maintenance AUTHORIZATION "+quotedRole+
		"; CREATE TABLE xui_maintenance.restore_pending (id int); ALTER TABLE xui_maintenance.restore_pending OWNER TO "+quotedRole+
		"; INSERT INTO xui_maintenance.restore_pending VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPreflightSession(ctx, panelDSN); !errors.As(err, &se) || se.Reason != "restore_pending" {
		t.Fatalf("preflight during restore_pending = %v, want restore_pending", err)
	}
	if _, _, err := Enroll(ctx, cfg); err == nil || !strings.Contains(err.Error(), "restore is pending") {
		t.Fatalf("Enroll during restore_pending = %v, want restore pending refusal", err)
	}
	if _, err := adminConn.Exec(ctx, `DROP SCHEMA xui_maintenance CASCADE`); err != nil {
		t.Fatal(err)
	}

	// 4. Active and stale compaction markers block setup without auto-clearing markers.
	marker, err := BeginMarker(CompactionMarkerPath(), "compaction", "active-op", "1:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPreflightSession(ctx, panelDSN); !errors.As(err, &se) || se.Reason != "maintenance_active" {
		_ = marker.Complete()
		t.Fatalf("preflight during active marker = %v, want maintenance_active", err)
	}
	_ = marker.Abandon()
	if _, err := OpenPreflightSession(ctx, panelDSN); !errors.As(err, &se) || se.Reason != "recovery_required" {
		t.Fatalf("preflight with stale marker = %v, want recovery_required", err)
	}
	if InspectMarker(CompactionMarkerPath()).State != MarkerStale {
		t.Fatal("stale compaction marker was unexpectedly cleared during setup refusal")
	}
}
