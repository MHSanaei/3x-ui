package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/op/go-logging"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func TestPostgresPendingRestoreRetriesBeforeServing(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL migration locks")
	}
	cleanup, err := testpg.IsolatePackage("pending_restore")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	logger.InitLogger(logging.ERROR)
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, filepath.Join(config.GetDBFolderPath(), "x-ui.db"))
	db := database.GetDB()
	lease, err := database.AcquireConfiguredMaintenance(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.WithPostgresWork(db, database.MarkPostgresRestorePending); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	wait, cancel := context.WithTimeout(t.Context(), database.MaintenanceWait)
	defer cancel()
	if shared, err := database.AcquireConfiguredMaintenance(wait, false); !errors.Is(err, database.ErrPostgresRestorePending) {
		if shared != nil {
			_ = shared.Close()
		}
		t.Fatalf("another installation acquired shared access before repair: %v", err)
	}

	reader := db.Begin()
	defer reader.Rollback()
	if err := reader.Exec("LOCK TABLE inbounds IN ROW EXCLUSIVE MODE").Error; err != nil {
		t.Fatal(err)
	}
	lease, err = database.AcquireConfiguredMaintenance(wait, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.WithPostgresWork(db, recoverPendingPostgresRestore); err == nil {
		t.Fatal("startup recovery succeeded while another session blocked migration")
	}
	if pending, err := database.PostgresRestorePending(db); err != nil || !pending {
		t.Fatalf("pending state after failure = %t, %v", pending, err)
	}

	if err := reader.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err := lease.InitDB(config.GetDBPath(), recoverPendingPostgresRestore); err != nil {
		t.Fatal(err)
	}
	if pending, err := database.PostgresRestorePending(database.GetDB()); err != nil || pending {
		t.Fatalf("pending state after successful recovery = %t, %v", pending, err)
	}
	if err := lease.SetExclusive(wait, false); err != nil {
		t.Fatalf("cannot resume runtime after repair: %v", err)
	}
}
