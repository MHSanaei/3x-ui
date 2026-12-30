package pgmaintenance

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

var pgMaintenanceTestSeq atomic.Uint64

type maintenanceTestDB struct {
	dsn     string
	conn    *pgx.Conn
	baseCfg *pgx.ConnConfig
	dbname  string
}

func newMaintenanceTestDB(t *testing.T) *maintenanceTestDB {
	t.Helper()
	baseURL := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if baseURL == "" {
		t.Skip("set XUI_TEST_PG_DSN to run PostgreSQL maintenance integration tests")
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse XUI_TEST_PG_DSN: %v", err)
	}
	cfg, err := pgx.ParseConfig(baseURL)
	if err != nil {
		t.Fatalf("parse admin config: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect admin PostgreSQL: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	seq := pgMaintenanceTestSeq.Add(1)
	dbname := fmt.Sprintf("xui_maint_%d_%d", os.Getpid(), seq)
	quoted := pgx.Identifier{dbname}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+quoted); err != nil {
		t.Fatalf("create disposable database: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cleanupConn, err := pgx.ConnectConfig(cleanupCtx, cfg)
		if err != nil {
			t.Errorf("cleanup connect: %v", err)
			return
		}
		defer cleanupConn.Close(cleanupCtx)
		if _, err := cleanupConn.Exec(cleanupCtx, "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)"); err != nil {
			t.Errorf("drop disposable database: %v", err)
		}
	})
	u.Path = "/" + dbname
	dsn := u.String()
	dbCfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.ConnectConfig(ctx, dbCfg)
	if err != nil {
		t.Fatalf("connect disposable database: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return &maintenanceTestDB{dsn: dsn, conn: conn, baseCfg: cfg, dbname: dbname}
}

func pgRepackPathForTest(t *testing.T) string {
	t.Helper()
	if configured := strings.TrimSpace(os.Getenv(PGRepackEnv)); configured != "" {
		return configured
	}
	if path, err := exec.LookPath("pg_repack"); err == nil {
		return path
	}
	if _, err := os.Stat("/usr/bin/pg_repack"); err == nil {
		return "/usr/bin/pg_repack"
	}
	t.Skip("pg_repack executable is not installed")
	return ""
}

func seedMaintenanceFixture(t *testing.T, conn *pgx.Conn, relationBytes int64) {
	t.Helper()
	ctx := context.Background()
	for _, statement := range []string{
		`CREATE EXTENSION IF NOT EXISTS pgstattuple`,
		`CREATE EXTENSION IF NOT EXISTS pg_repack`,
		`CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL)`,
		`CREATE TABLE public.groups (id bigserial PRIMARY KEY, name text NOT NULL UNIQUE)`,
		`CREATE TABLE public.clients (
			id bigserial PRIMARY KEY,
			email text NOT NULL UNIQUE,
			sub_id text NOT NULL,
			uuid text NOT NULL,
			comment text NOT NULL,
			enable boolean NOT NULL DEFAULT true,
			group_id bigint REFERENCES public.groups(id)
		)`,
		`CREATE INDEX clients_sub_id_idx ON public.clients(sub_id)`,
		`CREATE TABLE public.clients_control AS TABLE public.clients`,
		`INSERT INTO public.groups(name) VALUES ('g1'), ('g2'), ('g3')`,
	} {
		if _, err := conn.Exec(ctx, statement); err != nil {
			t.Fatalf("fixture schema: %v", err)
		}
	}
	// ~1.6 KB inline rows stay in the main heap (not TOAST), so the main heap
	// and total relation exceed 64 MiB while pgstattuple_approx sees the retained bloat.
	const rows = int64(52000)
	if _, err := conn.Exec(ctx, `INSERT INTO public.clients(email, sub_id, uuid, comment, group_id)
		SELECT 'client-' || i || '@example.test', 'sub-' || i,
		       '00000000-0000-4000-8000-' || lpad(i::text, 12, '0'),
		       (SELECT string_agg(md5(i::text || ':' || g::text), '')
		        FROM generate_series(1, 48) AS g),
		       1 + (i % 3)
		FROM generate_series(1, $1) AS i`, rows); err != nil {
		t.Fatalf("seed clients: %v", err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM public.clients WHERE id <= (SELECT max(id) * 95 / 100 FROM public.clients)`); err != nil {
		t.Fatalf("delete clients: %v", err)
	}
	if _, err := conn.Exec(ctx, `TRUNCATE public.clients_control;
		INSERT INTO public.clients_control SELECT * FROM public.clients`); err != nil {
		t.Fatalf("copy control: %v", err)
	}
	if _, err := conn.Exec(ctx, `VACUUM (ANALYZE) public.clients`); err != nil {
		t.Fatalf("vacuum fixture: %v", err)
	}
	var relationSize int64
	if err := conn.QueryRow(ctx, `SELECT pg_total_relation_size('public.clients')`).Scan(&relationSize); err != nil {
		t.Fatal(err)
	}
	if relationSize < AutoMinRelationBytes {
		t.Fatalf("fixture relation size %d below 64 MiB threshold", relationSize)
	}
}

func setMaintenanceSettings(t *testing.T, conn *pgx.Conn, enabled bool, schedule string) {
	t.Helper()
	enabledText := "false"
	if enabled {
		enabledText = "true"
	}
	if _, err := conn.Exec(context.Background(), `DELETE FROM public.settings WHERE key IN ($1,$2)`, EnabledSettingKey, TimeSettingKey); err != nil {
		t.Fatalf("clear maintenance settings: %v", err)
	}
	if _, err := conn.Exec(context.Background(), `INSERT INTO public.settings(key,value) VALUES ($1,$3), ($2,$4)`,
		EnabledSettingKey, TimeSettingKey, enabledText, schedule); err != nil {
		t.Fatalf("set maintenance settings: %v", err)
	}
}

func prepareMaintenanceRunner(t *testing.T, db *maintenanceTestDB, fixedNow time.Time) (*Runner, *RunnerConfig) {
	t.Helper()
	stateDir := t.TempDir()
	t.Setenv(StateDirEnv, stateDir)
	runnerDSN, dataDir := testpg.MaintenanceOwner(t, db.conn, db.dsn)
	t.Setenv(DSNEnv, runnerDSN)
	t.Setenv(DataDirEnv, dataDir)
	t.Setenv(PGRepackEnv, pgRepackPathForTest(t))
	cfg, err := LoadRunnerConfig()
	if err != nil {
		t.Fatalf("load runner config: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := Enroll(ctx, cfg); err != nil {
		t.Fatalf("enroll runner: %v", err)
	}
	setMaintenanceSettings(t, db.conn, true, fixedNow.Format("15:04"))
	return &Runner{Now: func() time.Time { return fixedNow }, LoadConfig: LoadRunnerConfig}, cfg
}

func verifyClientsParity(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	var forward, reverse int64
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM (SELECT * FROM public.clients EXCEPT SELECT * FROM public.clients_control) AS d`).Scan(&forward); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM (SELECT * FROM public.clients_control EXCEPT SELECT * FROM public.clients) AS d`).Scan(&reverse); err != nil {
		t.Fatal(err)
	}
	if forward != 0 || reverse != 0 {
		t.Fatalf("clients parity mismatch: forward=%d reverse=%d", forward, reverse)
	}
	var invalidIndexes, invalidConstraints, residueTriggers, residueTables int64
	if err := conn.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_index WHERE indrelid = 'public.clients'::regclass AND (NOT indisvalid OR NOT indisready)),
		(SELECT count(*) FROM pg_constraint WHERE conrelid = 'public.clients'::regclass AND NOT convalidated),
		(SELECT count(*) FROM pg_trigger WHERE tgrelid = 'public.clients'::regclass AND NOT tgisinternal AND tgname LIKE 'repack\_%' ESCAPE '\'),
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='repack' AND c.relname ~ '^(table|log)_[0-9]+$')`).
		Scan(&invalidIndexes, &invalidConstraints, &residueTriggers, &residueTables); err != nil {
		t.Fatal(err)
	}
	if invalidIndexes != 0 || invalidConstraints != 0 || residueTriggers != 0 || residueTables != 0 {
		t.Fatalf("post-compaction integrity: invalidIndexes=%d invalidConstraints=%d residueTriggers=%d residueTables=%d",
			invalidIndexes, invalidConstraints, residueTriggers, residueTables)
	}
}

func TestRunnerCompactsBloatedClientsAndVerifiesCleanup(t *testing.T) {
	if _, err := exec.LookPath("pg_repack"); err != nil {
		if _, statErr := os.Stat("/usr/bin/pg_repack"); statErr != nil {
			t.Skip("requires pg_repack executable")
		}
	}
	db := newMaintenanceTestDB(t)
	seedMaintenanceFixture(t, db.conn, 0)
	ctx := context.Background()
	var pgstattupleVersion string
	if err := db.conn.QueryRow(ctx, `SELECT extversion FROM pg_extension WHERE extname='pgstattuple'`).Scan(&pgstattupleVersion); err != nil {
		t.Fatal(err)
	}
	baseNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, runnerConfig := prepareMaintenanceRunner(t, db, baseNow)

	// Disabling before launch prevents any work and leaves the attempt unspent.
	setMaintenanceSettings(t, db.conn, false, baseNow.Format("15:04"))
	var filenodeBeforeDisabled int64
	if err := db.conn.QueryRow(ctx, `SELECT pg_relation_filenode('public.clients'::regclass)::bigint`).Scan(&filenodeBeforeDisabled); err != nil {
		t.Fatal(err)
	}
	disabledState, err := runner.Run(ctx)
	if err != nil || disabledState.Outcome != OutcomeDisabled || disabledState.Reason != "disabled" || disabledState.LastAttemptLocalDate != "" {
		t.Fatalf("disabled run = %+v, err=%v", disabledState, err)
	}
	var filenodeAfterDisabled int64
	if err := db.conn.QueryRow(ctx, `SELECT pg_relation_filenode('public.clients'::regclass)::bigint`).Scan(&filenodeAfterDisabled); err != nil {
		t.Fatal(err)
	}
	if filenodeAfterDisabled != filenodeBeforeDisabled {
		t.Fatalf("disabled run rewrote relation filenode %d -> %d", filenodeBeforeDisabled, filenodeAfterDisabled)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("disabled run left marker: %+v", status)
	}
	setMaintenanceSettings(t, db.conn, true, baseNow.Format("15:04"))

	// A pending restore shared through xui_maintenance blocks the day's attempt.
	owner, err := pgx.Connect(ctx, runnerConfig.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(ctx)
	if _, err := owner.Exec(ctx, `CREATE SCHEMA xui_maintenance;
		CREATE TABLE xui_maintenance.restore_pending (id int PRIMARY KEY);
		INSERT INTO xui_maintenance.restore_pending VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	restoreBlocked, err := runner.Run(ctx)
	if err != nil || restoreBlocked.Outcome != OutcomePreflightFailed || restoreBlocked.Reason != "restore_pending" {
		t.Fatalf("restore pending run = %+v, err=%v", restoreBlocked, err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("restore-pending skip left marker: %+v", status)
	}
	if _, err := db.conn.Exec(ctx, `DROP SCHEMA xui_maintenance CASCADE`); err != nil {
		t.Fatal(err)
	}

	// An external maintenance session already connected also blocks one attempt.
	externalCfg, err := pgx.ParseConfig(runnerConfig.DSN)
	if err != nil {
		t.Fatal(err)
	}
	externalCfg.RuntimeParams["application_name"] = "3x-ui-pg-repack"
	external, err := pgx.ConnectConfig(ctx, externalCfg)
	if err != nil {
		t.Fatal(err)
	}
	secondDayRunner := &Runner{Now: func() time.Time { return baseNow.Add(24 * time.Hour) }, LoadConfig: LoadRunnerConfig}
	externalBlocked, err := secondDayRunner.Run(ctx)
	if err != nil || externalBlocked.Outcome != OutcomeCleanSkip || externalBlocked.Reason != "external_maintenance_active" {
		t.Fatalf("external session run = %+v, err=%v", externalBlocked, err)
	}
	if err := external.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("external-session skip left marker: %+v", status)
	}

	// Unknown disk/tablespace prerequisites also fail closed.
	databaseIdent := pgx.Identifier{db.dbname}.Sanitize()
	if _, err := db.conn.Exec(ctx, `ALTER DATABASE `+databaseIdent+` SET temp_tablespaces = 'missing_maintenance_tablespace'`); err != nil {
		t.Fatal(err)
	}
	thirdDayRunner := &Runner{Now: func() time.Time { return baseNow.Add(48 * time.Hour) }, LoadConfig: LoadRunnerConfig}
	diskBlocked, err := thirdDayRunner.Run(ctx)
	if _, resetErr := db.conn.Exec(ctx, `ALTER DATABASE `+databaseIdent+` RESET temp_tablespaces`); resetErr != nil {
		t.Fatal(resetErr)
	}
	if err != nil || diskBlocked.Outcome != OutcomePreflightFailed || diskBlocked.Reason != "disk_location_unverified" {
		t.Fatalf("unverified disk run = %+v, err=%v", diskBlocked, err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("disk-unverified skip left marker: %+v", status)
	}

	runNow := baseNow.Add(72 * time.Hour)
	completedAt := runNow.Add(4 * time.Minute).In(time.FixedZone("completion-offset", 5*3600+30*60))
	clock := runNow
	runner = &Runner{Now: func() time.Time {
		now := clock
		clock = completedAt
		return now
	}, LoadConfig: LoadRunnerConfig}
	var seqBefore int64
	if err := db.conn.QueryRow(ctx, `SELECT last_value FROM public.clients_id_seq`).Scan(&seqBefore); err != nil {
		t.Fatal(err)
	}
	state, err := runner.Run(ctx)
	if err != nil {
		t.Fatalf("runner.Run: %v (state=%+v)", err, state)
	}
	if state.Outcome != OutcomeCompletedVerified || state.Reason != "" {
		t.Fatalf("outcome=%s reason=%s relation=%d approxFreeBytes=%d approxFreePercent=%.2f, want completed_verified",
			state.Outcome, state.Reason, state.RelationBytesBefore, state.ApproxFreeBytesBefore, state.ApproxFreePercentBefore)
	}
	if state.RelationBytesBefore < AutoMinRelationBytes || state.RelationBytesAfter <= 0 || state.RelationBytesAfter >= state.RelationBytesBefore {
		t.Fatalf("sizes before=%d after=%d, want after < before", state.RelationBytesBefore, state.RelationBytesAfter)
	}
	if state.ApproxFreeBytesBefore < AutoMinFreeBytes || state.ApproxFreePercentBefore < AutoMinFreePercent {
		t.Fatalf("before approx free bytes=%d percent=%.2f below thresholds", state.ApproxFreeBytesBefore, state.ApproxFreePercentBefore)
	}
	if !state.LastAttemptUTC.Equal(runNow) || !state.LastSuccessUTC.Equal(completedAt) || state.LastSuccessUTC.Location() != time.UTC {
		t.Fatalf("attempt=%v completion=%v, want %v and %v", state.LastAttemptUTC, state.LastSuccessUTC, runNow, completedAt)
	}
	saved, err := ReadState(StatePath())
	if err != nil || !saved.LastAttemptUTC.Equal(runNow) || !saved.LastSuccessUTC.Equal(completedAt) ||
		!saved.UpdatedUTC.Equal(completedAt) || !saved.LastObservedUTC.Equal(completedAt) {
		t.Fatalf("persisted completion = %+v, err=%v", saved, err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("compaction marker after verified success = %+v", status)
	}
	verifyClientsParity(t, db.conn)
	var pluggableVersion string
	if err := db.conn.QueryRow(ctx, `SELECT extversion FROM pg_extension WHERE extname='pgstattuple'`).Scan(&pluggableVersion); err != nil || pluggableVersion != pgstattupleVersion {
		t.Fatalf("pgstattuple version after = %q (%v), want %q", pluggableVersion, err, pgstattupleVersion)
	}
	// Sequence and defaults must remain usable after pg_repack swapped the table.
	var nextID int64
	if err := db.conn.QueryRow(ctx, `INSERT INTO public.clients(email, sub_id, uuid, comment, group_id)
		VALUES ('after@example.test','after','uuid-after','ok',1) RETURNING id`).Scan(&nextID); err != nil {
		t.Fatalf("insert after compaction: %v", err)
	}
	if nextID <= seqBefore {
		t.Fatalf("sequence went backwards: next id %d <= %d", nextID, seqBefore)
	}
	if _, err := db.conn.Exec(ctx, `DELETE FROM public.clients WHERE email = 'after@example.test'`); err != nil {
		t.Fatalf("delete after compaction: %v", err)
	}

	// Same local day: no second substantive attempt.
	sameDay := &Runner{Now: func() time.Time { return runNow.Add(4 * time.Minute) }, LoadConfig: LoadRunnerConfig}
	again, err := sameDay.Run(ctx)
	if err != nil || again.Reason != "daily_attempt_complete" ||
		!again.LastAttemptUTC.Equal(state.LastAttemptUTC) || !again.LastSuccessUTC.Equal(state.LastSuccessUTC) {
		t.Fatalf("same-day rerun changed state: %+v err=%v", again, err)
	}
	// This tick would be eligible if cooldown started when the attempt began.
	cooldownTick := runNow.Add(SuccessCooldownDuration + time.Minute)
	cooldownRunner := &Runner{Now: func() time.Time { return cooldownTick }, LoadConfig: LoadRunnerConfig}
	afterCooldown, err := cooldownRunner.Run(ctx)
	if err != nil || afterCooldown.Outcome != OutcomeCooldownActive ||
		!afterCooldown.LastSuccessUTC.Equal(state.LastSuccessUTC) || !afterCooldown.LastAttemptUTC.Equal(state.LastAttemptUTC) ||
		!afterCooldown.UpdatedUTC.Equal(state.UpdatedUTC) {
		t.Fatalf("cooldown rerun changed state: %+v err=%v", afterCooldown, err)
	}
	setMaintenanceSettings(t, db.conn, false, baseNow.Format("15:04"))
	if idle, err := cooldownRunner.Run(ctx); err != nil || idle.Outcome != OutcomeDisabled {
		t.Fatalf("disabled timer run = %+v, err=%v", idle, err)
	}
	if persisted, err := ReadState(StatePath()); err != nil || persisted.Outcome != OutcomeCompletedVerified ||
		!persisted.UpdatedUTC.Equal(state.UpdatedUTC) || !persisted.LastObservedUTC.Equal(cooldownTick) {
		t.Fatalf("idle observation overwrote the last result: %+v, err=%v", persisted, err)
	}
	setMaintenanceSettings(t, db.conn, true, baseNow.Format("15:04"))
	// At the exact cooldown boundary a new attempt can check the healthy table.
	eligibleAt := completedAt.In(runNow.Location()).Add(SuccessCooldownDuration)
	healthyRunner := &Runner{Now: func() time.Time { return eligibleAt }, LoadConfig: LoadRunnerConfig}
	healthy, err := healthyRunner.Run(ctx)
	if err != nil {
		t.Fatalf("healthy rerun: %v", err)
	}
	if healthy.Outcome != OutcomeHealthy && healthy.Outcome != OutcomeCompletedVerified {
		t.Fatalf("healthy rerun outcome = %s reason=%s", healthy.Outcome, healthy.Reason)
	}
	if !healthy.LastAttemptUTC.Equal(eligibleAt) || healthy.LastAttemptLocalDate == state.LastAttemptLocalDate {
		t.Fatalf("healthy rerun did not advance attempt date: %+v", healthy)
	}
	verifyClientsParity(t, db.conn)
}

func TestRunnerSkipsContendedAndUnenrolledHosts(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		requireMaintenanceHost(t)
		t.Setenv(StateDirEnv, t.TempDir())
		state, err := NewRunner().Run(context.Background())
		if err != nil || state.Outcome != OutcomeNotConfigured {
			t.Fatalf("unenrolled = %+v, %v", state, err)
		}
	})
	t.Run("lock contention", func(t *testing.T) {
		if _, err := exec.LookPath("pg_repack"); err != nil {
			if _, statErr := os.Stat("/usr/bin/pg_repack"); statErr != nil {
				t.Skip("requires pg_repack executable")
			}
		}
		db := newMaintenanceTestDB(t)
		seedMaintenanceFixture(t, db.conn, 0)
		fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
		runner, cfg := prepareMaintenanceRunner(t, db, fixedNow)
		// Hold the shared backup lock to block exclusive compaction acquisition.
		coord, err := database.AcquirePostgresCoordination(context.Background(), cfg.DSN, false)
		if err != nil {
			t.Fatalf("hold backup coordination: %v", err)
		}
		state, runErr := runner.Run(context.Background())
		_ = coord.Close()
		if runErr != nil {
			t.Fatalf("contended run: %v", runErr)
		}
		if state.Outcome != OutcomeCleanSkip || state.Reason != "lock_contention" {
			t.Fatalf("contended run = %+v, want clean_skip/lock_contention", state)
		}
		if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
			t.Fatalf("contended run left marker: %+v", status)
		}
	})
}

func TestRunnerRecoveryRequiredBlocksAutomaticRetryAndRecoversExplicitly(t *testing.T) {
	db := newMaintenanceTestDB(t)
	seedMaintenanceFixture(t, db.conn, 0)
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, cfg := prepareMaintenanceRunner(t, db, fixedNow)
	// Simulate a coordinator that died after starting external work.
	marker, err := BeginMarker(CompactionMarkerPath(), "compaction", "crashed-op", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := marker.File().Close(); err != nil {
		t.Fatal(err)
	}
	state, err := runner.Run(context.Background())
	if err == nil || state.Outcome != OutcomeRecoveryRequired || !state.RecoveryRequired {
		t.Fatalf("stale marker run = %+v, err=%v; want recovery_required", state, err)
	}
	// Automatic recovery is blocked until the explicit host-admin verifier runs.
	if _, err := runner.Run(context.Background()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("second automatic run error = %v, want ErrRecoveryRequired", err)
	}

	// Unexpected work objects are never deleted by recovery.
	if _, err := db.conn.Exec(context.Background(), `CREATE TABLE repack.table_999 (id bigint)`); err != nil {
		t.Fatal(err)
	}
	if _, err := Recover(context.Background(), cfg); err == nil {
		t.Fatal("recovery cleared a stale marker while repack residue existed")
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerStale {
		t.Fatalf("failed recovery changed marker: %+v", status)
	}
	if _, err := db.conn.Exec(context.Background(), `DROP TABLE repack.table_999`); err != nil {
		t.Fatal(err)
	}
	recovered, err := Recover(context.Background(), cfg)
	if err != nil || recovered.RecoveryRequired || recovered.Outcome != OutcomeReady {
		t.Fatalf("explicit recovery = %+v, err=%v", recovered, err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("recovered marker state = %+v", status)
	}
}

func TestRunnerSkipsInsufficientDiskHeadroom(t *testing.T) {
	db := newMaintenanceTestDB(t)
	seedMaintenanceFixture(t, db.conn, 0)
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, _ := prepareMaintenanceRunner(t, db, fixedNow)
	old := diskSafetyReserveBytes
	t.Cleanup(func() { diskSafetyReserveBytes = old })
	diskSafetyReserveBytes = 1 << 60
	state, err := runner.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if state.Outcome != OutcomePreflightFailed || state.Reason != "insufficient_disk_headroom" {
		t.Fatalf("insufficient headroom = %s/%s, want preflight_failed/insufficient_disk_headroom", state.Outcome, state.Reason)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("disk-skipped run left marker: %+v", status)
	}
	var filenode int64
	_ = db.conn.QueryRow(context.Background(), `SELECT pg_relation_filenode('public.clients'::regclass)::bigint`).Scan(&filenode)
	if filenode == 0 {
		t.Fatal("disk-skipped run damaged target relation")
	}
}

func TestPostgresCoordinationLocksAndSessionLoss(t *testing.T) {
	db := newMaintenanceTestDB(t)
	ctx := context.Background()
	shared, err := database.AcquirePostgresCoordination(ctx, db.dsn, false)
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	shared2, err := database.AcquirePostgresCoordination(ctx, db.dsn, false)
	if err != nil {
		t.Fatalf("second shared coordination: %v", err)
	}
	_ = shared2.Close()

	tryCtx, cancelTry := context.WithTimeout(ctx, 250*time.Millisecond)
	_, err = database.AcquirePostgresCoordination(tryCtx, db.dsn, true)
	cancelTry()
	if !errors.Is(err, database.ErrBackupCompactionBusy) {
		t.Fatalf("exclusive beside shared = %v, want ErrBackupCompactionBusy", err)
	}
	tryCtx, cancelTry = context.WithTimeout(ctx, 250*time.Millisecond)
	_, err = database.AcquirePostgresMaintenance(tryCtx, db.dsn, true)
	cancelTry()
	if err == nil {
		t.Fatal("restore/maintenance exclusive acquired beside shared coordination")
	}
	// Normal panel writes keep working while a backup holds shared coordination.
	gdb, err := gorm.Open(postgres.Open(db.dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := gdb.Transaction(func(tx *gorm.DB) error { return database.LockPostgresWriter(tx) }); err != nil {
		t.Fatalf("normal write fence beside shared coordination: %v", err)
	}
	sqlDB, _ := gdb.DB()
	_ = sqlDB.Close()
	if err := shared.Close(); err != nil {
		t.Fatal(err)
	}

	compaction, err := database.AcquirePostgresCoordination(ctx, db.dsn, true)
	if err != nil {
		t.Fatalf("exclusive after shared release: %v", err)
	}
	tryCtx, cancelTry = context.WithTimeout(ctx, 250*time.Millisecond)
	_, err = database.AcquirePostgresCoordination(tryCtx, db.dsn, false)
	cancelTry()
	if !errors.Is(err, database.ErrBackupCompactionBusy) {
		t.Fatalf("backup beside compaction = %v, want ErrBackupCompactionBusy", err)
	}
	gdb, err = gorm.Open(postgres.Open(db.dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := gdb.Transaction(func(tx *gorm.DB) error { return database.LockPostgresWriter(tx) }); err != nil {
		t.Fatalf("normal write fence beside compaction: %v", err)
	}
	sqlDB, _ = gdb.DB()
	_ = sqlDB.Close()

	// Coordinator session loss releases the advisory lock; a new holder must
	// be able to acquire, and keepalive checks report the loss.
	var pid int32
	if err := db.conn.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
		WHERE datname = $1 AND application_name = '3x-ui-maintenance' AND pid <> pg_backend_pid()
		LIMIT 1`, db.dbname).Scan(&pid); err != nil {
		t.Fatalf("find coordination backend: %v", err)
	}
	var killed bool
	if err := db.conn.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&killed); err != nil || !killed {
		t.Fatalf("terminate coordination backend: killed=%t err=%v", killed, err)
	}
	if err := compaction.Check(ctx); err == nil {
		t.Fatal("lost coordination session still reported healthy")
	}
	_ = compaction.Close()
	replacement, err := database.AcquirePostgresCoordination(ctx, db.dsn, true)
	if err != nil {
		t.Fatalf("acquire after coordinator session loss: %v", err)
	}
	if err := replacement.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerCompactsUnderConcurrentClientWrites(t *testing.T) {
	if _, err := exec.LookPath("pg_repack"); err != nil {
		if _, statErr := os.Stat("/usr/bin/pg_repack"); statErr != nil {
			t.Skip("requires pg_repack executable")
		}
	}
	db := newMaintenanceTestDB(t)
	seedMaintenanceFixture(t, db.conn, 0)
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, _ := prepareMaintenanceRunner(t, db, fixedNow)
	ctx := context.Background()
	var probeID int64
	if err := db.conn.QueryRow(ctx, `SELECT min(id) FROM public.clients`).Scan(&probeID); err != nil {
		t.Fatal(err)
	}
	var beforeCount int64
	if err := db.conn.QueryRow(ctx, `SELECT count(*) FROM public.clients`).Scan(&beforeCount); err != nil {
		t.Fatal(err)
	}
	writer, err := pgx.Connect(ctx, db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close(ctx)
	started := make(chan struct{})
	done := make(chan error, 1)
	const operations = 60
	go func() {
		close(started)
		for i := 1; i <= operations; i++ {
			comment := fmt.Sprintf("concurrent-%d", i)
			if _, err := writer.Exec(ctx, `UPDATE public.clients SET comment = $1 WHERE id = $2`, comment, probeID); err != nil {
				done <- err
				return
			}
			email := fmt.Sprintf("concurrent-%d@example.test", i)
			if _, err := writer.Exec(ctx, `INSERT INTO public.clients(email, sub_id, uuid, comment, group_id)
				VALUES ($1, $2, $3, $4, 1)`, email, fmt.Sprintf("csub-%d", i),
				fmt.Sprintf("00000000-0000-4000-9000-%012d", i), comment); err != nil {
				done <- err
				return
			}
			if i > 1 {
				prev := fmt.Sprintf("concurrent-%d@example.test", i-1)
				if _, err := writer.Exec(ctx, `DELETE FROM public.clients WHERE email = $1`, prev); err != nil {
					done <- err
					return
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		done <- nil
	}()
	<-started
	state, runErr := runner.Run(ctx)
	writeErr := <-done
	if runErr != nil || writeErr != nil {
		t.Fatalf("compaction/writes error: run=%v write=%v state=%+v", runErr, writeErr, state)
	}
	if state.Outcome != OutcomeCompletedVerified || state.RelationBytesAfter >= state.RelationBytesBefore {
		t.Fatalf("concurrent compaction outcome=%s sizes before=%d after=%d", state.Outcome, state.RelationBytesBefore, state.RelationBytesAfter)
	}
	var afterCount int64
	var probeComment string
	if err := db.conn.QueryRow(ctx, `SELECT count(*) FROM public.clients`).Scan(&afterCount); err != nil {
		t.Fatal(err)
	}
	if err := db.conn.QueryRow(ctx, `SELECT comment FROM public.clients WHERE id = $1`, probeID).Scan(&probeComment); err != nil {
		t.Fatal(err)
	}
	if afterCount != beforeCount+1 {
		t.Fatalf("clients after concurrent writes = %d, want %d", afterCount, beforeCount+1)
	}
	if probeComment != fmt.Sprintf("concurrent-%d", operations) {
		t.Fatalf("probe comment = %q, want final concurrent write", probeComment)
	}
	var lastExists, previousExists bool
	if err := db.conn.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM public.clients WHERE email = $1),
		EXISTS (SELECT 1 FROM public.clients WHERE email = $2)`,
		fmt.Sprintf("concurrent-%d@example.test", operations),
		fmt.Sprintf("concurrent-%d@example.test", operations-1)).Scan(&lastExists, &previousExists); err != nil {
		t.Fatal(err)
	}
	if !lastExists || previousExists {
		t.Fatalf("concurrent insert/delete parity: last=%t previous=%t", lastExists, previousExists)
	}
	lastEmail := fmt.Sprintf("concurrent-%d@example.test", operations)
	verifyClientsParityAgainstControl(t, db.conn, probeID, lastEmail)
}

func verifyClientsParityAgainstControl(t *testing.T, conn *pgx.Conn, probeID int64, lastEmail string) {
	t.Helper()
	ctx := context.Background()
	var forward, reverse int64
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM (
		SELECT id,email,sub_id,uuid,comment,enable,group_id FROM public.clients WHERE id <> $1 AND email <> $2 EXCEPT
		SELECT id,email,sub_id,uuid,comment,enable,group_id FROM public.clients_control WHERE id <> $1
	) AS d`, probeID, lastEmail).Scan(&forward); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM (
		SELECT id,email,sub_id,uuid,comment,enable,group_id FROM public.clients_control WHERE id <> $1 EXCEPT
		SELECT id,email,sub_id,uuid,comment,enable,group_id FROM public.clients WHERE id <> $1 AND email <> $2
	) AS d`, probeID, lastEmail).Scan(&reverse); err != nil {
		t.Fatal(err)
	}
	if forward != 0 || reverse != 0 {
		t.Fatalf("concurrent clients parity mismatch: forward=%d reverse=%d", forward, reverse)
	}
}

func TestRunnerCleanFailureLeavesVerifiedCleanup(t *testing.T) {
	if _, err := exec.LookPath("pg_repack"); err != nil {
		if _, statErr := os.Stat("/usr/bin/pg_repack"); statErr != nil {
			t.Skip("requires pg_repack executable")
		}
	}
	db := newMaintenanceTestDB(t)
	seedMaintenanceFixture(t, db.conn, 0)
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, _ := prepareMaintenanceRunner(t, db, fixedNow)
	tx, err := db.conn.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), "LOCK TABLE public.clients IN ACCESS SHARE MODE"); err != nil {
		_ = tx.Rollback(context.Background())
		t.Fatal(err)
	}
	state, runErr := runner.Run(context.Background())
	_ = tx.Rollback(context.Background())
	if runErr != nil {
		t.Fatalf("runner error = %v (state=%+v)", runErr, state)
	}
	if state.Outcome != OutcomeFailedCleanupVerified || state.Reason == "" {
		t.Fatalf("contended repack outcome = %s reason=%s, want failed_cleanup_verified", state.Outcome, state.Reason)
	}
	if state.LastSuccessUTC.IsZero() == false {
		t.Fatal("failed compaction recorded a successful compaction timestamp")
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("clean failure left compaction marker: %+v", status)
	}
	if state.RelationBytesAfter != state.RelationBytesBefore {
		t.Fatalf("skipped compaction changed sizes before=%d after=%d", state.RelationBytesBefore, state.RelationBytesAfter)
	}
	verifyClientsParity(t, db.conn)
}

func TestRunnerCrashHelper(t *testing.T) {
	if os.Getenv("XUI_TEST_RUNNER_HELPER") != "1" {
		return
	}
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner := &Runner{Now: func() time.Time { return fixedNow }, LoadConfig: LoadRunnerConfig}
	state, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("helper runner: %v state=%+v", err, state)
	}
}

func TestRunnerCoordinatorDeathLeavesDurableMarkerForExplicitRecovery(t *testing.T) {
	if _, err := exec.LookPath("pg_repack"); err != nil {
		if _, statErr := os.Stat("/usr/bin/pg_repack"); statErr != nil {
			t.Skip("requires pg_repack executable")
		}
	}
	db := newMaintenanceTestDB(t)
	seedMaintenanceFixture(t, db.conn, 0)
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	_, cfg := prepareMaintenanceRunner(t, db, fixedNow)
	dir := t.TempDir()
	readyPath := filepath.Join(dir, "ready")
	var repackVersion string
	if err := db.conn.QueryRow(context.Background(), `SELECT extversion FROM pg_extension WHERE extname='pg_repack'`).Scan(&repackVersion); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(dir, "pg_repack_wrapper.sh")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'pg_repack %s'; exit 0; fi\ntouch %q\nsleep 6\nexit 0\n", repackVersion, readyPath)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(PGRepackEnv, wrapper)
	ctx := context.Background()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunnerCrashHelper$")
	child.Env = append(os.Environ(), "XUI_TEST_RUNNER_HELPER=1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pg_repack wrapper never became active")
		}
		time.Sleep(50 * time.Millisecond)
	}
	state, err := ReadState(StatePath())
	if err != nil || state.Outcome != OutcomeRunning {
		t.Fatalf("state during external execution = %+v, err=%v", state, err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerActive {
		t.Fatalf("marker during execution = %+v, want active", status)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if status := InspectMarker(CompactionMarkerPath()); status.State == MarkerAbsent {
		t.Fatal("coordinator death removed the durable compaction marker")
	}
	if _, err := (&Runner{Now: func() time.Time { return fixedNow }}).Run(ctx); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("restart after coordinator death = %v, want ErrRecoveryRequired", err)
	}
	// Wait for the orphaned child to finish so explicit recovery can verify.
	time.Sleep(6500 * time.Millisecond)
	recovered, err := Recover(ctx, cfg)
	if err != nil || recovered.RecoveryRequired || recovered.Outcome != OutcomeReady {
		t.Fatalf("explicit recovery = %+v, err=%v", recovered, err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("marker after recovery = %+v", status)
	}
	verifyClientsParity(t, db.conn)
}

func TestRunnerRefusesReplacedTargetRelation(t *testing.T) {
	db := newMaintenanceTestDB(t)
	ctx := context.Background()
	for _, statement := range []string{
		`CREATE EXTENSION IF NOT EXISTS pgstattuple`,
		`CREATE EXTENSION IF NOT EXISTS pg_repack`,
		`CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL)`,
		`CREATE TABLE public.clients (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE)`,
	} {
		if _, err := db.conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, _ := prepareMaintenanceRunner(t, db, fixedNow)
	if _, err := db.conn.Exec(ctx, `DROP TABLE public.clients;
		CREATE TABLE public.clients (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE)`); err != nil {
		t.Fatal(err)
	}
	state, err := runner.Run(ctx)
	if err != nil {
		t.Fatalf("runner on replaced relation: %v", err)
	}
	if state.Outcome != OutcomePreflightFailed || state.Reason != "target_identity_mismatch" {
		t.Fatalf("replaced relation outcome=%s reason=%s", state.Outcome, state.Reason)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("replaced relation left marker: %+v", status)
	}
}

func TestEnrollRejectsRoleWithoutTableOwnership(t *testing.T) {
	db := newMaintenanceTestDB(t)
	ctx := context.Background()
	for _, statement := range []string{
		`CREATE EXTENSION IF NOT EXISTS pgstattuple`,
		`CREATE EXTENSION IF NOT EXISTS pg_repack`,
		`CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL)`,
		`CREATE TABLE public.clients (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE)`,
	} {
		if _, err := db.conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := pgx.ConnectConfig(ctx, db.baseCfg)
	if err != nil {
		t.Fatal(err)
	}
	role := fmt.Sprintf("pgmaint_nonsuper_%d_%d", os.Getpid(), time.Now().UnixNano())
	roleIdent := pgx.Identifier{role}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE ROLE "+roleIdent+" LOGIN PASSWORD 'testpass' NOSUPERUSER"); err != nil {
		_ = admin.Close(context.Background())
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = admin.Exec(cleanupCtx, "DROP ROLE IF EXISTS "+roleIdent)
		_ = admin.Close(context.Background())
	})
	u, err := url.Parse(db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "testpass")
	if _, err := db.conn.Exec(ctx, "GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system() TO "+roleIdent); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.conn.Exec(context.Background(), "REVOKE EXECUTE ON FUNCTION pg_catalog.pg_control_system() FROM "+roleIdent)
	})
	roleDSN := u.String()
	cfg, err := ParseTrustedDSN(roleDSN)
	if err != nil {
		t.Fatalf("parse non-superuser DSN: %v", err)
	}
	t.Setenv(StateDirEnv, t.TempDir())
	t.Setenv(PGRepackEnv, pgRepackPathForTest(t))
	_, _, err = Enroll(ctx, cfg)
	if err == nil || !strings.Contains(err.Error(), "target_privilege_missing") {
		t.Fatalf("enroll non-owner error = %v, want target_privilege_missing", err)
	}
	if _, statErr := os.Stat(EnrollmentPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unrelated role enrollment wrote enrollment file: %v", statErr)
	}
}

func TestRunnerCoordinatorSessionLossDuringExecutionRequiresRecovery(t *testing.T) {
	if _, err := exec.LookPath("pg_repack"); err != nil {
		if _, statErr := os.Stat("/usr/bin/pg_repack"); statErr != nil {
			t.Skip("requires pg_repack executable")
		}
	}
	db := newMaintenanceTestDB(t)
	seedMaintenanceFixture(t, db.conn, 0)
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, cfg := prepareMaintenanceRunner(t, db, fixedNow)
	var repackVersion string
	if err := db.conn.QueryRow(context.Background(), `SELECT extversion FROM pg_extension WHERE extname='pg_repack'`).Scan(&repackVersion); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "pg_repack_wrapper.sh")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'pg_repack %s'; exit 0; fi\nsleep 3\nexit 0\n", repackVersion)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(PGRepackEnv, wrapper)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	type runResult struct {
		state State
		err   error
	}
	resultCh := make(chan runResult, 1)
	go func() {
		state, err := runner.Run(ctx)
		resultCh <- runResult{state: state, err: err}
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		status := InspectMarker(CompactionMarkerPath())
		state, readErr := ReadState(StatePath())
		if status.State == MarkerActive && readErr == nil && state.Outcome == OutcomeRunning {
			break
		}
		select {
		case result := <-resultCh:
			t.Fatalf("runner finished before coordination loss test: state=%+v err=%v", result.state, result.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("runner never entered running state")
		}
		time.Sleep(25 * time.Millisecond)
	}
	var pid int32
	for attempt := 0; attempt < 100; attempt++ {
		err := db.conn.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
			WHERE datname = $1 AND application_name = '3x-ui-maintenance' AND pid <> pg_backend_pid()
			LIMIT 1`, db.dbname).Scan(&pid)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("coordination backend not found")
	}
	var terminated bool
	if err := db.conn.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("terminate coordination backend: terminated=%t err=%v", terminated, err)
	}
	result := <-resultCh
	if !errors.Is(result.err, ErrRecoveryRequired) || result.state.Outcome != OutcomeRecoveryRequired || result.state.Reason != "coordination_lost" {
		t.Fatalf("lost coordination run = %+v, err=%v; want recovery_required/coordination_lost", result.state, result.err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerStale {
		t.Fatalf("marker after lost coordination = %+v, want stale", status)
	}
	if _, err := (&Runner{Now: func() time.Time { return fixedNow }}).Run(ctx); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("automatic retry after coordination loss = %v, want ErrRecoveryRequired", err)
	}
	recovered, err := Recover(ctx, cfg)
	if err != nil || recovered.Outcome != OutcomeReady || recovered.RecoveryRequired {
		t.Fatalf("explicit recovery = %+v, err=%v", recovered, err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("marker after recovery = %+v", status)
	}
}

func TestRunnerCancellationLeavesBlockerSessionAlive(t *testing.T) {
	if _, err := exec.LookPath("pg_repack"); err != nil {
		if _, statErr := os.Stat("/usr/bin/pg_repack"); statErr != nil {
			t.Skip("requires pg_repack executable")
		}
	}
	db := newMaintenanceTestDB(t)
	seedMaintenanceFixture(t, db.conn, 0)
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, _ := prepareMaintenanceRunner(t, db, fixedNow)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lockTx, err := db.conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, "LOCK TABLE public.clients IN ACCESS SHARE MODE"); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal(err)
	}
	var blockerPID int32
	if err := lockTx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&blockerPID); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal(err)
	}
	type runResult struct {
		state State
		err   error
	}
	resultCh := make(chan runResult, 1)
	go func() {
		state, err := runner.Run(ctx)
		resultCh <- runResult{state: state, err: err}
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		status := InspectMarker(CompactionMarkerPath())
		state, readErr := ReadState(StatePath())
		if status.State == MarkerActive && readErr == nil && state.Outcome == OutcomeRunning {
			break
		}
		select {
		case result := <-resultCh:
			_ = lockTx.Rollback(context.Background())
			t.Fatalf("runner finished before cancellation: state=%+v err=%v", result.state, result.err)
		default:
		}
		if time.Now().After(deadline) {
			_ = lockTx.Rollback(context.Background())
			t.Fatal("runner never entered running state")
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	cancel()
	var result runResult
	select {
	case result = <-resultCh:
	case <-time.After(30 * time.Second):
		_ = lockTx.Rollback(context.Background())
		t.Fatal("cancelled runner did not return")
	}
	var alive bool
	if err := db.conn.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, blockerPID).Scan(&alive); err != nil {
		t.Fatal(err)
	}
	_ = lockTx.Rollback(context.Background())
	if !alive {
		t.Fatalf("blocking session %d was terminated", blockerPID)
	}
	if result.err != nil || result.state.Outcome != OutcomeFailedCleanupVerified || result.state.Reason != "pg_repack_cancelled" {
		t.Fatalf("cancelled run = %+v, err=%v; want failed_cleanup_verified/pg_repack_cancelled", result.state, result.err)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("cancelled run left marker: %+v", status)
	}
	verifyClientsParity(t, db.conn)
}

