package service

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The script is what pg_restore --data-only prints: tab-separated rows, \N for
// NULL, and backslash escapes inside values such as a pretty-printed settings JSON.
func TestPgCopyRowsReadsARestoreScript(t *testing.T) {
	script := strings.Join([]string{
		`--`,
		`-- Data for Name: inbounds; Type: TABLE DATA; Schema: public; Owner: -`,
		`--`,
		``,
		`COPY public.inbounds (id, remark, enable, listen, port, protocol, settings, node_id) FROM stdin;`,
		"3\toffice\\ttunnel\tt\t\t443\ttunnel\t{\\n  \"path\": \"C:\\\\\\\\x\"\\n}\t\\N",
		"4\t\tf\t0.0.0.0\t8443\tvless\t{}\t12",
		`\.`,
		``,
		`COPY "import_host_1".settings (id, key, value) FROM stdin;`,
		"1\twebPort\t443",
		"2\twebListen\t",
		`\.`,
		``,
	}, "\n")

	tables, err := pgCopyRows(strings.NewReader(script))
	if err != nil {
		t.Fatalf("pgCopyRows: %v", err)
	}
	if got := len(tables["inbounds"]); got != 2 {
		t.Fatalf("inbounds rows = %d, want 2", got)
	}
	first := tables["inbounds"][0]
	if first["remark"] != "office\ttunnel" {
		t.Errorf("remark = %q, want the escaped tab restored", first["remark"])
	}
	if want := "{\n  \"path\": \"C:\\\\x\"\n}"; first["settings"] != want {
		t.Errorf("settings = %q, want %q", first["settings"], want)
	}
	if _, present := first["node_id"]; present {
		t.Errorf("node_id = %q, want a NULL column left out", first["node_id"])
	}
	if listen, present := first["listen"]; !present || listen != "" {
		t.Errorf("listen = %q (present=%t), want an empty string, which is not NULL", listen, present)
	}
	if got := tables["inbounds"][1]["node_id"]; got != "12" {
		t.Errorf("second row node_id = %q, want 12", got)
	}
	if got := tables["settings"][0]["value"]; got != "443" {
		t.Errorf("schema-qualified, quoted table: webPort = %q, want 443", got)
	}

	if _, err := pgCopyRows(strings.NewReader("COPY public.settings (id, key, value) FROM stdin;\n1\twebPort\n\\.\n")); err == nil ||
		err.Error() != "table settings: a row has 2 fields for 3 columns" {
		t.Errorf("short row error = %v, want the field-count mismatch", err)
	}
}

// pgThrowawayDatabase creates a database of its own on the test server and returns
// a URL DSN for it: pg_dump and pg_restore act on whole databases.
func pgThrowawayDatabase(t *testing.T, adminDSN, name string) string {
	t.Helper()
	parsed, err := url.Parse(adminDSN)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Skip("XUI_TEST_PG_DSN must be a postgres:// URL for the pg_dump restore test")
	}
	admin, err := gorm.Open(postgres.Open(adminDSN), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := admin.DB()
	if err != nil {
		t.Fatal(err)
	}
	dbname := fmt.Sprintf("%s_%d", name, time.Now().UnixNano())
	if err := admin.Exec("CREATE DATABASE " + dbname).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = database.CloseDB()
		if err := admin.Exec("DROP DATABASE " + dbname + " WITH (FORCE)").Error; err != nil {
			t.Error(err)
		}
		_ = pool.Close()
	})
	parsed.Path = "/" + dbname
	return parsed.String()
}

func openPgPanelDatabase(t *testing.T, dsn string) {
	t.Helper()
	_ = database.CloseDB()
	t.Setenv("XUI_DB_TYPE", "postgres")
	t.Setenv("XUI_DB_DSN", dsn)
	if err := database.InitDB(""); err != nil {
		t.Fatal(err)
	}
}

