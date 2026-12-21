package database

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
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
