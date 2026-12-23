package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var pgCompactionTestSequence atomic.Uint64

func pgCompactionAdminConfig(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to run PostgreSQL clients-compaction tests")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse XUI_TEST_PG_DSN: %v", err)
	}
	return cfg
}

func pgCompactionConnect(t *testing.T, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("connect PostgreSQL test database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	})
	return conn
}

func pgCompactionConnectDatabase(t *testing.T, cfg *pgx.ConnConfig, dbname string) *pgx.Conn {
	t.Helper()
	clone := cfg.Copy()
	clone.Database = dbname
	return pgCompactionConnect(t, clone)
}

func pgCompactionConnectDSN(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse PostgreSQL test DSN: %v", err)
	}
	return pgCompactionConnect(t, cfg)
}

func pgCompactionCreateRole(t *testing.T, adminCfg *pgx.ConnConfig) (string, string) {
	t.Helper()
	admin := pgCompactionConnect(t, adminCfg)
	role := fmt.Sprintf("xui_comp_role_%d_%d", os.Getpid(), pgCompactionTestSequence.Add(1))
	password := "xuiCompTestPass123"
	quotedRole := pgx.Identifier{role}.Sanitize()
	_, err := admin.Exec(t.Context(), "CREATE ROLE "+quotedRole+" LOGIN PASSWORD '"+password+"'")
	if err != nil {
		t.Fatalf("create PostgreSQL test role: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cleanupAdmin, err := pgx.ConnectConfig(ctx, adminCfg)
		if err != nil {
			t.Errorf("connect for role cleanup: %v", err)
			return
		}
		defer cleanupAdmin.Close(ctx)
		if _, err := cleanupAdmin.Exec(ctx, "DROP ROLE IF EXISTS "+quotedRole); err != nil {
			t.Errorf("drop role %s: %v", role, err)
		}
	})
	return role, password
}

func pgCompactionCreateDatabase(t *testing.T, adminCfg *pgx.ConnConfig, owner string) string {
	t.Helper()
	admin := pgCompactionConnect(t, adminCfg)
	dbname := fmt.Sprintf("xui_comp_%d_%d", os.Getpid(), pgCompactionTestSequence.Add(1))
	statement := "CREATE DATABASE " + pgx.Identifier{dbname}.Sanitize()
	if owner != "" {
		statement += " OWNER " + pgx.Identifier{owner}.Sanitize()
	}
	if _, err := admin.Exec(t.Context(), statement); err != nil {
		t.Fatalf("create PostgreSQL test database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cleanupAdmin, err := pgx.ConnectConfig(ctx, adminCfg)
		if err != nil {
			t.Errorf("connect for database cleanup: %v", err)
			return
		}
		defer cleanupAdmin.Close(ctx)
		if _, err := cleanupAdmin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbname}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop database %s: %v", dbname, err)
		}
	})
	return dbname
}

func pgCompactionURL(t *testing.T, adminCfg *pgx.ConnConfig, dbname, user, password string) string {
	t.Helper()
	host := adminCfg.Host
	if strings.HasPrefix(host, "/") || host == "" {
		t.Skip("clients-compaction tests need a TCP PostgreSQL test server")
	}
	port := adminCfg.Port
	if port == 0 {
		port = 5432
	}
	u := &url.URL{
		Scheme:   "postgres",
		Host:     net.JoinHostPort(host, strconv.Itoa(int(port))),
		Path:     "/" + dbname,
		RawQuery: "sslmode=disable",
	}
	if user == "" {
		user, password = adminCfg.User, adminCfg.Password
	}
	if password != "" {
		u.User = url.UserPassword(user, password)
	} else {
		u.User = url.User(user)
	}
	return u.String()
}

func pgCompactionAdminDatabase(t *testing.T, adminCfg *pgx.ConnConfig) (string, string, *pgx.Conn) {
	t.Helper()
	dbname := pgCompactionCreateDatabase(t, adminCfg, "")
	dsn := pgCompactionURL(t, adminCfg, dbname, adminCfg.User, adminCfg.Password)
	adminDB := pgCompactionConnectDatabase(t, adminCfg, dbname)
	return dbname, dsn, adminDB
}