// A pg_dump archive cannot be opened like a SQLite file; the refusal must still
// come before Xray is stopped and the destination database is replaced.
func TestRestorePostgresDumpRefusesInboundOnThePanelListener(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if adminDSN == "" {
		t.Skip("set XUI_TEST_PG_DSN to run real PostgreSQL restores")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	for _, tool := range []string{"pg_dump", "pg_restore"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	sourceDSN := pgThrowawayDatabase(t, adminDSN, "xui_restore_source")
	openPgPanelDatabase(t, sourceDSN)
	seedPanelSettings(t, map[string]string{"webPort": "2053", "remarkTemplate": "line one\n\tline two \\ end"})
	if err := database.GetDB().Create(&model.User{Username: "source-user", Password: "test-password"}).Error; err != nil {
		t.Fatal(err)
	}
	tunnel := backupTunnel(true)
	if err := database.GetDB().Create(tunnel).Error; err != nil {
		t.Fatal(err)
	}
	refusal := fmt.Sprintf("Restore refused: inbound 'office tunnel' (#%d) in this backup cannot start, "+
		"port 443 (tcp) already used by this panel's own web listener on *. "+
		"Change the inbound's port or the panel's port, then restore again.", tunnel.Id)
	dump, err := (&ServerService{}).exportPostgresDB()
	if err != nil {
		t.Fatalf("exportPostgresDB: %v", err)
	}

	destination := func(t *testing.T) {
		t.Helper()
		openPgPanelDatabase(t, pgThrowawayDatabase(t, adminDSN, "xui_restore_destination"))
		sqliteImportTestCore(t)
		seedPanelSettings(t, map[string]string{"webPort": "443"})
		if err := database.GetDB().Create(&model.User{Username: "destination-user", Password: "test-password"}).Error; err != nil {
			t.Fatal(err)
		}
		seedInboundConflict(t, "destination-inbound", "", 62002, model.VLESS, rawTCPStream, vlessNoUsers)
	}
	upload := func(t *testing.T) *os.File {
		t.Helper()
		path := filepath.Join(t.TempDir(), "backup.dump")
		if err := os.WriteFile(path, dump, 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		return file
	}

	t.Run("kept panel port collides: refused before the restore", func(t *testing.T) {
		destination(t)
		err := (&ServerService{}).ImportDB(upload(t), true)
		if err == nil || err.Error() != refusal {
			t.Fatalf("ImportDB error = %v, want %q", err, refusal)
		}
		if n := inboundTagCount(t, "destination-inbound"); n != 1 {
			t.Fatalf("destination inbound rows = %d, want 1: the database was restored over", n)
		}
		if n := inboundTagCount(t, "tunnel-443"); n != 0 {
			t.Fatalf("backup inbound rows = %d, want 0: the refused dump was restored", n)
		}
	})

	t.Run("panel port comes from the dump: restored", func(t *testing.T) {
		destination(t)
		if err := (&ServerService{}).ImportDB(upload(t), false); err != nil {
			t.Fatalf("ImportDB without kept settings: %v", err)
		}
		if n := inboundTagCount(t, "tunnel-443"); n != 1 {
			t.Fatalf("backup inbound rows = %d, want 1", n)
		}
		template, err := (&SettingService{}).getString("remarkTemplate")
		if err != nil || template != "line one\n\tline two \\ end" {
			t.Fatalf("remarkTemplate = %q, error=%v: the dump did not restore intact", template, err)
		}
	})
}

// The SQLite-into-PostgreSQL path reads the same staged file the SQLite restore does.
func TestImportSQLiteIntoPostgresRefusesInboundOnThePanelListener(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to run real SQLite-to-PostgreSQL imports")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	t.Setenv("XUI_DB_TYPE", "sqlite")
	t.Setenv("XUI_DB_DSN", "")
	backup := restoreBackupBytes(t, map[string]string{"webPort": "2053"}, backupTunnel(true))

	sqliteImportPostgresDestination(t, dsn)
	sqliteImportTestCore(t)
	seedPanelSettings(t, map[string]string{"webPort": "443"})
	seedInboundConflict(t, "destination-inbound", "", 62002, model.VLESS, rawTCPStream, vlessNoUsers)

	err := (&ServerService{}).ImportDB(openUpload(t, backup), true)
	const refusal = "Restore refused: inbound 'office tunnel' (#1) in this backup cannot start, " +
		"port 443 (tcp) already used by this panel's own web listener on *. " +
		"Change the inbound's port or the panel's port, then restore again."
	if err == nil || err.Error() != refusal {
		t.Fatalf("ImportDB error = %v, want %q", err, refusal)
	}
	if n := inboundTagCount(t, "destination-inbound"); n != 1 {
		t.Fatalf("destination inbound rows = %d, want 1: the database was imported over", n)
	}
	if n := inboundTagCount(t, "tunnel-443"); n != 0 {
		t.Fatalf("backup inbound rows = %d, want 0: the refused backup was imported", n)
	}
}
