package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

// changeConfigTimes saves n changes and returns the count a master has seen after them.
func changeConfigTimes(t *testing.T, n int) int64 {
	t.Helper()
	db := database.GetDB()
	for i := range n {
		if err := db.Exec("INSERT INTO clients (email, sub_id, enable) VALUES (?, ?, ?)", "seq-"+string(rune('a'+i)), "s", true).Error; err != nil {
			t.Fatal(err)
		}
	}
	seen, err := database.ConfigSequence(db)
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

// The managing panel recognises a restored node by its count going back. Data that brings no count with
// it, or a higher one from another panel, was read as the node's own edits: newer inbounds were deleted.
func TestImportTakesTheConfigSequenceBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	backup := func(t *testing.T) []byte {
		t.Helper()
		t.Setenv("XUI_DB_TYPE", "sqlite")
		t.Setenv("XUI_DB_DSN", "")
		t.Setenv("XUI_DB_FOLDER", t.TempDir())
		dbtest.InitDB(t, config.GetDBPath())
		seedPanelSettings(t, sqliteImportHostValues("source"))
		changeConfigTimes(t, 9)
		if err := database.CloseDB(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(config.GetDBPath())
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for name, open := range map[string]func(t *testing.T){
		"sqlite": func(t *testing.T) {
			t.Setenv("XUI_DB_FOLDER", t.TempDir())
			dbtest.InitDB(t, config.GetDBPath())
		},
		"postgres": func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
			if dsn == "" {
				t.Skip("set XUI_TEST_PG_DSN to run real SQLite-to-PostgreSQL imports")
			}
			sqliteImportPostgresDestination(t, dsn)
		},
	} {
		t.Run(name, func(t *testing.T) {
			data := backup(t)
			open(t)
			sqliteImportTestCore(t)
			seedPanelSettings(t, sqliteImportHostValues("destination"))
			seen := changeConfigTimes(t, 5)

			path := filepath.Join(t.TempDir(), "backup.db")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			upload, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer upload.Close()
			if err := (&ServerService{}).ImportDB(upload, false); err != nil {
				t.Fatalf("ImportDB: %v", err)
			}
			after, err := database.ConfigSequence(database.GetDB())
			if err != nil {
				t.Fatal(err)
			}
			if after >= seen {
				t.Fatalf("the restored panel reports %d after %d, want a lower count", after, seen)
			}
		})
	}
}