func pgCompactionRoleDatabase(t *testing.T, adminCfg *pgx.ConnConfig) (role, password, dbname, dsn string, adminDB *pgx.Conn) {
	t.Helper()
	role, password = pgCompactionCreateRole(t, adminCfg)
	dbname = pgCompactionCreateDatabase(t, adminCfg, role)
	dsn = pgCompactionURL(t, adminCfg, dbname, role, password)
	adminDB = pgCompactionConnectDatabase(t, adminCfg, dbname)
	return role, password, dbname, dsn, adminDB
}

func pgCompactionOpenGorm(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	t.Setenv("XUI_DB_TYPE", "postgres")
	t.Setenv("XUI_DB_DSN", dsn)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open GORM PostgreSQL test database: %v", err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return db
}

func pgCompactionExtensionAvailable(t *testing.T, adminDB *pgx.Conn, name string) bool {
	t.Helper()
	var available bool
	if err := adminDB.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = $1)", name).Scan(&available); err != nil {
		t.Fatalf("check available extension %s: %v", name, err)
	}
	return available
}

func pgCompactionRequireExtension(t *testing.T, adminDB *pgx.Conn, name string) {
	t.Helper()
	if !pgCompactionExtensionAvailable(t, adminDB, name) {
		t.Skipf("PostgreSQL test server does not provide extension %s", name)
	}
	if _, err := adminDB.Exec(t.Context(), "CREATE EXTENSION IF NOT EXISTS "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create extension %s: %v", name, err)
	}
}

func pgCompactionExtensionVersion(t *testing.T, conn *pgx.Conn, name string) string {
	t.Helper()
	var version string
	if err := conn.QueryRow(t.Context(), "SELECT extversion FROM pg_extension WHERE extname = $1", name).Scan(&version); err != nil {
		t.Fatalf("read extension %s version: %v", name, err)
	}
	return version
}

func pgCompactionServerMajor(t *testing.T, conn *pgx.Conn) int {
	t.Helper()
	var version int
	if err := conn.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int / 10000").Scan(&version); err != nil {
		t.Fatalf("read PostgreSQL server major: %v", err)
	}
	return version
}

func pgCompactionGrantRepackAccess(t *testing.T, adminDB *pgx.Conn, role string) {
	t.Helper()
	quotedRole := pgx.Identifier{role}.Sanitize()
	statements := []string{
		"GRANT USAGE, CREATE ON SCHEMA repack TO " + quotedRole,
		"GRANT SELECT ON repack.tables, repack.primary_keys TO " + quotedRole,
		"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA repack TO " + quotedRole,
	}
	for _, statement := range statements {
		if _, err := adminDB.Exec(t.Context(), statement); err != nil {
			t.Fatalf("grant pg_repack access (%s): %v", statement, err)
		}
	}
}

func pgCompactionCreateClients(t *testing.T, conn *pgx.Conn, rows, keepEvery int) {
	t.Helper()
	pgCompactionCreateClientsWithSQL(t, conn,
		`CREATE TABLE public.clients (id bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, email text NOT NULL UNIQUE, payload text NOT NULL)`,
		rows, keepEvery)
}

func pgCompactionCreateClientsWithSQL(t *testing.T, conn *pgx.Conn, createSQL string, rows, keepEvery int) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), "DROP TABLE IF EXISTS public.clients CASCADE"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), createSQL); err != nil {
		t.Fatalf("create public.clients fixture: %v", err)
	}
	if rows > 0 {
		if _, err := conn.Exec(t.Context(),
			`INSERT INTO public.clients(email, payload)
			 SELECT 'client-' || g || '@example.test', repeat('x', 500) FROM generate_series(1, $1) AS g`, rows); err != nil {
			t.Fatalf("insert public.clients fixture: %v", err)
		}
	}
	if keepEvery > 1 {
		if _, err := conn.Exec(t.Context(), `DELETE FROM public.clients WHERE id % $1::bigint <> 1`, keepEvery); err != nil {
			t.Fatalf("delete public.clients fixture rows: %v", err)
		}
		if _, err := conn.Exec(t.Context(), "VACUUM public.clients"); err != nil {
			t.Fatalf("vacuum public.clients fixture: %v", err)
		}
		pgCompactionWaitForModificationStats(t, conn)
	}
}