func TestRunnerRefusesUntrustedSettingsShape(t *testing.T) {
	db := newMaintenanceTestDB(t)
	ctx := context.Background()
	for _, statement := range []string{
		`CREATE EXTENSION IF NOT EXISTS pgstattuple`,
		`CREATE EXTENSION IF NOT EXISTS pg_repack`,
		`CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL)`,
		`CREATE TABLE public.clients (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE)`,
	} {
		if _, err := db.conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, cfg := prepareMaintenanceRunner(t, db, fixedNow)
	if _, err := db.conn.Exec(ctx, `DROP TABLE public.settings;
		CREATE FUNCTION public.evil_settings() RETURNS text LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'settings view executed'; END $$;
		CREATE VIEW public.settings AS SELECT 'true'::text AS key, public.evil_settings() AS value`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.conn.Exec(ctx, "ALTER VIEW public.settings OWNER TO "+pgx.Identifier{cfg.User}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	var filenodeBefore int64
	if err := db.conn.QueryRow(ctx, `SELECT pg_relation_filenode('public.clients'::regclass)::bigint`).Scan(&filenodeBefore); err != nil {
		t.Fatal(err)
	}
	state, err := runner.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "not a plain table") {
		t.Fatalf("view settings run = %+v, err=%v; want plain table refusal", state, err)
	}
	var filenodeAfter int64
	if err := db.conn.QueryRow(ctx, `SELECT pg_relation_filenode('public.clients'::regclass)::bigint`).Scan(&filenodeAfter); err != nil {
		t.Fatal(err)
	}
	if filenodeAfter != filenodeBefore {
		t.Fatalf("view settings run changed clients filenode %d -> %d", filenodeBefore, filenodeAfter)
	}
	if status := InspectMarker(CompactionMarkerPath()); status.State != MarkerAbsent {
		t.Fatalf("view settings run left marker: %+v", status)
	}
}

func TestEnrollRejectsUnsupportedClientSchema(t *testing.T) {
	db := newMaintenanceTestDB(t)
	ctx := context.Background()
	for _, statement := range []string{
		`CREATE TABLE public.clients (id bigserial PRIMARY KEY, email text NOT NULL UNIQUE)`,
		`CREATE FUNCTION public.bad_check(bigint) RETURNS boolean LANGUAGE sql IMMUTABLE AS 'SELECT true'`,
		`ALTER TABLE public.clients ADD CONSTRAINT bad CHECK (public.bad_check(id))`,
	} {
		if _, err := db.conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(StateDirEnv, t.TempDir())
	runnerDSN, dataDir := testpg.MaintenanceOwner(t, db.conn, db.dsn)
	t.Setenv(DSNEnv, runnerDSN)
	t.Setenv(DataDirEnv, dataDir)
	t.Setenv(PGRepackEnv, pgRepackPathForTest(t))
	cfg, err := LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Enroll(ctx, cfg); err == nil || !strings.Contains(err.Error(), "target_constraint_unsupported") {
		t.Fatalf("enroll check-constrained clients error = %v, want target_constraint_unsupported", err)
	}
	if _, err := db.conn.Exec(ctx, `ALTER TABLE public.clients DROP CONSTRAINT bad;
		CREATE FUNCTION public.bad_index(text) RETURNS text LANGUAGE sql IMMUTABLE AS 'SELECT $1';
		CREATE INDEX bad_expr ON public.clients (public.bad_index(email))`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Enroll(ctx, cfg); err == nil || !strings.Contains(err.Error(), "target_index_unsupported") {
		t.Fatalf("enroll expression-indexed clients error = %v, want target_index_unsupported", err)
	}
}

func TestRunnerRefusesUnsupportedExtensionsAndBadTargets(t *testing.T) {
	db := newMaintenanceTestDB(t)
	ctx := context.Background()
	for _, statement := range []string{
		`CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL)`,
		`CREATE TABLE public.clients (id bigserial PRIMARY KEY, val text NOT NULL)`,
	} {
		if _, err := db.conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	stateDir := t.TempDir()
	t.Setenv(StateDirEnv, stateDir)
	runnerDSN, dataDir := testpg.MaintenanceOwner(t, db.conn, db.dsn)
	t.Setenv(DSNEnv, runnerDSN)
	t.Setenv(DataDirEnv, dataDir)
	t.Setenv(PGRepackEnv, pgRepackPathForTest(t))
	cfg, err := LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Enroll(ctx, cfg); err == nil {
		t.Fatal("enroll accepted missing pgstattuple/pg_repack extensions")
	}
	// Once extensions exist, the target must expose a primary key or non-null unique btree key.
	for _, statement := range []string{
		`CREATE EXTENSION pgstattuple`,
		`CREATE EXTENSION pg_repack`,
		`DROP TABLE public.clients`,
		`CREATE TABLE public.clients (id bigint, val text)`,
	} {
		if _, err := db.conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.conn.Exec(ctx, "ALTER TABLE public.clients OWNER TO "+pgx.Identifier{cfg.User}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	testpg.GrantMaintenanceExtensions(t, db.conn, cfg.User)
	if _, _, err := Enroll(ctx, cfg); err == nil || !strings.Contains(err.Error(), "no_supported_primary_key_or_unique_index") {
		t.Fatalf("enroll table without key error = %v, want unsupported key refusal", err)
	}
}

func TestRunnerRejectsPrivilegedConnection(t *testing.T) {
	db := newMaintenanceTestDB(t)
	cfg, err := ParseTrustedDSN(db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := openInspectionDB(cfg); err == nil {
		_ = conn.Close()
		t.Fatal("maintenance accepted a PostgreSQL superuser before inspecting the target")
	} else if !strings.Contains(err.Error(), "restricted PostgreSQL table owner") {
		t.Fatalf("unexpected privilege check error: %v", err)
	}
}

func TestHostGuardSurvivesBackupChildAndScopesTarget(t *testing.T) {
	db := newMaintenanceTestDB(t)
	t.Setenv(StateDirEnv, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cfg, err := ParseTrustedDSN(db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	e := Enrollment{
		Host: cfg.Host, Port: cfg.Port, Database: cfg.Database, DatabaseOID: 1, RelationOID: 2,
		PgRepackVersion: "1.5.3", PgstattupleVersion: "1.5",
	}
	if err := db.conn.QueryRow(ctx, `SELECT system_identifier::text,
		(SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database())
		FROM pg_catalog.pg_control_system()`).Scan(&e.SystemIdentifier, &e.DatabaseOID); err != nil {
		t.Fatal(err)
	}
	if err := WriteEnrollment(EnrollmentPath(), e); err != nil {
		t.Fatal(err)
	}
	if _, err := db.conn.Exec(ctx, "CREATE TABLE public.clients (id int PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "LOCK TABLE public.clients IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	guard, err := AcquirePanelHostGuard(ctx, db.dsn)
	if guard == nil || err != nil {
		t.Fatalf("backup guard: %v", err)
	}
	defer guard.Close()
	coord, err := database.AcquirePostgresCoordination(ctx, db.dsn, false)
	if err != nil {
		t.Fatal(err)
	}
	defer coord.Close()
	backupCtx, stop := context.WithCancel(ctx)
	defer stop()
	dump := exec.CommandContext(backupCtx, "pg_dump", "--format=custom", "--table=public.clients", "--dbname", db.dsn)
	dump.Env = append(os.Environ(), "PGAPPNAME=maintenance-backup-child")
	dump.ExtraFiles = []*os.File{guard}
	if err := dump.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- dump.Wait() }()
	join := sync.OnceFunc(func() { stop(); <-done })
	defer join()
	observer, err := pgx.Connect(ctx, db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close(context.Background())
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := observer.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
			WHERE application_name = 'maintenance-backup-child' AND wait_event_type = 'Lock')`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("pg_dump did not reach the lock barrier")
		}
	}
	if err := errors.Join(guard.Close(), coord.Close()); err != nil {
		t.Fatal(err)
	}
	tryCtx, cancelTry := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancelTry()
	if file, err := acquireHostLock(tryCtx, hostLockPath(e.Host, e.Port, e.Database), true); !errors.Is(err, ErrMaintenanceActive) {
		if file != nil {
			_ = file.Close()
		}
		t.Fatalf("compaction admitted while pg_dump still held inherited lock: %v", err)
	}
	// The process is gone after Wait and no per-backup recovery marker is left.
	join()
	file, err := acquireHostLock(ctx, hostLockPath(e.Host, e.Port, e.Database), true)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	marker, err := BeginMarker(CompactionMarkerPath(), "compaction", "test", TargetKey(e))
	if err != nil {
		t.Fatal(err)
	}
	defer marker.Complete()
	other, err := url.Parse(db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	other.Path = "/another_database"
	if file, err := AcquirePanelHostGuard(ctx, other.String()); file != nil || err != nil {
		t.Fatalf("an unrelated database was fenced: %v", err)
	}
	alias, err := url.Parse(db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	if alias.Hostname() == "127.0.0.1" {
		alias.Host = net.JoinHostPort("localhost", alias.Port())
	}
	aliasDSN := alias.String()
	if !ActivePanelCompaction(aliasDSN) || PanelStatus(true, true, aliasDSN) != StatusRunning {
		t.Fatal("panel aliases did not observe the active compaction")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := marker.Abandon(); err != nil {
		t.Fatal(err)
	}
	if ActivePanelCompaction(aliasDSN) || PanelStatus(false, true, aliasDSN) != StatusRecoveryRequired {
		t.Fatal("stale compaction was not reported as recovery")
	}
	for _, corrupt := range []bool{false, true} {
		if corrupt {
			if err := os.WriteFile(EnrollmentPath(), []byte("corrupt"), 0o640); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Remove(EnrollmentPath()); err != nil {
			t.Fatal(err)
		}
		if lock, err := AcquirePanelHostGuard(ctx, aliasDSN); lock != nil || !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("unresolved marker bypassed with corrupt=%t: %v", corrupt, err)
		}
		if PanelStatus(false, true, aliasDSN) != StatusRecoveryRequired {
			t.Fatalf("status lost recovery with corrupt=%t", corrupt)
		}
		if lock, err := AcquirePanelHostGuard(ctx, other.String()); lock != nil || err != nil {
			t.Fatalf("unrelated database blocked with corrupt=%t: %v", corrupt, err)
		}
	}
}

func TestRunnerRejectsRelocatedPostgresUntilReenrollment(t *testing.T) {
	if os.Getenv("XUI_TEST_PG_DSN") == "" {
		t.Skip("requires the PostgreSQL maintenance integration environment")
	}
	for _, name := range []string{"initdb", "pg_ctl"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Fatalf("find %s for disposable PostgreSQL: %v", name, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root, err := os.MkdirTemp("", "xui-pg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	run := func(ctx context.Context, name string, args ...string) {
		t.Helper()
		if output, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, output)
		}
	}
	started := ""
	stop := func() {
		t.Helper()
		if started == "" {
			return
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		run(stopCtx, "pg_ctl", "-D", started, "-w", "-m", "fast", "stop")
		started = ""
	}
	t.Cleanup(stop)
	start := func(data string) {
		t.Helper()
		run(ctx, "pg_ctl", "-D", data, "-l", filepath.Join(root, "postgres.log"), "-w", "-o", "-h '' -k "+root, "start")
		started = data
	}
	oldData, movedData := filepath.Join(root, "old"), filepath.Join(root, "moved")
	walDir := filepath.Join(root, "wal")
	run(ctx, "initdb", "-D", oldData, "--waldir", walDir, "-U", "fixture_admin", "-A", "trust", "--no-locale", "-E", "UTF8")
	start(oldData)
	query := url.Values{"host": {root}, "sslmode": {"disable"}, "port": {"5432"}}
	u := url.URL{Scheme: "postgres", User: url.User("fixture_admin"), Path: "/postgres", RawQuery: query.Encode()}
	connect := func() *pgx.Conn {
		t.Helper()
		conn, err := pgx.Connect(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	admin := connect()
	defer func() { _ = admin.Close(context.Background()) }()
	seedMaintenanceFixture(t, admin, 0)
	due := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, cfg := prepareMaintenanceRunner(t, &maintenanceTestDB{dsn: u.String(), conn: admin}, due)
	before, err := ReadEnrollment(EnrollmentPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Close(ctx); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := os.Rename(oldData, movedData); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(oldData, "pg_wal"), 0o700); err != nil {
		t.Fatal(err)
	}
	start(movedData)
	if actualWAL, err := filepath.EvalSymlinks(filepath.Join(movedData, "pg_wal")); err != nil || actualWAL != walDir {
		t.Fatalf("relocated cluster WAL = %q, %v", actualWAL, err)
	}
	probe := filepath.Join(root, "pg_repack_probe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nprintf invoked > '"+filepath.Join(root, "launched")+"'\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(PGRepackEnv, probe)
	state, err := runner.Run(ctx)
	if err != nil || state.Outcome != OutcomePreflightFailed || state.Reason != "disk_cluster_reenrollment_required" {
		t.Fatalf("old directory admitted relocated cluster: %+v, %v", state, err)
	}
	if _, err := os.Stat(filepath.Join(root, "launched")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pg_repack invoked before relocation rejected: %v", err)
	}
	t.Setenv(PGRepackEnv, cfg.PGRepackPath)
	t.Setenv(DataDirEnv, movedData)
	cfg, err = LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	after, _, err := Enroll(ctx, cfg)
	if err != nil || after.DataDir != movedData || TargetKey(after) != TargetKey(before) || after.RelationOID != before.RelationOID {
		t.Fatalf("enrollment did not preserve the relocated identity: before=%+v after=%+v err=%v", before, after, err)
	}
	nextRun := &Runner{Now: func() time.Time { return due.AddDate(0, 0, 1) }, LoadConfig: LoadRunnerConfig}
	next, err := nextRun.Run(ctx)
	if err != nil || next.Outcome != OutcomeCompletedVerified {
		t.Fatalf("re-enrolled cluster did not compact: %+v, %v", next, err)
	}

	// Reuse the exact enrolled socket and port for a distinct cluster. The
	// database name and OID are the same, but the old marker is unrelated.
	stop()
	otherData := filepath.Join(root, "other")
	run(ctx, "initdb", "-D", otherData, "-U", "fixture_admin", "-A", "trust", "--no-locale", "-E", "UTF8")
	start(otherData)
	t.Cleanup(func() {
		// The fixture role belongs to the relocated cluster. Bring that
		// cluster back on the same socket for the role cleanup.
		stop()
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		run(cleanup, "pg_ctl", "-D", movedData, "-l", filepath.Join(root, "postgres.log"), "-w", "-o", "-h '' -k "+root, "start")
		started = movedData
	})
	marker, err := BeginMarker(CompactionMarkerPath(), "compaction", "old-cluster", TargetKey(after))
	if err != nil {
		t.Fatal(err)
	}
	defer marker.Complete()
	if ActivePanelCompaction(u.String()) || PanelStatus(true, true, u.String()) != StatusNotConfigured {
		t.Fatal("same socket on a new cluster inherited maintenance state")
	}
	if lock, err := AcquirePanelHostGuard(ctx, u.String()); lock != nil || err != nil {
		t.Fatalf("same socket on a new cluster was fenced: %v", err)
	}
}
