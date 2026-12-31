package service

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

var pgBloatTestSeq atomic.Uint64

func pgBloatAdminConfig(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL (XUI_DB_TYPE=postgres)")
	}
	dsn := strings.TrimSpace(os.Getenv("XUI_DB_DSN"))
	if dsn == "" {
		t.Fatal("XUI_DB_TYPE=postgres requires XUI_DB_DSN")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse XUI_DB_DSN: %v", err)
	}
	// Strip any search_path inherited from package isolation so public.clients is real.
	delete(cfg.RuntimeParams, "search_path")
	return cfg
}

func pgBloatConnect(t *testing.T, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("connect PostgreSQL: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	})
	return conn
}

func pgBloatDSNFromConfig(cfg *pgx.ConnConfig, dbname, user, password string) string {
	u := &url.URL{
		Scheme: "postgres",
		Host:   fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Path:   "/" + dbname,
	}
	if user == "" {
		user = cfg.User
		password = cfg.Password
	}
	if password != "" {
		u.User = url.UserPassword(user, password)
	} else if user != "" {
		u.User = url.User(user)
	}
	q := url.Values{}
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return u.String()
}

func openDisposablePostgresBloatDB(t *testing.T, adminCfg *pgx.ConnConfig, plainRole bool) (db *gorm.DB, adminDB *pgx.Conn, roleName string) {
	t.Helper()
	admin := pgBloatConnect(t, adminCfg)
	seq := pgBloatTestSeq.Add(1)
	dbname := fmt.Sprintf("xui_bloat_%d_%d", os.Getpid(), seq)

	var password string
	ownerClause := ""
	if plainRole {
		roleName = fmt.Sprintf("xui_bloat_role_%d_%d", os.Getpid(), seq)
		password = "xuiBloatRolePass123"
		quotedRole := pgx.Identifier{roleName}.Sanitize()
		if _, err := admin.Exec(t.Context(), "CREATE ROLE "+quotedRole+" LOGIN PASSWORD '"+password+"'"); err != nil {
			t.Fatalf("create plain role: %v", err)
		}
		ownerClause = " OWNER " + quotedRole
	}
	quotedDB := pgx.Identifier{dbname}.Sanitize()
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+quotedDB+ownerClause); err != nil {
		t.Fatalf("create disposable database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cleanupConn, err := pgx.ConnectConfig(ctx, adminCfg)
		if err != nil {
			t.Errorf("cleanup connect: %v", err)
			return
		}
		defer cleanupConn.Close(ctx)
		if _, err := cleanupConn.Exec(ctx, "DROP DATABASE IF EXISTS "+quotedDB+" WITH (FORCE)"); err != nil {
			t.Errorf("drop disposable database %s: %v", dbname, err)
		}
		if roleName != "" {
			if _, err := cleanupConn.Exec(ctx, "DROP ROLE IF EXISTS "+pgx.Identifier{roleName}.Sanitize()); err != nil {
				t.Errorf("drop disposable role %s: %v", roleName, err)
			}
		}
	})

	dbAdminCfg := adminCfg.Copy()
	dbAdminCfg.Database = dbname
	adminDB = pgBloatConnect(t, dbAdminCfg)

	dsn := pgBloatDSNFromConfig(adminCfg, dbname, roleName, password)
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open gorm on disposable database: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("db pool: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return gdb, adminDB, roleName
}

func seedBloatedPublicClients(t *testing.T, db *gorm.DB, adminDB *pgx.Conn, totalRows int) {
	t.Helper()
	seedBloatedClients(t, db, adminDB, "public", totalRows)
}

// seedBloatedClients creates real migrated clients rows in the schema db resolves to, deletes
// most, and runs VACUUM (not FULL) so n_dead_tup drops to 0 while empty heap pages remain.
func seedBloatedClients(t *testing.T, db *gorm.DB, adminDB *pgx.Conn, schema string, totalRows int) {
	t.Helper()
	table := pgx.Identifier{schema, "clients"}.Sanitize()
	if err := db.AutoMigrate(&model.ClientRecord{}); err != nil {
		t.Fatalf("automigrate clients: %v", err)
	}
	pad := strings.Repeat("bloat-padding-", 30)
	rows := make([]model.ClientRecord, totalRows)
	for i := range rows {
		rows[i] = model.ClientRecord{
			Email:   fmt.Sprintf("bloat-%d@example.test", i),
			UUID:    fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
			SubID:   fmt.Sprintf("sub-%d", i),
			Comment: pad,
			Enable:  true,
		}
	}
	if err := db.CreateInBatches(&rows, 500).Error; err != nil {
		t.Fatalf("seed clients: %v", err)
	}
	// Delete 95% of rows so retained free space exceeds 70% while keeping live rows at the end.
	cutoff := (totalRows * 95) / 100
	if err := db.Exec("DELETE FROM "+table+" WHERE id <= ?", rows[cutoff-1].Id).Error; err != nil {
		t.Fatalf("delete clients for bloat: %v", err)
	}
	if _, err := adminDB.Exec(t.Context(), "VACUUM (ANALYZE) "+table); err != nil {
		t.Fatalf("vacuum %s: %v", table, err)
	}
}

// A failed check used to log its reason alone, which names the step and not what went wrong.
func TestPostgresClientsBloatFailureNamesItsCause(t *testing.T) {
	db, _, _ := openDisposablePostgresBloatDB(t, pgBloatAdminConfig(t), false)
	pool, err := db.DB()
	if err != nil {
		t.Fatalf("db pool: %v", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("close pool: %v", err)
	}
	res := newTestBloatDetector(db, 128<<10, 64<<10).run(t.Context())
	if res.Outcome != PostgresClientsBloatFailed || res.Reason != "transaction_start_failed" {
		t.Fatalf("closed pool = %+v, want failed/transaction_start_failed", res)
	}
	if line := res.Diagnostic(); !strings.Contains(line, `error="sql: database is closed"`) {
		t.Fatalf("diagnostic %q does not carry the database error", line)
	}
}

// A panel whose DSN names another schema keeps its tables there, and that is the one to inspect.
func TestPostgresClientsBloatFollowsThePanelSearchPath(t *testing.T) {
	adminCfg := pgBloatAdminConfig(t)
	publicDB, adminDB, _ := openDisposablePostgresBloatDB(t, adminCfg, false)
	var dbname string
	if err := publicDB.Raw("SELECT current_database()").Scan(&dbname).Error; err != nil {
		t.Fatalf("current_database: %v", err)
	}
	if _, err := adminDB.Exec(t.Context(), "CREATE SCHEMA panel"); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	panelDB, err := gorm.Open(postgres.Open(pgBloatDSNFromConfig(adminCfg, dbname, "", "")+"&search_path=panel"),
		&gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open the panel schema: %v", err)
	}
	if pool, err := panelDB.DB(); err == nil {
		t.Cleanup(func() { _ = pool.Close() })
	}
	seedBloatedClients(t, panelDB, adminDB, "panel", 1500)
	d := newTestBloatDetector(panelDB, 128<<10, 64<<10)

	for _, decoy := range []bool{false, true} {
		if decoy {
			if _, err := adminDB.Exec(t.Context(), "CREATE TABLE public.clients (id int)"); err != nil {
				t.Fatalf("create the decoy: %v", err)
			}
		}
		res := d.run(t.Context())
		if res.Outcome != PostgresClientsBloatUnverified || res.Reason != "pgstattuple_not_installed" || res.RelationBytes < 128<<10 {
			t.Fatalf("decoy in public=%t: %+v, want the panel's own bloated table, unverified/pgstattuple_not_installed", decoy, res)
		}
		if line := res.Diagnostic(); !strings.Contains(line, "table=panel.clients ") {
			t.Fatalf("decoy in public=%t: diagnostic %q does not name panel.clients", decoy, line)
		}
	}

	if _, err := adminDB.Exec(t.Context(), "CREATE EXTENSION pgstattuple"); err != nil {
		t.Fatalf("create pgstattuple: %v", err)
	}
	if res := d.run(t.Context()); res.Outcome != PostgresClientsBloatDetected || !res.ApproxVerified {
		t.Fatalf("with pgstattuple: %+v, want the bloat of panel.clients measured", res)
	}
}

func newTestBloatDetector(db *gorm.DB, minRelation, minFreeBytes int64) *postgresClientsBloatDetector {
	d := newPostgresClientsBloatDetector()
	d.db = db
	d.databaseRestoring = func() bool { return false }
	d.beginWork = func() (func(), bool) { return func() {}, true }
	d.workContext = func(budget time.Duration) (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), budget)
	}
	d.connectionGeneration = func() uint64 { return 1 }
	d.serverContextErr = func() error { return nil }
	d.minRelationBytes = minRelation
	d.minFreeBytes = minFreeBytes
	return d
}

