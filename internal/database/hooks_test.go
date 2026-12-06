package database

import (
	"errors"
	"path/filepath"
	"testing"

	"gorm.io/gorm"
)

func TestInitHooksRunBeforePublishAndPropagateErrors(t *testing.T) {
	initHooksMu.Lock()
	saved := append([]func(*gorm.DB) error(nil), initHooks...)
	initHooksMu.Unlock()
	t.Cleanup(func() {
		initHooksMu.Lock()
		initHooks = saved
		initHooksMu.Unlock()
		_ = CloseDB()
	})

	var hookDB *gorm.DB
	var publishedDuringHook *gorm.DB
	RegisterInitHook(func(d *gorm.DB) error {
		hookDB = d
		publishedDuringHook = GetDB()
		return nil
	})

	dbPath := filepath.Join(t.TempDir(), "hooks.db")
	if err := InitDB(dbPath); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	if hookDB == nil {
		t.Fatal("init hook was not invoked during InitDB")
	}
	if publishedDuringHook == hookDB {
		t.Fatal("new DB was already published when init hook ran")
	}
	if got := GetDB(); got != hookDB {
		t.Fatal("published DB after InitDB does not match hook DB")
	}

	hookDB = nil
	if err := OpenInitializedDB(dbPath); err != nil {
		t.Fatalf("OpenInitializedDB: %v", err)
	}
	if hookDB == nil || publishedDuringHook == hookDB || GetDB() != hookDB {
		t.Fatal("OpenInitializedDB must run init hooks before publishing the replacement")
	}

	wantErr := errors.New("hook install failed")
	prevPublished := GetDB()
	RegisterInitHook(func(*gorm.DB) error { return wantErr })
	if err := InitDB(filepath.Join(t.TempDir(), "hooks-fail.db")); !errors.Is(err, wantErr) {
		t.Fatalf("InitDB err = %v, want %v", err, wantErr)
	}
	if GetDB() != prevPublished {
		t.Fatal("failed init hook still published replacement DB")
	}
}
