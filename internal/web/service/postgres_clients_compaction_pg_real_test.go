package service

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPostgresClientsCompactionSuccessfulRepackPreservesDataAndIsIdempotent(t *testing.T) {
	adminCfg := pgCompactionAdminConfig(t)
	pgCompactionRequireBinary(t)
	role, _, _, dsn, adminDB := pgCompactionRoleDatabase(t, adminCfg)
	pgCompactionRequireExtension(t, adminDB, "pgstattuple")
	pgCompactionRequireExtension(t, adminDB, "pg_repack")
	if _, err := adminDB.Exec(t.Context(), "GRANT pg_stat_scan_tables TO "+quotePGTestIdentifier(role)); err != nil {
		t.Fatal(err)
	}
	pgCompactionGrantRepackAccess(t, adminDB, role)

	roleConn := pgCompactionConnectDSN(t, dsn)
	const rows, keepEvery = 30000, 100
	pgCompactionCreateClients(t, roleConn, rows, keepEvery)
	gdb := pgCompactionOpenGorm(t, dsn)
	c := pgCompactionTestCompactor(t, gdb, dsn)
	var requiredDisk atomic.Int64
	c.diskCheck = func(_ context.Context, _ *sql.DB, _ *pgx.Conn, _ int64, required int64, _ int) error {
		requiredDisk.Store(required)
		return nil
	}

	writer := pgCompactionConnectDSN(t, dsn)
	stopWriter := make(chan struct{})
	writerReady := make(chan struct{})
	var readyOnce sync.Once
	var writes atomic.Int64
	expected := make(map[string]string)
	expectedMu := sync.Mutex{}
	writerDone := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stopWriter:
				writerDone <- nil
				return
			default:
			}
			email := fmt.Sprintf("writer-%d@example.test", i)
			payload := fmt.Sprintf("payload-%d", i)
			var id int64
			if err := writer.QueryRow(t.Context(), `INSERT INTO public.clients(email, payload) VALUES($1, $2) RETURNING id`,
				email, payload).Scan(&id); err != nil {
				writerDone <- fmt.Errorf("writer insert: %w", err)
				return
			}
			expectedMu.Lock()
			expected[email] = payload
			expectedMu.Unlock()
			if i%4 == 0 {
				if _, err := writer.Exec(t.Context(), "DELETE FROM public.clients WHERE id = $1", id); err != nil {
					writerDone <- fmt.Errorf("writer delete: %w", err)
					return
				}
				expectedMu.Lock()
				delete(expected, email)
				expectedMu.Unlock()
			} else {
				updated := payload + "-updated"
				if _, err := writer.Exec(t.Context(), "UPDATE public.clients SET payload = $1 WHERE id = $2", updated, id); err != nil {
					writerDone <- fmt.Errorf("writer update: %w", err)
					return
				}
				expectedMu.Lock()
				expected[email] = updated
				expectedMu.Unlock()
			}
			writes.Add(1)
			readyOnce.Do(func() { close(writerReady) })
		}
	}()
	pgCompactionWaitChannel(t, writerReady, "concurrent writer start")

	defaultRun := runPostgresClientsCompactionCommand
	started := make(chan struct{})
	var startedOnce sync.Once
	var mainCalls, writesAtStart, writesAtEnd atomic.Int64
	expectedArgs := []string{
		"--no-superuser-check",
		"--no-kill-backend",
		"--wait-timeout=5",
		"--table=public.clients",
	}
	c.runCommand = func(ctx context.Context, name string, args, env []string) (string, error) {
		if len(args) == 1 && args[0] == "--version" {
			return defaultRun(ctx, name, args, env)
		}
		mainCalls.Add(1)
		if !slices.Equal(args, expectedArgs) {
			return "", fmt.Errorf("unexpected pg_repack arguments: %v", args)
		}
		for _, arg := range args {
			if strings.Contains(arg, "postgres://") || strings.Contains(arg, "xuiCompTestPass123") {
				return "", fmt.Errorf("secret leaked into pg_repack arguments: %q", arg)
			}
		}
		startedOnce.Do(func() { close(started) })
		writesAtStart.Store(writes.Load())
		out, err := defaultRun(ctx, name, args, env)
		writesAtEnd.Store(writes.Load())
		return out, err
	}

	resultCh := make(chan PostgresClientsCompactionResult, 1)
	go func() { resultCh <- c.run(t.Context()) }()
	select {
	case <-started:
	case result := <-resultCh:
		close(stopWriter)
		<-writerDone
		t.Fatalf("compaction finished before invoking pg_repack: %+v", result)
	case <-time.After(10 * time.Second):
		close(stopWriter)
		t.Fatal("timed out waiting for real pg_repack start")
	}
	var result PostgresClientsCompactionResult
	select {
	case result = <-resultCh:
	case <-time.After(60 * time.Second):
		close(stopWriter)
		t.Fatal("real pg_repack compaction timed out")
	}
	close(stopWriter)
	if err := <-writerDone; err != nil {
		t.Fatalf("concurrent writer failed during repack: %v", err)
	}
	if result.Outcome != PostgresClientsCompactionCompacted || result.Reason != "compacted" {
		t.Fatalf("compaction result = %+v, want compacted", result)
	}
	if writesAtEnd.Load() <= writesAtStart.Load() {
		t.Fatalf("writer did not complete operations during repack: before=%d after=%d", writesAtStart.Load(), writesAtEnd.Load())
	}
	if requiredDisk.Load() <= 2*result.RelationBytesBefore {
		t.Fatalf("required disk = %d, want > 2*relation (%d)", requiredDisk.Load(), result.RelationBytesBefore)
	}
	if result.RelationBytesAfter >= result.RelationBytesBefore || result.HeapBytesAfter >= result.HeapBytesBefore {
		t.Fatalf("relation did not shrink: before=%+v", result)
	}
	if result.FreeBytesAfter >= result.FreeBytesBefore || result.FreePercentAfter >= result.FreePercentBefore {
		t.Fatalf("free space did not decrease: before=%+v", result)
	}
	if result.FreePercentBefore < 70 {
		t.Fatalf("fixture free percent before = %.2f, want >= 70", result.FreePercentBefore)
	}

	var seeded int64
	if err := roleConn.QueryRow(t.Context(),
		"SELECT count(*) FROM public.clients WHERE email LIKE 'client-%@example.test'").Scan(&seeded); err != nil {
		t.Fatal(err)
	}
	wantSeeded := int64((rows-1)/keepEvery + 1)
	if seeded != wantSeeded {
		t.Fatalf("seeded rows after repack = %d, want %d", seeded, wantSeeded)
	}
	rowsAfter, err := roleConn.Query(t.Context(), "SELECT email, payload FROM public.clients WHERE email LIKE 'writer-%@example.test'")
	if err != nil {
		t.Fatal(err)
	}
	gotTracked := make(map[string]string)
	for rowsAfter.Next() {
		var email, payload string
		if err := rowsAfter.Scan(&email, &payload); err != nil {
			rowsAfter.Close()
			t.Fatal(err)
		}
		gotTracked[email] = payload
	}
	if err := rowsAfter.Err(); err != nil {
		rowsAfter.Close()
		t.Fatal(err)
	}
	rowsAfter.Close()
	expectedMu.Lock()
	for email, payload := range expected {
		if gotTracked[email] != payload {
			expectedMu.Unlock()
			t.Fatalf("tracked row %s payload = %q, want %q", email, gotTracked[email], payload)
		}
	}
	for email := range gotTracked {
		if _, ok := expected[email]; !ok {
			expectedMu.Unlock()
			t.Fatalf("repack left an unexpected tracked row %q", email)
		}
	}
	expectedMu.Unlock()

	var hasPrimary, hasEmailUnique bool
	idxRows, err := roleConn.Query(t.Context(), `SELECT c.relname, i.indisprimary, i.indisunique
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = 'public.clients'::regclass AND i.indisvalid`)
	if err != nil {
		t.Fatal(err)
	}
	for idxRows.Next() {
		var name string
		var primary, unique bool
		if err := idxRows.Scan(&name, &primary, &unique); err != nil {
			idxRows.Close()
			t.Fatal(err)
		}
		if primary {
			hasPrimary = true
		}
		if name == "clients_email_key" && unique {
			hasEmailUnique = true
		}
	}
	idxRows.Close()
	if !hasPrimary || !hasEmailUnique {
		t.Fatalf("indexes after repack: primary=%t email_unique=%t, want both", hasPrimary, hasEmailUnique)
	}

	var payload string
	if err := roleConn.QueryRow(t.Context(),
		"SELECT payload FROM public.clients WHERE email = 'client-1@example.test'").Scan(&payload); err != nil || payload != strings.Repeat("x", 500) {
		t.Fatalf("read through public.clients after repack: len=%d err=%v", len(payload), err)
	}
	if _, err := roleConn.Exec(t.Context(),
		"INSERT INTO public.clients(email, payload) VALUES('post-repack@example.test', 'ok')"); err != nil {
		t.Fatal(err)
	}
	if _, err := roleConn.Exec(t.Context(), "UPDATE public.clients SET payload = 'ok2' WHERE email = 'post-repack@example.test'"); err != nil {
		t.Fatal(err)
	}
	if _, err := roleConn.Exec(t.Context(), "DELETE FROM public.clients WHERE email = 'post-repack@example.test'"); err != nil {
		t.Fatal(err)
	}

	repeated := c.run(t.Context())
	pgCompactionAssertSkipped(t, repeated, "below_free_percent_threshold")
	if mainCalls.Load() != 1 {
		t.Fatalf("pg_repack main invocations = %d, want 1 after healthy repeat", mainCalls.Load())
	}
}