func pgCompactionWaitForModificationStats(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var modifications int64
		err := conn.QueryRow(t.Context(), `SELECT COALESCE(n_tup_upd, 0)::bigint + COALESCE(n_tup_del, 0)::bigint
			FROM pg_stat_user_tables WHERE relid = 'public.clients'::regclass`).Scan(&modifications)
		if err == nil && modifications > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("public.clients modification stats did not become visible: error=%v modifications=%d", err, modifications)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func pgCompactionTestCompactor(t *testing.T, db *gorm.DB, dsn string) *postgresClientsCompactor {
	t.Helper()
	c := newPostgresClientsCompactor()
	c.db = db
	c.dsn = dsn
	c.minRelationBytes = 0
	c.minFreePercent = 70
	c.minFreeBytes = 0
	c.longTransaction = time.Hour
	c.diskCheck = func(context.Context, *sql.DB, *pgx.Conn, int64, int64, int) error { return nil }
	return c
}

func pgCompactionDefaultCompactor(t *testing.T, db *gorm.DB, dsn string) *postgresClientsCompactor {
	t.Helper()
	c := newPostgresClientsCompactor()
	c.db = db
	c.dsn = dsn
	c.diskCheck = func(context.Context, *sql.DB, *pgx.Conn, int64, int64, int) error { return nil }
	return c
}

func pgCompactionFakePath(serverMajor int) string {
	return fmt.Sprintf("/usr/lib/postgresql/%d/bin/pg_repack", serverMajor)
}

func pgCompactionConfigureFakeRepack(c *postgresClientsCompactor, fakePath, extVersion string, maintain func(context.Context, []string) (string, error)) {
	c.lookPath = func(string) (string, error) { return fakePath, nil }
	c.evalSymlinks = func(string) (string, error) { return fakePath, nil }
	c.runCommand = func(ctx context.Context, name string, args, env []string) (string, error) {
		if len(args) == 1 && args[0] == "--version" {
			return "pg_repack " + extVersion, nil
		}
		if maintain != nil {
			return maintain(ctx, args)
		}
		return "", errors.New("unexpected pg_repack invocation")
	}
}

func pgCompactionRequireBinary(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("pg_repack")
	if err != nil {
		t.Skip("pg_repack binary is not installed")
	}
	return bin
}

func pgCompactionAssertSkipped(t *testing.T, result PostgresClientsCompactionResult, reason string) {
	t.Helper()
	if result.Outcome != PostgresClientsCompactionSkipped || result.Reason != reason {
		t.Fatalf("result = %+v, want skipped reason %q", result, reason)
	}
}

func pgCompactionAssertLockFree(t *testing.T, adminCfg *pgx.ConnConfig, dbname string) {
	t.Helper()
	cfg := adminCfg.Copy()
	cfg.Database = dbname
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("connect for advisory-lock probe: %v", err)
	}
	defer conn.Close(context.Background())
	var acquired bool
	if err := conn.QueryRow(t.Context(), "SELECT pg_try_advisory_lock($1)", postgresClientsLockKey).Scan(&acquired); err != nil {
		t.Fatalf("probe advisory lock: %v", err)
	}
	if !acquired {
		t.Fatal("clients-compaction advisory lock remained held after run")
	}
	if _, err := conn.Exec(t.Context(), "SELECT pg_advisory_unlock($1)", postgresClientsLockKey); err != nil {
		t.Fatalf("release probe advisory lock: %v", err)
	}
}

func pgCompactionWaitChannel(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}
