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
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// changeConfigTimes saves n changes and returns the mark a master has seen after them.
func changeConfigTimes(t *testing.T, n int) model.ConfigMark {
	t.Helper()
	db := database.GetDB()
	for i := range n {
		if err := db.Exec("INSERT INTO clients (email, sub_id, enable) VALUES (?, ?, ?)", "seq-"+string(rune('a'+i)), "s", true).Error; err != nil {
			t.Fatal(err)
		}
	}
	seen, err := database.ConfigMark(db)
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

// Unless the managing panel recognises the import, it reads older data as the node's own edits and deletes
// newer inbounds. The backup here brings a higher count than the one that was seen.
func TestImportIsSeenByTheManagingPanel(t *testing.T) {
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
			after, err := database.ConfigMark(database.GetDB())
			if err != nil {
				t.Fatal(err)
			}
			if !after.WentBackSince(seen) || after.Sequence <= seen.Sequence {
				t.Fatalf("the restored panel reports %+v after %+v, want a higher count that is known to be another's", after, seen)
			}
		})
	}
}