func TestPostgresClientsBloatResetStatsRetainedBloat(t *testing.T) {
	adminCfg := pgBloatAdminConfig(t)
	db, adminDB, _ := openDisposablePostgresBloatDB(t, adminCfg, false)
	seedBloatedPublicClients(t, db, adminDB, 2000)

	// Reset statistics: zero update/delete/dead counters must not hide retained bloat.
	if _, err := adminDB.Exec(t.Context(), "SELECT pg_stat_reset()"); err != nil {
		t.Fatalf("pg_stat_reset: %v", err)
	}
	if _, err := adminDB.Exec(t.Context(), "SELECT pg_stat_clear_snapshot()"); err != nil {
		t.Fatalf("pg_stat_clear_snapshot: %v", err)
	}

	d := newTestBloatDetector(db, 128<<10, 64<<10)
	unverified := d.run(t.Context())
	if unverified.Outcome != PostgresClientsBloatUnverified || unverified.Reason != "pgstattuple_not_installed" {
		t.Fatalf("reset stats without extension = %+v, want unverified/pgstattuple_not_installed", unverified)
	}
	if unverified.ApproxVerified || !unverified.StatsResetPresent || unverified.UpdatedTuples != 0 || unverified.DeletedTuples != 0 {
		t.Fatalf("unexpected reset-stats unverified fields: %+v", unverified)
	}
	if strings.Contains(unverified.Diagnostic(), "approx_free_percent") {
		t.Fatalf("unverified diagnostic fabricated percentage: %s", unverified.Diagnostic())
	}

	if _, err := adminDB.Exec(t.Context(), "CREATE EXTENSION pgstattuple"); err != nil {
		t.Fatalf("create pgstattuple extension: %v", err)
	}
	detected := d.run(t.Context())
	if detected.Outcome != PostgresClientsBloatDetected || detected.Reason != "bloat_threshold_exceeded" {
		t.Fatalf("reset stats with pgstattuple = %+v, want bloat_detected/bloat_threshold_exceeded", detected)
	}
	if !detected.ApproxVerified || detected.ApproxFreePercent < 70.0 || detected.ApproxFreeBytes < 64<<10 {
		t.Fatalf("expected verified retained bloat after stats reset, got %+v", detected)
	}
	if detected.UpdatedTuples != 0 || detected.DeletedTuples != 0 || detected.DeadTuples != 0 {
		t.Fatalf("expected zero reset counters to remain hints only, got %+v", detected)
	}
}

