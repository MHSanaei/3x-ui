package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPostgresClientsCompactionSQLiteIsNoOp(t *testing.T) {
	t.Setenv("XUI_DB_TYPE", "sqlite")
	t.Setenv("XUI_DB_DSN", "")
	result := RunPostgresClientsCompaction(t.Context())
	if result.Outcome != PostgresClientsCompactionSkipped || result.Reason != "postgres_required" {
		t.Fatalf("SQLite result = %+v, want skipped postgres_required", result)
	}
	if result.Duration < 0 || result.RelationBytesBefore != 0 || result.RelationBytesAfter != 0 {
		t.Fatalf("SQLite result touched maintenance fields: %+v", result)
	}
}

func TestPostgresClientsCompactionBloatThresholds(t *testing.T) {
	c := newPostgresClientsCompactor()
	tests := []struct {
		name       string
		relation   int64
		freeBytes  int64
		freePct    float64
		wantReason string
	}{
		{
			name:       "production measured case",
			relation:   int64(147_865_600),
			freeBytes:  int64(142_523_980),
			freePct:    96.39,
			wantReason: "",
		},
		{
			name:       "exact inclusive thresholds",
			relation:   int64(128 << 20),
			freeBytes:  int64(64 << 20),
			freePct:    70.0,
			wantReason: "",
		},
		{
			name:       "one byte below relation threshold",
			relation:   int64(128<<20) - 1,
			freeBytes:  int64(142 << 20),
			freePct:    96.39,
			wantReason: "relation_too_small",
		},
		{
			name:       "just below free percent",
			relation:   int64(200 << 20),
			freeBytes:  int64(140 << 20),
			freePct:    69.99,
			wantReason: "below_free_percent_threshold",
		},
		{
			name:       "one byte below free bytes",
			relation:   int64(128 << 20),
			freeBytes:  int64(64<<20) - 1,
			freePct:    99.0,
			wantReason: "below_free_bytes_threshold",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			approx := postgresClientsApprox{
				tableLen:          int64(50 << 20),
				approxFreeBytes:   tt.freeBytes,
				approxFreePercent: tt.freePct,
			}
			if got := c.bloatSkipReason(tt.relation, approx); got != tt.wantReason {
				t.Fatalf("bloatSkipReason(%d, %.2f%%, %d) = %q, want %q", tt.relation, tt.freePct, tt.freeBytes, got, tt.wantReason)
			}
		})
	}
}

func TestPostgresServerSafetyReason(t *testing.T) {
	tests := []struct {
		name   string
		server postgresClientsServerState
		want   string
	}{
		{name: "primary archive off", server: postgresClientsServerState{archiveMode: "off"}, want: ""},
		{name: "standby", server: postgresClientsServerState{inRecovery: true, archiveMode: "off"}, want: "server_in_recovery"},
		{name: "archive on", server: postgresClientsServerState{archiveMode: "on"}, want: "archive_mode_enabled"},
		{name: "archive always", server: postgresClientsServerState{archiveMode: "always"}, want: "archive_mode_enabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := postgresServerSafetyReason(tt.server); got != tt.want {
				t.Fatalf("postgresServerSafetyReason(%+v) = %q, want %q", tt.server, got, tt.want)
			}
		})
	}
}