func TestPostgresClientsCompactionRealPgRepackDoesNotKillLockHolder(t *testing.T) {
	adminCfg := pgCompactionAdminConfig(t)
	pgCompactionRequireBinary(t)
	role, password, _, dsn, adminDB := pgCompactionRoleDatabase(t, adminCfg)
	pgCompactionRequireExtension(t, adminDB, "pgstattuple")
	pgCompactionRequireExtension(t, adminDB, "pg_repack")
	if _, err := adminDB.Exec(t.Context(), "GRANT pg_stat_scan_tables TO "+quotePGTestIdentifier(role)); err != nil {
		t.Fatal(err)
	}
	pgCompactionGrantRepackAccess(t, adminDB, role)
	roleConn := pgCompactionConnectDSN(t, dsn)
	pgCompactionCreateClients(t, roleConn, 1000, 100)
	gdb := pgCompactionOpenGorm(t, dsn)
	c := pgCompactionTestCompactor(t, gdb, dsn)

	blocker := pgCompactionConnectDSN(t, dsn)
	tx, err := blocker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var blockerPID int
	var count int64
	if err := tx.QueryRow(t.Context(), "SELECT pg_backend_pid(), count(*) FROM public.clients").Scan(&blockerPID, &count); err != nil {
		t.Fatal(err)
	}
	defaultRun := runPostgresClientsCompactionCommand
	argsSeen := make(chan []string, 1)
	c.runCommand = func(ctx context.Context, name string, args, env []string) (string, error) {
		if len(args) == 1 && args[0] == "--version" {
			return defaultRun(ctx, name, args, env)
		}
		argsSeen <- slices.Clone(args)
		return defaultRun(ctx, name, args, env)
	}
	start := time.Now()
	result := c.run(t.Context())
	if result.Outcome != PostgresClientsCompactionFailed {
		_ = tx.Rollback(t.Context())
		t.Fatalf("locked-table result = %+v, want a failed verification/command outcome", result)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		_ = tx.Rollback(t.Context())
		t.Fatalf("pg_repack failed after %v, expected it to honor wait-timeout", elapsed)
	}
	select {
	case args := <-argsSeen:
		if !slices.Contains(args, "--no-kill-backend") || !slices.Contains(args, "--wait-timeout=5") {
			_ = tx.Rollback(t.Context())
			t.Fatalf("pg_repack lock-wait arguments = %v, want --no-kill-backend and --wait-timeout=5", args)
		}
	default:
		_ = tx.Rollback(t.Context())
		t.Fatal("pg_repack was not invoked while the lock holder blocked it")
	}
	if strings.Contains(result.Detail, password) {
		_ = tx.Rollback(t.Context())
		t.Fatalf("failure detail leaked password: %q", result.Detail)
	}
	var currentPID int
	if err := tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&currentPID); err != nil || currentPID != blockerPID {
		_ = tx.Rollback(t.Context())
		t.Fatalf("lock-holder backend was terminated: pid=%d error=%v", currentPID, err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	var afterCount int64
	if err := roleConn.QueryRow(t.Context(), "SELECT count(*) FROM public.clients").Scan(&afterCount); err != nil || afterCount != count {
		t.Fatalf("rows after failed repack = %d error=%v, want %d", afterCount, err, count)
	}
}

func TestPostgresRestoreWithMaintenanceExtensionsAndNonSuperuser(t *testing.T) {
	adminCfg := pgCompactionAdminConfig(t)
	for _, tool := range []string{"pg_dump", "pg_restore", "psql"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	_, _, _, dsn, adminDB := pgCompactionRoleDatabase(t, adminCfg)
	pgCompactionRequireExtension(t, adminDB, "pgstattuple")
	pgCompactionRequireExtension(t, adminDB, "pg_repack")
	roleConn := pgCompactionConnectDSN(t, dsn)
	if _, err := roleConn.Exec(t.Context(), `CREATE TABLE public.restore_probe (id integer PRIMARY KEY, value text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := roleConn.Exec(t.Context(), `INSERT INTO public.restore_probe(id, value) VALUES (1, 'before')`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_DB_TYPE", "postgres")
	t.Setenv("XUI_DB_DSN", dsn)
	dump, err := (&ServerService{}).exportPostgresDB()
	if err != nil {
		t.Fatalf("exportPostgresDB with extensions: %v", err)
	}
	if _, err := roleConn.Exec(t.Context(), `UPDATE public.restore_probe SET value = 'after' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dumpPath := filepath.Join(dir, "backup.dump")
	if err := os.WriteFile(dumpPath, dump, 0o600); err != nil {
		t.Fatal(err)
	}
	sqlPath := filepath.Join(dir, "restore.sql")
	restoreBin, err := exec.LookPath("pg_restore")
	if err != nil {
		t.Fatal(err)
	}
	if err := renderPostgresRestoreSQL(t.Context(), restoreBin, dumpPath, sqlPath); err != nil {
		t.Fatalf("renderPostgresRestoreSQL: %v", err)
	}
	if err := checkRestrictedRestoreSQL(sqlPath); err != nil {
		t.Fatalf("rendered restore SQL is not restricted: %v", err)
	}
	rendered, err := os.ReadFile(sqlPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rendered), "DROP EXTENSION") || strings.Contains(string(rendered), "CREATE EXTENSION") {
		t.Fatalf("rendered restore script still manages maintenance extensions:\n%s", grepExtensionLines(string(rendered)))
	}
	env, dbname, err := pgConnEnv(dsn)
	if err != nil {
		t.Fatal(err)
	}
	psql, err := exec.LookPath("psql")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), psql,
		"--no-psqlrc", "--quiet", "--single-transaction", "--set=ON_ERROR_STOP=1",
		"--dbname", dbname, "--file", sqlPath)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("restoring a dump with maintenance extensions failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	var value string
	if err := roleConn.QueryRow(t.Context(), "SELECT value FROM public.restore_probe WHERE id = 1").Scan(&value); err != nil || value != "before" {
		t.Fatalf("restored probe value = %q error=%v, want before", value, err)
	}
	var extensionCount int
	if err := adminDB.QueryRow(t.Context(),
		"SELECT count(*) FROM pg_extension WHERE extname IN ('pg_repack', 'pgstattuple')").Scan(&extensionCount); err != nil {
		t.Fatal(err)
	}
	if extensionCount != 2 {
		t.Fatalf("extensions after restore = %d, want 2", extensionCount)
	}
}

func quotePGTestIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func grepExtensionLines(sql string) string {
	var lines []string
	for line := range strings.SplitSeq(sql, "\n") {
		if strings.Contains(line, "EXTENSION") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