func TestPostgresClientsBloatMissingExtensionAndPermissionDenied(t *testing.T) {
	adminCfg := pgBloatAdminConfig(t)

	t.Run("missing extension", func(t *testing.T) {
		db, adminDB, _ := openDisposablePostgresBloatDB(t, adminCfg, false)
		seedBloatedPublicClients(t, db, adminDB, 1500)
		res := newTestBloatDetector(db, 128<<10, 64<<10).run(t.Context())
		if res.Outcome != PostgresClientsBloatUnverified || res.Reason != "pgstattuple_not_installed" {
			t.Fatalf("missing extension = %+v, want unverified/pgstattuple_not_installed", res)
		}
		if res.ApproxVerified || res.RelationBytes < 128<<10 {
			t.Fatalf("unexpected missing-extension fields: %+v", res)
		}
		if strings.Contains(res.Diagnostic(), "approx_free_percent") {
			t.Fatalf("diagnostic fabricated free percent: %s", res.Diagnostic())
		}
	})

	t.Run("pgstattuple_approx function missing", func(t *testing.T) {
		db, adminDB, _ := openDisposablePostgresBloatDB(t, adminCfg, false)
		seedBloatedPublicClients(t, db, adminDB, 1500)
		if _, err := adminDB.Exec(t.Context(), "CREATE EXTENSION pgstattuple"); err != nil {
			t.Fatalf("create pgstattuple: %v", err)
		}
		if _, err := adminDB.Exec(t.Context(), "ALTER EXTENSION pgstattuple DROP FUNCTION pgstattuple_approx(regclass)"); err != nil {
			t.Fatalf("detach pgstattuple_approx: %v", err)
		}
		d := newTestBloatDetector(db, 128<<10, 64<<10)
		if res := d.run(t.Context()); res.Outcome != PostgresClientsBloatUnverified || res.Reason != "pgstattuple_approx_unavailable" || res.ApproxVerified {
			t.Fatalf("detached function = %+v, want unverified/pgstattuple_approx_unavailable", res)
		}
		if _, err := adminDB.Exec(t.Context(), "DROP FUNCTION pgstattuple_approx(regclass)"); err != nil {
			t.Fatalf("drop pgstattuple_approx: %v", err)
		}
		res := d.run(t.Context())
		if res.Outcome != PostgresClientsBloatUnverified || res.Reason != "pgstattuple_approx_unavailable" {
			t.Fatalf("missing function = %+v, want unverified/pgstattuple_approx_unavailable", res)
		}
		if res.ApproxVerified {
			t.Fatalf("ApproxVerified should be false: %+v", res)
		}
	})

	t.Run("plain non-superuser role without pg_stat_scan_tables", func(t *testing.T) {
		db, adminDB, roleName := openDisposablePostgresBloatDB(t, adminCfg, true)
		if _, err := adminDB.Exec(t.Context(), `CREATE SCHEMA "bloat stats"; CREATE EXTENSION pgstattuple WITH SCHEMA "bloat stats"`); err != nil {
			t.Fatalf("install pgstattuple in relocated schema: %v", err)
		}
		role := pgx.Identifier{roleName}.Sanitize()
		if _, err := adminDB.Exec(t.Context(), `GRANT USAGE ON SCHEMA "bloat stats" TO `+role); err != nil {
			t.Fatalf("grant fixture schema usage: %v", err)
		}
		seedBloatedPublicClients(t, db, adminDB, 1500)

		d := newTestBloatDetector(db, 128<<10, 64<<10)
		assertDenied := func() {
			t.Helper()
			res := d.run(t.Context())
			if res.Outcome != PostgresClientsBloatUnverified || res.Reason != "pgstattuple_permission_denied" {
				t.Fatalf("plain role = %+v, want unverified/pgstattuple_permission_denied", res)
			}
			if res.ApproxVerified || res.RelationBytes < 128<<10 {
				t.Fatalf("unexpected plain-role fields: %+v", res)
			}
			if strings.Contains(res.Diagnostic(), "approx_free_percent") || strings.Contains(res.Diagnostic(), "approx_free_bytes") {
				t.Fatalf("plain-role diagnostic fabricated approx metrics: %s", res.Diagnostic())
			}
		}
		assertDenied()
		if _, err := adminDB.Exec(t.Context(), `GRANT EXECUTE ON FUNCTION "bloat stats".pgstattuple_approx(regclass) TO `+role); err != nil {
			t.Fatalf("grant fixture function execute: %v", err)
		}
		res := d.run(t.Context())
		if res.Outcome != PostgresClientsBloatDetected || !res.ApproxVerified || res.ApproxFreePercent < 70 || res.ApproxFreeBytes < 64<<10 {
			t.Errorf("narrow function grant = %+v, want verified retained bloat", res)
		}
		if _, err := adminDB.Exec(t.Context(), `REVOKE EXECUTE ON FUNCTION "bloat stats".pgstattuple_approx(regclass) FROM `+role); err != nil {
			t.Fatalf("revoke fixture function execute: %v", err)
		}
		assertDenied()
		// Prove zero role grants were added by the detector.
		var memberships int64
		if err := adminDB.QueryRow(t.Context(), `SELECT count(*) FROM pg_auth_members m
			JOIN pg_roles r ON r.oid = m.member WHERE r.rolname = $1`, roleName).Scan(&memberships); err != nil {
			t.Fatalf("check role memberships: %v", err)
		}
		if memberships != 0 {
			t.Fatalf("plain role acquired %d memberships, want 0", memberships)
		}
	})
}

