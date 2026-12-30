package pgmaintenance

import (
	"context"
	"errors"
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

// requireMaintenanceHost skips where the package answers unsupported_host before it looks at anything else.
func requireMaintenanceHost(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" || isContainerHost() {
		t.Skip("requires non-container Linux host")
	}
}

func setupDisposableProvisionDB(t *testing.T, roleSQL string, createPublicTables bool) (adminConn *pgx.Conn, adminDSN, panelDSN, roleName, dbName, dataDir string) {
	t.Helper()
	requireMaintenanceHost(t)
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
		requireMaintenanceHost(t)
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
	if _, _, err := Enroll(ctx, cfg); err == nil || !errors.Is(err, database.ErrPostgresRestorePending) {
		t.Fatalf("Enroll during restore_pending = %v, want ErrPostgresRestorePending", err)
	}
	for _, p := range []string{EnrollmentPath(), StatePath(), hostLockPath(cfg.Host, cfg.Port, cfg.Database)} {
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("rejected restore_pending enrollment left %s behind: %v", p, statErr)
		}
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

func TestProvisionRepackDenyByDefaultACLsAndSafety(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	toolPath := pgRepackPathForTest(t)
	toolVer, err := ReadPgRepackBinaryVersion(ctx, toolPath)
	if err != nil {
		t.Fatal(err)
	}

	assertRepackPrivileges := func(t *testing.T, adminConn *pgx.Conn, panelRole, unrelatedRole string) {
		t.Helper()
		allowOIDs := make(map[uint32]bool, len(OwnerModeRepackFunctions))
		for _, sig := range OwnerModeRepackFunctions {
			var oid int64
			if err := adminConn.QueryRow(ctx, `SELECT pg_catalog.to_regprocedure($1)::oid::bigint`, sig).Scan(&oid); err != nil {
				t.Fatalf("resolve allowlisted %s: %v", sig, err)
			}
			allowOIDs[uint32(oid)] = true
		}

		rows, err := adminConn.Query(ctx, `SELECT
			p.oid::bigint,
			pg_catalog.format('%I.%I(%s)', n.nspname, p.proname, pg_catalog.pg_get_function_identity_arguments(p.oid)),
			pg_catalog.has_function_privilege($1, p.oid, 'EXECUTE'),
			pg_catalog.has_function_privilege('public', p.oid, 'EXECUTE'),
			pg_catalog.has_function_privilege($2, p.oid, 'EXECUTE')
		FROM pg_catalog.pg_extension e
		JOIN pg_catalog.pg_depend d ON d.refclassid = 'pg_catalog.pg_extension'::pg_catalog.regclass
			AND d.refobjid = e.oid AND d.deptype = 'e'
			AND d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass
		JOIN pg_catalog.pg_proc p ON p.oid = d.objid
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		WHERE e.extname = 'pg_repack'`, panelRole, unrelatedRole)
		if err != nil {
			t.Fatalf("query repack privileges: %v", err)
		}

		allowCount, nonAllowCount := 0, 0
		for rows.Next() {
			var oid int64
			var ident string
			var panelExec, publicExec, unrelatedExec bool
			if err := rows.Scan(&oid, &ident, &panelExec, &publicExec, &unrelatedExec); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			wantPanel := allowOIDs[uint32(oid)]
			if wantPanel {
				allowCount++
			} else {
				nonAllowCount++
			}
			if publicExec || unrelatedExec || panelExec != wantPanel {
				rows.Close()
				t.Fatalf("function %s privileges panel=%t public=%t unrelated=%t (want panel=%t public=false unrelated=false)",
					ident, panelExec, publicExec, unrelatedExec, wantPanel)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()

		if allowCount != len(OwnerModeRepackFunctions) || nonAllowCount == 0 {
			t.Fatalf("unexpected function counts: allow=%d nonAllow=%d", allowCount, nonAllowCount)
		}
		var unrelatedUsage bool
		if err := adminConn.QueryRow(ctx, `SELECT pg_catalog.has_schema_privilege($1, 'repack', 'USAGE')`, unrelatedRole).Scan(&unrelatedUsage); err != nil || unrelatedUsage {
			t.Fatalf("unrelated role schema usage = %t, err=%v", unrelatedUsage, err)
		}
	}

	createUnrelatedRole := func(t *testing.T, adminConn *pgx.Conn) string {
		t.Helper()
		name := fmt.Sprintf("xui_unrel_%d_%d", os.Getpid(), time.Now().UnixNano()%1000000)
		quoted := pgx.Identifier{name}.Sanitize()
		if _, err := adminConn.Exec(ctx, "CREATE ROLE "+quoted+" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = adminConn.Exec(cctx, "DROP ROLE IF EXISTS "+quoted)
		})
		return name
	}

	t.Run("fresh extension enforces deny-by-default and leaves unrelated functions intact", func(t *testing.T) {
		t.Setenv(StateDirEnv, t.TempDir())
		adminConn, _, panelDSN, panelRole, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
		unrelatedRole := createUnrelatedRole(t, adminConn)
		if _, err := adminConn.Exec(ctx, `CREATE FUNCTION public.user_unrelated_fn() RETURNS int LANGUAGE sql AS 'SELECT 1'`); err != nil {
			t.Fatal(err)
		}

		session, err := OpenPreflightSession(ctx, panelDSN)
		if err != nil {
			t.Fatalf("OpenPreflightSession: %v", err)
		}
		defer session.Close()
		if _, err := ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, toolVer)); err != nil {
			t.Fatalf("ProvisionDatabaseAsAdmin: %v", err)
		}
		assertRepackPrivileges(t, adminConn, panelRole, unrelatedRole)

		// Repeat setup is idempotent and leaves all privileges unchanged.
		if _, err := ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, toolVer)); err != nil {
			t.Fatalf("repeat ProvisionDatabaseAsAdmin: %v", err)
		}
		assertRepackPrivileges(t, adminConn, panelRole, unrelatedRole)

		var pubUnrelated, roleUnrelated bool
		if err := adminConn.QueryRow(ctx, `SELECT
			pg_catalog.has_function_privilege('public', 'public.user_unrelated_fn()'::regprocedure, 'EXECUTE'),
			pg_catalog.has_function_privilege($1, 'public.user_unrelated_fn()'::regprocedure, 'EXECUTE')`, unrelatedRole).Scan(&pubUnrelated, &roleUnrelated); err != nil || !pubUnrelated || !roleUnrelated {
			t.Fatalf("unrelated public function privileges altered: public=%t unrelated=%t err=%v", pubUnrelated, roleUnrelated, err)
		}
	})

	t.Run("pre-existing extension preserves unrelated repack-schema function and refuses unsafe explicit grants", func(t *testing.T) {
		t.Setenv(StateDirEnv, t.TempDir())
		adminConn, _, panelDSN, panelRole, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
		unrelatedRole := createUnrelatedRole(t, adminConn)
		if _, err := adminConn.Exec(ctx, `CREATE EXTENSION pg_repack`); err != nil {
			t.Fatal(err)
		}
		if _, err := adminConn.Exec(ctx, `CREATE FUNCTION repack.user_unrelated_helper() RETURNS int LANGUAGE sql AS 'SELECT 7'`); err != nil {
			t.Fatal(err)
		}

		session, err := OpenPreflightSession(ctx, panelDSN)
		if err != nil {
			t.Fatalf("OpenPreflightSession: %v", err)
		}
		defer session.Close()
		if _, err := ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, toolVer)); err != nil {
			t.Fatalf("ProvisionDatabaseAsAdmin on pre-existing extension: %v", err)
		}
		assertRepackPrivileges(t, adminConn, panelRole, unrelatedRole)

		// Unrelated user function inside schema repack must keep its default PUBLIC EXECUTE.
		var userFnPub bool
		if err := adminConn.QueryRow(ctx, `SELECT pg_catalog.has_function_privilege('public', 'repack.user_unrelated_helper()'::regprocedure, 'EXECUTE')`).Scan(&userFnPub); err != nil || !userFnPub {
			t.Fatalf("unrelated user function in repack schema was revoked: public=%t err=%v", userFnPub, err)
		}

		// Explicit grant on non-allowlisted function to panel role must be refused with actionable guidance.
		var nonAllowSig string
		if err := adminConn.QueryRow(ctx, `SELECT pg_catalog.format('%I.%I(%s)', n.nspname, p.proname, pg_catalog.pg_get_function_identity_arguments(p.oid))
			FROM pg_catalog.pg_extension e
			JOIN pg_catalog.pg_depend d ON d.refobjid = e.oid AND d.deptype = 'e' AND d.classid = 'pg_catalog.pg_proc'::regclass
			JOIN pg_catalog.pg_proc p ON p.oid = d.objid
			JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
			WHERE e.extname = 'pg_repack' AND p.proname = 'repack_index_swap' LIMIT 1`).Scan(&nonAllowSig); err != nil {
			t.Fatalf("find non-allowlisted pg_repack function: %v", err)
		}
		quotedPanel := pgx.Identifier{panelRole}.Sanitize()
		quotedUnrel := pgx.Identifier{unrelatedRole}.Sanitize()
		if _, err := adminConn.Exec(ctx, "GRANT EXECUTE ON FUNCTION "+nonAllowSig+" TO "+quotedPanel); err != nil {
			t.Fatal(err)
		}
		_, err = ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, toolVer))
		var se *SetupError
		if !errors.As(err, &se) || se.Reason != "unsafe_repack_function_acl" || !strings.Contains(se.Guidance, "REVOKE EXECUTE") {
			t.Fatalf("explicit non-allowlisted grant to panel role err = %v, want unsafe_repack_function_acl", err)
		}
		if _, err := adminConn.Exec(ctx, "REVOKE EXECUTE ON FUNCTION "+nonAllowSig+" FROM "+quotedPanel); err != nil {
			t.Fatal(err)
		}

		// Explicit grant on non-allowlisted function to unrelated non-superuser role must also be refused.
		if _, err := adminConn.Exec(ctx, "GRANT EXECUTE ON FUNCTION "+nonAllowSig+" TO "+quotedUnrel); err != nil {
			t.Fatal(err)
		}
		_, err = ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, toolVer))
		if !errors.As(err, &se) || se.Reason != "unsafe_repack_function_acl" {
			t.Fatalf("explicit non-allowlisted grant to unrelated role err = %v, want unsafe_repack_function_acl", err)
		}
		if _, err := adminConn.Exec(ctx, "REVOKE EXECUTE ON FUNCTION "+nonAllowSig+" FROM "+quotedUnrel); err != nil {
			t.Fatal(err)
		}

		// Shared schema privilege to unrelated role must be refused.
		if _, err := adminConn.Exec(ctx, "GRANT USAGE ON SCHEMA repack TO "+quotedUnrel); err != nil {
			t.Fatal(err)
		}
		_, err = ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, toolVer))
		if !errors.As(err, &se) || se.Reason != "incompatible_repack_deployment" {
			t.Fatalf("shared repack schema err = %v, want incompatible_repack_deployment", err)
		}
		if _, err := adminConn.Exec(ctx, "REVOKE USAGE ON SCHEMA repack FROM "+quotedUnrel); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSandboxReadinessVerificationAndStatus(t *testing.T) {
	adminConn, _, panelDSN, panelRole, _, dataDir := setupDisposableProvisionDB(t, "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE", true)
	stateDir := t.TempDir()
	t.Setenv(StateDirEnv, stateDir)
	toolPath := pgRepackPathForTest(t)

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	toolVer, err := ReadPgRepackBinaryVersion(ctx, toolPath)
	if err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(t.TempDir(), "x-ui")
	if err := os.WriteFile(envPath, []byte("XUI_DB_TYPE=postgres\nXUI_DB_DSN="+panelDSN+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	session, err := OpenPreflightSession(ctx, panelDSN)
	if err != nil {
		t.Fatalf("OpenPreflightSession: %v", err)
	}
	prov, err := ProvisionDatabaseAsAdmin(ctx, makeAdminReqFromSession(t, session, dataDir, toolVer))
	session.Close()
	if err != nil {
		t.Fatalf("ProvisionDatabaseAsAdmin: %v", err)
	}

	t.Setenv(DSNEnv, panelDSN)
	t.Setenv(DataDirEnv, prov.DataDir)
	t.Setenv(PGRepackEnv, toolPath)
	cfg, err := LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Enroll(ctx, cfg); err != nil {
		t.Fatalf("Enroll: %v", err)
	}

	// 1. Missing or wrong-version pg_repack in sandbox fails first observation without rewriting clients or spending attempt.
	badStub := filepath.Join(t.TempDir(), "pg_repack_old")
	if err := os.WriteFile(badStub, []byte("#!/bin/sh\necho 'pg_repack 1.4.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(PGRepackEnv, badStub)
	stBadVer, err := NewRunner().Run(ctx)
	if err != nil || stBadVer.Outcome != OutcomePreflightFailed || stBadVer.Reason != "pg_repack_version_mismatch" || stBadVer.LastAttemptLocalDate != "" {
		t.Fatalf("wrong-version sandbox tick = %+v, err=%v", stBadVer, err)
	}
	statusBad := InspectHostStatus(ctx, envPath)
	if statusBad.RunnerObservedFresh || statusBad.EnrollmentHealthy {
		t.Fatalf("failed sandbox observation reported fresh/healthy: %+v", statusBad)
	}

	// Missing/inaccessible executable must also record preflight_failed.
	t.Setenv(PGRepackEnv, filepath.Join(t.TempDir(), "missing-pg-repack"))
	if _, err := NewRunner().Run(ctx); err == nil {
		t.Fatal("missing pg_repack executable unexpectedly succeeded")
	}
	if persisted, err := ReadState(StatePath()); err != nil || persisted.Outcome != OutcomePreflightFailed || persisted.Reason != "pg_repack_tool_unavailable" {
		t.Fatalf("missing executable state = %+v, err=%v", persisted, err)
	}

	// Repeat Enroll must NOT silently reset preflight_failed back to ready.
	t.Setenv(PGRepackEnv, toolPath)
	cfg, err = LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, reState, err := Enroll(ctx, cfg); err != nil || reState.Outcome != OutcomePreflightFailed {
		t.Fatalf("repeat Enroll wiped failed outcome: state=%+v err=%v", reState, err)
	}

	// Restoring valid tool allows bounded sandbox readiness check to pass and promote to ready.
	var filenodeBefore int64
	if err := adminConn.QueryRow(ctx, `SELECT pg_relation_filenode('public.clients'::regclass)::bigint`).Scan(&filenodeBefore); err != nil {
		t.Fatal(err)
	}
	stGood, err := NewRunner().Run(ctx)
	if err != nil || stGood.Outcome != OutcomeDisabled || stGood.LastAttemptLocalDate != "" {
		t.Fatalf("recovered sandbox observation = %+v, err=%v", stGood, err)
	}
	persistedGood, err := ReadState(StatePath())
	if err != nil || persistedGood.Outcome != OutcomeReady || persistedGood.LastObservedUTC.IsZero() {
		t.Fatalf("persisted healthy state = %+v, err=%v", persistedGood, err)
	}
	var filenodeAfter int64
	if err := adminConn.QueryRow(ctx, `SELECT pg_relation_filenode('public.clients'::regclass)::bigint`).Scan(&filenodeAfter); err != nil || filenodeAfter != filenodeBefore {
		t.Fatalf("sandbox readiness rewrote clients filenode %d -> %d", filenodeBefore, filenodeAfter)
	}
	statusHealthy := InspectHostStatus(ctx, envPath)
	if !statusHealthy.EnrolledMatchesDB || !statusHealthy.EnrolledMatchesPanel || !statusHealthy.RunnerObservedFresh || !statusHealthy.EnrollmentHealthy {
		t.Fatalf("healthy status mismatch: %+v", statusHealthy)
	}

	// 2. Role escalation after enrollment fails sandbox check and reports stored enabled switch independently.
	if _, err := adminConn.Exec(ctx, `UPDATE public.settings SET value = 'true' WHERE key = 'postgresAutoMaintenanceEnabled'`); err != nil {
		t.Fatal(err)
	}
	quotedPanel := pgx.Identifier{panelRole}.Sanitize()
	if _, err := adminConn.Exec(ctx, "ALTER ROLE "+quotedPanel+" CREATEDB"); err != nil {
		t.Fatal(err)
	}
	statusEscalated := InspectHostStatus(ctx, envPath)
	if !statusEscalated.SettingEnabled || statusEscalated.PreflightOK || statusEscalated.PreflightReason != "privileged_role_rejected" || statusEscalated.PanelStatus == StatusDisabled {
		t.Fatalf("enabled setting with preflight failure status = %+v", statusEscalated)
	}
	if _, err := NewRunner().Run(ctx); err == nil {
		t.Fatal("escalated role unexpectedly passed runner")
	}
	if escalatedState, err := ReadState(StatePath()); err != nil || escalatedState.Outcome != OutcomePreflightFailed || escalatedState.Reason != "privileged_role_rejected" {
		t.Fatalf("escalated role state = %+v, err=%v", escalatedState, err)
	}
	if _, err := adminConn.Exec(ctx, "ALTER ROLE "+quotedPanel+" NOCREATEDB"); err != nil {
		t.Fatal(err)
	}
	if _, err := adminConn.Exec(ctx, `UPDATE public.settings SET value = 'false' WHERE key = 'postgresAutoMaintenanceEnabled'`); err != nil {
		t.Fatal(err)
	}
	// Recover cleanly back to healthy before testing clients table replacement.
	if _, err := NewRunner().Run(ctx); err != nil {
		t.Fatalf("recover runner after role restored: %v", err)
	}

	// 3. Replacing public.clients in the same database breaks relation match while preserving DB match distinction.
	if _, err := adminConn.Exec(ctx, `DROP TABLE public.clients;
		CREATE TABLE public.clients (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE);
		ALTER TABLE public.clients OWNER TO `+quotedPanel); err != nil {
		t.Fatal(err)
	}
	statusReplaced := InspectHostStatus(ctx, envPath)
	if !statusReplaced.EnrolledMatchesDB || statusReplaced.EnrolledMatchesPanel || statusReplaced.EnrollmentHealthy || statusReplaced.RunnerObservedFresh {
		t.Fatalf("replaced clients status did not distinguish DB match from relation/health: %+v", statusReplaced)
	}
	stReplaced, err := NewRunner().Run(ctx)
	if err != nil || stReplaced.Outcome != OutcomePreflightFailed || stReplaced.Reason != "target_identity_mismatch" {
		t.Fatalf("disabled tick on replaced clients = %+v, err=%v", stReplaced, err)
	}
}
