package database

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSQLiteLiteralAndQuoteSQLiteTextEscapeNulBytes(t *testing.T) {
	if got := quoteSQLiteText("plain'text"); got != "'plain''text'" {
		t.Fatalf("quoteSQLiteText(plain) = %q, want %q", got, "'plain''text'")
	}

	if got := quoteSQLiteText("a\x00b'c"); got != "CAST(X'6100622763' AS TEXT)" {
		t.Fatalf("quoteSQLiteText(with NUL) = %q, want %q", got, "CAST(X'6100622763' AS TEXT)")
	}

	if got := sqliteLiteral([]byte("valid-utf8\x00tail")); got != "X'76616c69642d75746638007461696c'" {
		t.Fatalf("sqliteLiteral([]byte with NUL) = %q, want %q", got, "X'76616c69642d75746638007461696c'")
	}
}

func TestDumpAndRestoreSQLiteHandlesNulBytesAndPreservesFollowingRows(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	dumpPath := filepath.Join(dir, "out.dump")
	dstPath := filepath.Join(dir, "rebuilt.db")

	src, err := gorm.Open(sqlite.Open(srcPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	sqlDB, err := src.DB()
	if err != nil {
		t.Fatalf("src.DB: %v", err)
	}
	ctx := context.Background()
	if _, err := sqlDB.ExecContext(ctx, `CREATE TABLE blobs (id INTEGER PRIMARY KEY, raw BLOB, note TEXT); CREATE TABLE tail_rows (k TEXT PRIMARY KEY, v TEXT);`); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	wantBlob := []byte("valid-utf8\x00after-nul")
	wantText := "prefix\x00suffix'quote"
	if _, err := sqlDB.ExecContext(ctx, `INSERT INTO blobs (id, raw, note) VALUES (1, ?, ?)`, wantBlob, wantText); err != nil {
		t.Fatalf("insert blob: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `INSERT INTO tail_rows (k, v) VALUES ('survives', 'yes')`); err != nil {
		t.Fatalf("insert tail row: %v", err)
	}
	sqlDB.Close()

	dumpBytes, err := DumpSQLiteToBytes(srcPath)
	if err != nil {
		t.Fatalf("DumpSQLiteToBytes: %v", err)
	}
	if bytes.IndexByte(dumpBytes, 0) >= 0 {
		t.Fatal("SQLite dump contains a raw NUL byte that would truncate sqlite3_exec on restore")
	}
	if err := os.WriteFile(dumpPath, dumpBytes, 0o600); err != nil {
		t.Fatalf("write dump: %v", err)
	}
	if err := RestoreSQLite(dumpPath, dstPath); err != nil {
		t.Fatalf("RestoreSQLite: %v", err)
	}

	dst, err := gorm.Open(sqlite.Open(dstPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open dst: %v", err)
	}
	defer closeGorm(dst)
	dstSQL, err := dst.DB()
	if err != nil {
		t.Fatalf("dst.DB: %v", err)
	}
	var gotBlob []byte
	var gotText string
	if err := dstSQL.QueryRowContext(ctx, `SELECT raw, note FROM blobs WHERE id = 1`).Scan(&gotBlob, &gotText); err != nil {
		t.Fatalf("read restored blob: %v", err)
	}
	if !bytes.Equal(gotBlob, wantBlob) {
		t.Fatalf("restored blob = %q, want %q", gotBlob, wantBlob)
	}
	if gotText != wantText {
		t.Fatalf("restored text = %q, want %q", gotText, wantText)
	}
	var tailVal string
	if err := dstSQL.QueryRowContext(ctx, `SELECT v FROM tail_rows WHERE k = 'survives'`).Scan(&tailVal); err != nil || tailVal != "yes" {
		t.Fatalf("row following NUL-bearing table was lost: val=%q err=%v", tailVal, err)
	}
}

func TestDumpAndRestoreSQLitePreservesStorageClassesAndValues(t *testing.T) {
	dir := t.TempDir()
	srcPath, dumpPath, dstPath := filepath.Join(dir, "src.db"), filepath.Join(dir, "out.dump"), filepath.Join(dir, "restored.db")
	src, err := sql.Open("sqlite3", srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.Exec("CREATE TABLE payload (id INTEGER PRIMARY KEY, b BLOB, raw, t TEXT)"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		blob []byte
		text any
	}{
		{[]byte("hello"), "quoted ' text"},
		{[]byte("こんにちは"), "prefix\x00tail"},
		{[]byte{}, ""},
		{[]byte("a\x00b"), "nul"},
		{[]byte{0xff, 0xfe}, "non-UTF8"},
		{nil, nil},
		{[]byte("after"), "tail row"},
	}
	for i, tc := range cases {
		var blob any
		if tc.blob != nil {
			blob = tc.blob
		}
		if _, err := src.Exec("INSERT INTO payload VALUES (?, ?, ?, ?)", i+1, blob, blob, tc.text); err != nil {
			t.Fatal(err)
		}
	}
	if err := DumpSQLite(srcPath, dumpPath); err != nil {
		t.Fatal(err)
	}
	if err := RestoreSQLite(dumpPath, dstPath); err != nil {
		t.Fatal(err)
	}
	dst, err := sql.Open("sqlite3", dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	for i, tc := range cases {
		var blobKind, rawKind, textKind, blobHex, rawHex, textHex string
		var blob, raw []byte
		var value sql.NullString
		err := dst.QueryRow("SELECT typeof(b), typeof(raw), typeof(t), hex(b), hex(raw), hex(t), b, raw, t FROM payload WHERE id=?", i+1).
			Scan(&blobKind, &rawKind, &textKind, &blobHex, &rawHex, &textHex, &blob, &raw, &value)
		if err != nil {
			t.Fatal(err)
		}
		wantBlobKind := "blob"
		if tc.blob == nil {
			wantBlobKind = "null"
		}
		wantHex := strings.ToUpper(hex.EncodeToString(tc.blob))
		if blobKind != wantBlobKind || rawKind != wantBlobKind || blobHex != wantHex || rawHex != wantHex || !bytes.Equal(blob, tc.blob) || !bytes.Equal(raw, tc.blob) {
			t.Errorf("row %d: BLOB/none affinity got %s/%s and %s/%s, want %s/%s", i+1, blobKind, blobHex, rawKind, rawHex, wantBlobKind, wantHex)
		}
		if tc.text == nil {
			if textKind != "null" || value.Valid {
				t.Errorf("row %d: expected NULL text, got %s %v", i+1, textKind, value)
			}
		} else if want, ok := tc.text.(string); !ok || textKind != "text" || !value.Valid || value.String != want || textHex != strings.ToUpper(hex.EncodeToString([]byte(want))) {
			t.Errorf("row %d: text storage or value changed: %s %q %s", i+1, textKind, value.String, textHex)
		}
	}
}

func TestRestoreSQLiteRejectsRawNulScriptWithoutPartialPublish(t *testing.T) {
	dir := t.TempDir()
	dumpPath, dstPath := filepath.Join(dir, "bad.dump"), filepath.Join(dir, "restored.db")
	script := "CREATE TABLE payload (v TEXT); INSERT INTO payload VALUES ('before');\x00INSERT INTO payload VALUES ('after');"
	if err := os.WriteFile(dumpPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreSQLite(dumpPath, dstPath); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("malformed dump should fail with NUL error, got %v", err)
	}
	if _, err := os.Stat(dstPath); !os.IsNotExist(err) {
		t.Fatalf("partially restored database published: %v", err)
	}
}

func TestSQLiteTableExistsDistinguishesMissingFromQueryError(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if exists, err := sqliteTableExists(t.Context(), db, "sqlite_sequence"); err != nil || exists {
		t.Fatalf("missing table = %v, err=%v", exists, err)
	}
	if _, err := db.Exec("CREATE TABLE payload (id INTEGER PRIMARY KEY AUTOINCREMENT)"); err != nil {
		t.Fatal(err)
	}
	if exists, err := sqliteTableExists(t.Context(), db, "sqlite_sequence"); err != nil || !exists {
		t.Fatalf("existing table = %v, err=%v", exists, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if exists, err := sqliteTableExists(t.Context(), db, "sqlite_sequence"); err == nil || exists {
		t.Fatalf("query error was hidden: exists=%v err=%v", exists, err)
	}
}

// TestSQLitePoolAppliesPragmasToEveryConnection checks that ConnectHook applies
// per-connection PRAGMAs and xui_ordered_text_digest to every pooled conn.
func TestSQLitePoolAppliesPragmasToEveryConnection(t *testing.T) {
	t.Setenv("XUI_DB_CACHE_MB", "16")
	t.Setenv("XUI_DB_MMAP_MB", "64")
	dbPath := filepath.Join(t.TempDir(), "pool-pragmas.db")
	if err := InitDB(dbPath); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })

	sqlDB, err := GetDB().DB()
	if err != nil {
		t.Fatalf("sqlDB: %v", err)
	}

	ctx := context.Background()
	conns := make([]*sql.Conn, 3)
	defer func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
	}()
	for i := range conns {
		c, err := sqlDB.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire conn %d: %v", i, err)
		}
		conns[i] = c
	}

	for i, c := range conns {
		var cacheSize int
		if err := c.QueryRowContext(ctx, "PRAGMA cache_size;").Scan(&cacheSize); err != nil {
			t.Fatalf("conn %d PRAGMA cache_size: %v", i, err)
		}
		if cacheSize != -16*1024 {
			t.Errorf("conn %d cache_size = %d, want %d", i, cacheSize, -16*1024)
		}

		var tempStore int
		if err := c.QueryRowContext(ctx, "PRAGMA temp_store;").Scan(&tempStore); err != nil {
			t.Fatalf("conn %d PRAGMA temp_store: %v", i, err)
		}
		if tempStore != 2 { // 2 == MEMORY
			t.Errorf("conn %d temp_store = %d, want 2 (MEMORY)", i, tempStore)
		}

		var busyTimeout int
		if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout;").Scan(&busyTimeout); err != nil {
			t.Fatalf("conn %d PRAGMA busy_timeout: %v", i, err)
		}
		if busyTimeout != 10000 {
			t.Errorf("conn %d busy_timeout = %d, want 10000", i, busyTimeout)
		}

		const wantDigest = "facdde7abf1eac5b301273ab2e282f79bab0100f058833a7b8bdf9f80741e149"
		var digest string
		if err := c.QueryRowContext(ctx, "SELECT xui_ordered_text_digest(val) FROM (SELECT 'a' AS val UNION ALL SELECT 'b')").Scan(&digest); err != nil {
			t.Fatalf("conn %d xui_ordered_text_digest: %v", i, err)
		}
		if digest != wantDigest {
			t.Errorf("conn %d xui_ordered_text_digest = %q, want %q", i, digest, wantDigest)
		}
	}
	t.Run("mmap size", func(t *testing.T) {
		probe, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "mmap-probe.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Close()
		var supported int64
		err = probe.QueryRowContext(ctx, "PRAGMA mmap_size=67108864;").Scan(&supported)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && supported == 0) {
			t.Skip("SQLite build or platform does not support memory-mapped I/O")
		}
		if err != nil {
			t.Fatalf("probe PRAGMA mmap_size: %v", err)
		}
		if supported != 64*1024*1024 {
			t.Skipf("SQLite build or platform limits mmap_size to %d bytes", supported)
		}
		for i, c := range conns {
			var size int64
			if err := c.QueryRowContext(ctx, "PRAGMA mmap_size;").Scan(&size); err != nil {
				t.Fatalf("conn %d PRAGMA mmap_size: %v", i, err)
			}
			if size != 64*1024*1024 {
				t.Errorf("conn %d mmap_size = %d, want 64 MiB", i, size)
			}
		}
	})
}