func TestCheckPostgresFilesystemFree(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	firstResolved, err := filepath.EvalSymlinks(first)
	if err != nil {
		t.Fatal(err)
	}
	secondResolved, err := filepath.EvalSymlinks(second)
	if err != nil {
		t.Fatal(err)
	}
	statfsWith := func(free map[string]int64, failures map[string]error) func(string) (int64, error) {
		return func(path string) (int64, error) {
			if err := failures[path]; err != nil {
				return 0, err
			}
			value, ok := free[path]
			if !ok {
				return 0, errors.New("unexpected path")
			}
			return value, nil
		}
	}
	t.Run("enough on every path", func(t *testing.T) {
		free := map[string]int64{firstResolved: 5000, secondResolved: 3000}
		minFree, _, err := checkPostgresFilesystemFree([]string{first, second, first}, 2500, statfsWith(free, nil))
		if err != nil || minFree != 3000 {
			t.Fatalf("minFree=%d error=%v, want min 3000 and no error", minFree, err)
		}
	})
	t.Run("insufficient on one path", func(t *testing.T) {
		free := map[string]int64{firstResolved: 5000, secondResolved: 1000}
		minFree, path, err := checkPostgresFilesystemFree([]string{first, second}, 2500, statfsWith(free, nil))
		if !errors.Is(err, errPostgresDiskInsufficient) || path != secondResolved || minFree != 1000 {
			t.Fatalf("path=%q minFree=%d error=%v, want %q 1000 insufficient", path, minFree, err, secondResolved)
		}
	})
	t.Run("statfs failure is unverified", func(t *testing.T) {
		statErr := errors.New("io error")
		free := map[string]int64{firstResolved: 5000}
		_, _, err := checkPostgresFilesystemFree([]string{first}, 1, statfsWith(free, map[string]error{firstResolved: statErr}))
		if !errors.Is(err, errPostgresDiskUnverified) {
			t.Fatalf("error=%v, want unverified", err)
		}
	})
	t.Run("missing path is unverified", func(t *testing.T) {
		_, _, err := checkPostgresFilesystemFree([]string{filepath.Join(first, "missing")}, 1, statfsWith(nil, nil))
		if !errors.Is(err, errPostgresDiskUnverified) {
			t.Fatalf("error=%v, want unverified", err)
		}
	})
	t.Run("empty path list is unverified", func(t *testing.T) {
		_, _, err := checkPostgresFilesystemFree(nil, 1, statfsWith(nil, nil))
		if !errors.Is(err, errPostgresDiskUnverified) {
			t.Fatalf("error=%v, want unverified", err)
		}
	})
}

func TestVerifyPostgresDataDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte("18\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "base", "16385"), 0o700); err != nil {
		t.Fatal(err)
	}
	relation := "base/16385/16400"
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(relation)), []byte("relation"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyPostgresDataDirectory(dir, 18, relation); err != nil {
		t.Fatalf("valid data directory rejected: %v", err)
	}
	tests := []struct {
		name     string
		dataDir  string
		major    int
		relation string
	}{
		{name: "wrong server major", dataDir: dir, major: 17, relation: relation},
		{name: "missing relation", dataDir: dir, major: 18, relation: "base/16385/missing"},
		{name: "absolute relation path", dataDir: dir, major: 18, relation: filepath.Join(dir, "PG_VERSION")},
		{name: "relative data directory", dataDir: "relative/path", major: 18, relation: relation},
		{name: "missing directory", dataDir: filepath.Join(dir, "missing"), major: 18, relation: relation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := verifyPostgresDataDirectory(tt.dataDir, tt.major, tt.relation); !errors.Is(err, errPostgresDataDir) {
				t.Fatalf("error = %v, want errPostgresDataDir", err)
			}
		})
	}
}

func TestPostgresDSNIsLocal(t *testing.T) {
	tests := []struct {
		name    string
		dsn     string
		want    bool
		wantErr bool
	}{
		{name: "loopback IPv4", dsn: "postgres://panel:secret@127.0.0.1:5432/xui?sslmode=disable", want: true},
		{name: "localhost name", dsn: "postgresql://panel@localhost/xui", want: true},
		{name: "loopback IPv6", dsn: "postgres://panel@[::1]:5432/xui", want: true},
		{name: "unix socket host query", dsn: "postgres:///xui?host=/var/run/postgresql", want: true},
		{name: "remote IPv4", dsn: "postgres://panel@192.0.2.10:5432/xui", want: false},
		{name: "remote hostname", dsn: "postgres://panel@db.internal:5432/xui", want: false},
		{name: "remote query host", dsn: "postgres:///xui?host=db.internal", want: false},
		{name: "unsupported scheme", dsn: "mysql://panel@127.0.0.1/xui", wantErr: true},
		{name: "missing database", dsn: "postgres://panel@127.0.0.1:5432/", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := postgresDSNIsLocal(tt.dsn)
			if (err != nil) != tt.wantErr {
				t.Fatalf("postgresDSNIsLocal(%q) error = %v, wantErr %t", tt.dsn, err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Fatalf("postgresDSNIsLocal(%q) = %t, want %t", tt.dsn, got, tt.want)
			}
		})
	}
	if !localPostgresAddress("127.0.0.1/32") || !localPostgresAddress("::1/128") {
		t.Fatal("CIDR loopback server addresses must be accepted")
	}
	if localPostgresAddress("192.0.2.10/32") {
		t.Fatal("remote server address must be rejected")
	}
}