func TestPostgresClientsBloatThresholdsAndReadOnlyNoMutation(t *testing.T) {
	adminCfg := pgBloatAdminConfig(t)
	db, adminDB, _ := openDisposablePostgresBloatDB(t, adminCfg, false)
	if _, err := adminDB.Exec(t.Context(), "CREATE EXTENSION pgstattuple"); err != nil {
		t.Fatalf("create pgstattuple: %v", err)
	}
	seedBloatedPublicClients(t, db, adminDB, 2000)

	// Default 128 MiB threshold classifies small test table as healthy.
	defaultRes := newTestBloatDetector(db, postgresClientsBloatMinRelation, postgresClientsBloatMinFreeBytes).run(t.Context())
	if defaultRes.Outcome != PostgresClientsBloatHealthy || defaultRes.Reason != "below_relation_size_threshold" {
		t.Fatalf("default threshold = %+v, want healthy/below_relation_size_threshold", defaultRes)
	}
	if defaultRes.ApproxVerified {
		t.Fatalf("cheap size skip should not run pgstattuple_approx: %+v", defaultRes)
	}

	type catalogSnapshot struct {
		rows       int64
		indexes    int64
		triggers   int64
		extensions int64
		grants     int64
	}
	snapshot := func() catalogSnapshot {
		t.Helper()
		var s catalogSnapshot
		if err := adminDB.QueryRow(t.Context(), `SELECT
			(SELECT count(*) FROM public.clients),
			(SELECT count(*) FROM pg_index WHERE indrelid = 'public.clients'::regclass),
			(SELECT count(*) FROM pg_trigger WHERE tgrelid = 'public.clients'::regclass AND NOT tgisinternal),
			(SELECT count(*) FROM pg_extension),
			(SELECT count(*) FROM pg_auth_members)`).Scan(&s.rows, &s.indexes, &s.triggers, &s.extensions, &s.grants); err != nil {
			t.Fatalf("read catalog snapshot: %v", err)
		}
		return s
	}

	before := snapshot()
	detected := newTestBloatDetector(db, 128<<10, 64<<10).run(t.Context())
	after := snapshot()
	if detected.Outcome != PostgresClientsBloatDetected || detected.Reason != "bloat_threshold_exceeded" {
		t.Fatalf("bloated table = %+v, want bloat_detected/bloat_threshold_exceeded", detected)
	}
	if before != after {
		t.Fatalf("read-only detector mutated catalog/table: before=%+v after=%+v", before, after)
	}

	// After operator maintenance compacts the table, detector reports healthy.
	if _, err := adminDB.Exec(t.Context(), "VACUUM (FULL, ANALYZE) public.clients"); err != nil {
		t.Fatalf("operator vacuum full in test fixture: %v", err)
	}
	healthy := newTestBloatDetector(db, 1, 1).run(t.Context())
	if healthy.Outcome != PostgresClientsBloatHealthy || healthy.Reason != "below_free_percent_threshold" {
		t.Fatalf("post-compaction table = %+v, want healthy/below_free_percent_threshold", healthy)
	}
	if !healthy.ApproxVerified || healthy.ApproxFreePercent >= 70.0 {
		t.Fatalf("expected low free percent after compaction, got %+v", healthy)
	}

	// Missing table and non-ordinary table skip cleanly.
	if _, err := adminDB.Exec(t.Context(), "DROP TABLE public.clients"); err != nil {
		t.Fatalf("drop clients: %v", err)
	}
	missing := newTestBloatDetector(db, 1, 1).run(t.Context())
	if missing.Outcome != PostgresClientsBloatSkipped || missing.Reason != "table_missing" {
		t.Fatalf("missing table = %+v, want skipped/table_missing", missing)
	}
	if _, err := adminDB.Exec(t.Context(), "CREATE VIEW public.clients AS SELECT 1 AS id"); err != nil {
		t.Fatalf("create view: %v", err)
	}
	viewRes := newTestBloatDetector(db, 1, 1).run(t.Context())
	if viewRes.Outcome != PostgresClientsBloatSkipped || viewRes.Reason != "not_ordinary_table" {
		t.Fatalf("view = %+v, want skipped/not_ordinary_table", viewRes)
	}
}

