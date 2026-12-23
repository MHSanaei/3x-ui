package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A PostgreSQL server that accepts the connection and then stops answering
// must not hang the database download and the scheduled backups forever.
func TestExportPostgresDBGivesUpOnAStalledServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake pg_dump is a POSIX shell script")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "pg_dump"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XUI_DB_DSN", "postgres://xui:secret@127.0.0.1:5432/xui?sslmode=disable")
	prev := pgDumpTimeout
	pgDumpTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pgDumpTimeout = prev })

	start := time.Now()
	_, err := (&ServerService{}).exportPostgresDB()
	if err == nil || !strings.Contains(err.Error(), "pg_dump did not finish within 300ms") {
		t.Fatalf("exportPostgresDB() error = %v, want the timeout", err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("exportPostgresDB() returned after %v", took)
	}
}

func TestExportPostgresDBMarksBackupActive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake pg_dump is a POSIX shell script")
	}
	bin := t.TempDir()
	ready := filepath.Join(bin, "ready")
	release := filepath.Join(bin, "release")
	script := "#!/bin/sh\nprintf ready > \"$XUI_TEST_PG_DUMP_READY\"\nwhile [ ! -f \"$XUI_TEST_PG_DUMP_RELEASE\" ]; do sleep 0.02; done\n"
	if err := os.WriteFile(filepath.Join(bin, "pg_dump"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XUI_DB_DSN", "postgres://xui:secret@127.0.0.1:5432/xui?sslmode=disable")
	t.Setenv("XUI_TEST_PG_DUMP_READY", ready)
	t.Setenv("XUI_TEST_PG_DUMP_RELEASE", release)
	done := make(chan error, 1)
	go func() {
		_, err := (&ServerService{}).exportPostgresDB()
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = os.WriteFile(release, nil, 0o600)
			t.Fatalf("fake pg_dump did not start: %v", <-done)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !postgresBackupActive() {
		_ = os.WriteFile(release, nil, 0o600)
		t.Fatalf("backup activity not marked while pg_dump runs: %v", <-done)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exportPostgresDB() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("exportPostgresDB() did not finish")
	}
	if postgresBackupActive() {
		t.Fatal("backup activity remained marked after pg_dump finished")
	}
}