func TestParsePgRepackVersion(t *testing.T) {
	version, parts, err := parsePgRepackVersion("pg_repack 1.5.3\n")
	if err != nil || version != "1.5.3" || parts != [3]int{1, 5, 3} {
		t.Fatalf("version=%q parts=%v error=%v, want 1.5.3", version, parts, err)
	}
	if !versionLess(parts, [3]int{1, 5, 4}) || versionLess(parts, [3]int{1, 5, 3}) {
		t.Fatalf("versionLess(1.5.3) comparison is wrong")
	}
	for _, invalid := range []string{"", "pg_repack", "repack 1.5", "pg_repack x.y.z"} {
		if _, _, err := parsePgRepackVersion(invalid); err == nil {
			t.Fatalf("parsePgRepackVersion(%q) succeeded, want error", invalid)
		}
	}
	if got := pgRepackPathMajor("/usr/lib/postgresql/18/bin/pg_repack"); got != "18" {
		t.Fatalf("pgRepackPathMajor = %q, want 18", got)
	}
	if got := pgRepackPathMajor("/usr/pgsql-17/bin/pg_repack.exe"); got != "17" {
		t.Fatalf("pgRepackPathMajor pgsql = %q, want 17", got)
	}
	if got := pgRepackPathMajor("/usr/local/bin/pg_repack"); got != "" {
		t.Fatalf("unversioned pgRepackPathMajor = %q, want empty", got)
	}
}

func TestSanitizeCompactionCommandError(t *testing.T) {
	env := []string{"PATH=/usr/bin", "PGPASSWORD=super-secret-value"}
	output := "line one\nFATAL password super-secret-value failed\x00" + strings.Repeat("x", 400)
	got := sanitizeCompactionCommandError(errors.New("exit status 1"), output, env)
	if strings.Contains(got, "super-secret-value") {
		t.Fatalf("sanitized error leaked password: %q", got)
	}
	if strings.ContainsAny(got, "\n\x00") {
		t.Fatalf("sanitized error contains control characters: %q", got)
	}
	if len([]rune(got)) > 240 {
		t.Fatalf("sanitized error length = %d, want <= 240", len([]rune(got)))
	}
	if !strings.Contains(got, "[redacted]") {
		t.Fatalf("sanitized error = %q, want redaction marker", got)
	}
	fallback := sanitizeCompactionCommandError(errors.New("exit status 2 with super-secret-value"), "", env)
	if strings.Contains(fallback, "super-secret-value") {
		t.Fatalf("fallback error leaked password: %q", fallback)
	}
}

func TestRunPostgresClientsCompactionCommandInterruptsGracefully(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the interrupt cleanup fixture is a POSIX shell script")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "child.sh")
	cleaned := filepath.Join(dir, "cleaned")
	ready := filepath.Join(dir, "ready")
	body := "#!/bin/sh\n" +
		"trap 'printf cleaned > \"$1\"; exit 1' INT\n" +
		"printf ready > \"$2\"\n" +
		"while true; do sleep 1; done\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runPostgresClientsCompactionCommand(ctx, script, []string{cleaned, ready}, os.Environ())
		done <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("child did not start; err=%v", <-done)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled child returned nil error")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("child did not stop after cancellation")
	}
	if got, err := os.ReadFile(cleaned); err != nil || string(got) != "cleaned" {
		t.Fatalf("interrupt cleanup marker = %q, error=%v; child was not interrupted gracefully", got, err)
	}
}