func TestPostgresClientsBloatMaintenanceAdmissionAndCancellation(t *testing.T) {
	adminCfg := pgBloatAdminConfig(t)
	db, adminDB, _ := openDisposablePostgresBloatDB(t, adminCfg, false)
	seedBloatedPublicClients(t, db, adminDB, 200)

	t.Run("database restoring skips", func(t *testing.T) {
		d := newTestBloatDetector(db, 1, 1)
		d.databaseRestoring = func() bool { return true }
		res := d.run(t.Context())
		if res.Outcome != PostgresClientsBloatSkipped || res.Reason != "database_maintenance_active" {
			t.Fatalf("restoring = %+v, want skipped/database_maintenance_active", res)
		}
	})

	t.Run("BeginDatabaseWork denied skips", func(t *testing.T) {
		d := newTestBloatDetector(db, 1, 1)
		d.beginWork = func() (func(), bool) { return nil, false }
		res := d.run(t.Context())
		if res.Outcome != PostgresClientsBloatSkipped || res.Reason != "database_maintenance_active" {
			t.Fatalf("beginWork denied = %+v, want skipped/database_maintenance_active", res)
		}
	})

	t.Run("canceled parent context skips", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		res := newTestBloatDetector(db, 1, 1).run(ctx)
		if res.Outcome != PostgresClientsBloatSkipped || res.Reason != "canceled" {
			t.Fatalf("canceled = %+v, want skipped/canceled", res)
		}
	})

	t.Run("connection generation change skips", func(t *testing.T) {
		var gen atomic.Uint64
		gen.Store(1)
		d := newTestBloatDetector(db, 1, 1)
		d.connectionGeneration = func() uint64 { return gen.Add(1) }
		res := d.run(t.Context())
		if res.Outcome != PostgresClientsBloatSkipped || res.Reason != "connection_generation_changed" {
			t.Fatalf("generation changed = %+v, want skipped/connection_generation_changed", res)
		}
	})

	t.Run("conflicting lock honors lock_timeout without killing holder", func(t *testing.T) {
		tx, err := adminDB.Begin(t.Context())
		if err != nil {
			t.Fatalf("begin holder tx: %v", err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(t.Context(), "LOCK TABLE public.clients IN ACCESS EXCLUSIVE MODE"); err != nil {
			t.Fatalf("lock public.clients: %v", err)
		}

		d := newTestBloatDetector(db, 1, 1)
		d.lockTimeout = 150 * time.Millisecond
		d.timeBudget = 5 * time.Second
		start := time.Now()
		res := d.run(t.Context())
		elapsed := time.Since(start)
		if res.Outcome != PostgresClientsBloatSkipped || res.Reason != "lock_timeout" {
			t.Fatalf("lock contention = %+v, want skipped/lock_timeout", res)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("lock_timeout took %v, expected bounded exit", elapsed)
		}

		// Verify lock holder remained alive and intact.
		var ping int
		if err := tx.QueryRow(t.Context(), "SELECT "+strconv.Itoa(1)).Scan(&ping); err != nil || ping != 1 {
			t.Fatalf("lock holder disrupted: ping=%d err=%v", ping, err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatalf("lock holder commit failed: %v", err)
		}
	})
}
