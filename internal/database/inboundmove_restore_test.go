package database

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func TestInboundMoveRestoreRequiresCompletedHistory(t *testing.T) {
	open := func(name string) (*gorm.DB, string) {
		path := filepath.Join(t.TempDir(), name)
		db, err := gorm.Open(sqlite.Open(path))
		if err != nil {
			t.Fatal(err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		if err := db.AutoMigrate(&model.InboundMoveJob{}, &model.InboundMoveParticipant{}); err != nil {
			t.Fatal(err)
		}
		return db, path
	}
	current, _ := open("current.db")
	backup, path := open("backup.db")
	operation := uuid.NewString()
	row := model.InboundMoveParticipant{
		OperationID: operation, Role: "source", CoordinatorGUID: uuid.NewString(), InboundID: 14, LocalInboundID: 8,
		Resource: "tag:source", KeepDisabled: true, Epoch: 42,
	}
	if err := current.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	job := model.InboundMoveJob{Epoch: 51, OperationID: uuid.NewString(), InboundID: 24, KeepDisabled: true, Phase: "completed"}
	if err := current.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	history, err := ReadInboundMoveRestoreHistory(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := history.CheckSQLite(path); !errors.Is(err, ErrInboundMoveRestoreHistory) {
		t.Fatalf("backup before the move was accepted: %v", err)
	}
	if err := backup.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	if err := history.CheckSQLite(path); !errors.Is(err, ErrInboundMoveRestoreHistory) {
		t.Fatalf("missing source release was accepted: %v", err)
	}
	if err := backup.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := history.CheckSQLite(path); err != nil {
		t.Fatalf("backup with completed history rejected: %v", err)
	}
	cancelled := model.InboundMoveJob{Epoch: 52, OperationID: uuid.NewString(), InboundID: 25, KeepDisabled: true, Phase: "cancelled"}
	unstaged := model.InboundMoveParticipant{OperationID: uuid.NewString(), Role: "destination", CoordinatorGUID: uuid.NewString(), InboundID: 26, Epoch: 53, Resource: "tag:unstaged", KeepDisabled: true}
	for _, record := range []any{&cancelled, &unstaged} {
		if err := current.Create(record).Error; err != nil {
			t.Fatal(err)
		}
	}
	history, err = ReadInboundMoveRestoreHistory(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := history.CheckSQLite(path); !errors.Is(err, ErrInboundMoveRestoreHistory) {
		t.Fatalf("missing cancelled history accepted: %v", err)
	}
	if err := backup.Create(&cancelled).Error; err != nil {
		t.Fatal(err)
	}
	if err := history.CheckSQLite(path); !errors.Is(err, ErrInboundMoveRestoreHistory) {
		t.Fatalf("missing unstaged abort receipt accepted: %v", err)
	}
	if err := backup.Create(&unstaged).Error; err != nil {
		t.Fatal(err)
	}
	if err := history.CheckSQLite(path); err != nil {
		t.Fatalf("backup with cancelled history rejected: %v", err)
	}
	if err := current.Model(&row).Update("active_resource", row.Resource).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := ReadInboundMoveRestoreHistory(current); !errors.Is(err, ErrInboundMoveRestoreHistory) {
		t.Fatalf("restore was authorized during an active participant reservation: %v", err)
	}
}

func TestInboundMoveRestorePostgresRollsBackMissingHistory(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to run restore history SQL in PostgreSQL")
	}
	t.Setenv("XUI_DB_TYPE", "postgres")
	t.Setenv("XUI_DB_DSN", dsn)
	cleanup, err := testpg.IsolatePackage("move_restore")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	db, err := gorm.Open(postgres.Open(os.Getenv("XUI_DB_DSN")))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.AutoMigrate(&model.InboundMoveJob{}, &model.InboundMoveParticipant{}); err != nil {
		t.Fatal(err)
	}
	job := model.InboundMoveJob{Epoch: 5, OperationID: uuid.NewString(), InboundID: 2, KeepDisabled: true, Phase: "completed"}
	if err := db.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	history, err := ReadInboundMoveRestoreHistory(db)
	if err != nil {
		t.Fatal(err)
	}
	clear, verify, err := history.PostgresCommands()
	if err != nil {
		t.Fatal(err)
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(clear).Error; err != nil {
			return err
		}
		return tx.Exec(verify).Error
	})
	if err == nil || !strings.Contains(err.Error(), "backup is missing completed inbound move history") {
		t.Fatalf("old restore was not rejected by its verification clause: %v", err)
	}
	if err := db.Take(&job, job.Epoch).Error; err != nil {
		t.Fatalf("failed verification did not roll back the restore: %v", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(clear).Error; err != nil {
			return err
		}
		if err := tx.Create(&job).Error; err != nil {
			return err
		}
		return tx.Exec(verify).Error
	}); err != nil {
		t.Fatalf("compatible restore failed: %v", err)
	}
}
