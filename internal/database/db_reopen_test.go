package database

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"gorm.io/gorm"
)

// A replaced pool that stays open keeps its database file open; Windows then
// cannot delete or replace that file.
func TestInitDBClosesThePoolItReplaces(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "x-ui.db")
	if err := InitDB(dbPath); err != nil {
		t.Fatalf("first InitDB: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	replaced, err := GetDB().DB()
	if err != nil {
		t.Fatalf("first pool: %v", err)
	}

	if err := InitDB(dbPath); err != nil {
		t.Fatalf("second InitDB: %v", err)
	}
	if err := replaced.Ping(); err == nil || err.Error() != "sql: database is closed" {
		t.Fatalf("replaced pool Ping() = %v, want sql: database is closed", err)
	}
}

func TestInitDBKeepsRestorePoolPrivate(t *testing.T) {
	initMigrateDB(t)
	previous := GetDB()
	dbPath := filepath.Join(t.TempDir(), "restored.db")
	finishErr := errors.New("restore migration failed")
	var replacement *gorm.DB
	err := InitDBBeforePublish(dbPath, func(db *gorm.DB) error {
		replacement = db
		if GetDB() != previous || db == previous {
			t.Fatal("the replacement pool was visible during restore migration")
		}
		if err := GetDB().Exec("SELECT 1").Error; !errors.Is(err, sql.ErrConnDone) &&
			(err == nil || err.Error() != "sql: database is closed") {
			t.Fatalf("request could still use the old pool: %v", err)
		}
		if err := db.Exec("SELECT 1").Error; err != nil {
			t.Fatalf("restore could not use the replacement pool: %v", err)
		}
		return finishErr
	})
	if !errors.Is(err, finishErr) || GetDB() != replacement {
		t.Fatalf("restore failure was not surfaced with a usable pool: %v", err)
	}
}
