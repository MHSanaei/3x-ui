package main

import (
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
	if err := database.MarkPostgresRestorePending(); err != nil {
		t.Fatal(err)
	}

	reader := database.GetDB().Begin()
	defer reader.Rollback()
	if err := reader.Exec("LOCK TABLE inbounds IN ROW EXCLUSIVE MODE").Error; err != nil {
		t.Fatal(err)
	}
	if err := recoverPendingPostgresRestore(); err == nil {
		t.Fatal("startup recovery succeeded while another session blocked migration")
	}
	if pending, err := database.PostgresRestorePending(); err != nil || !pending {
		t.Fatalf("pending state after failure = %t, %v", pending, err)
	}

	if err := reader.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err := recoverPendingPostgresRestore(); err != nil {
		t.Fatal(err)
	}
	if pending, err := database.PostgresRestorePending(); err != nil || pending {
		t.Fatalf("pending state after successful recovery = %t, %v", pending, err)
	}
}
