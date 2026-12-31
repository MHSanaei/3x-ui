package database

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestSnapshotRevisionsDirectWritesAndRollback(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			driver := sqlite.Open(filepath.Join(t.TempDir(), "revisions.db"))
			if dialect == "postgres" {
				dsn := os.Getenv("XUI_TEST_PG_DSN")
				if dsn == "" {
					dsn = os.Getenv("XUI_DB_DSN")
				}
				if dsn == "" {
					t.Skip("set XUI_TEST_PG_DSN for PostgreSQL")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			if err := db.AutoMigrate(&model.Inbound{}, &model.ClientRecord{}); err != nil {
				t.Fatal(err)
			}
			legacy := model.Inbound{Tag: "revision-legacy"}
			if err := db.Create(&legacy).Error; err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Where("id = ?", legacy.Id).Delete(&model.Inbound{}) })
			if err := db.Exec("UPDATE inbounds SET snapshot_revision = '' WHERE id = ?", legacy.Id).Error; err != nil {
				t.Fatal(err)
			}
			if err := migrateSnapshotRevisions(db); err != nil {
				t.Fatal(err)
			}
			var migrated model.Inbound
			if err := db.First(&migrated, legacy.Id).Error; err != nil {
				t.Fatal(err)
			}
			if len(migrated.SnapshotRevision) != 32 {
				t.Fatalf("legacy row was not versioned: %q", migrated.SnapshotRevision)
			}
			ib := model.Inbound{Tag: "revision-test", Settings: `{"clients":[]}`}
			if err := db.Create(&ib).Error; err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Where("id = ?", ib.Id).Delete(&model.Inbound{}) })
			read := func() string {
				var row model.Inbound
				if err := db.First(&row, ib.Id).Error; err != nil {
					t.Fatal(err)
				}
				return row.SnapshotRevision
			}
			original := read()
			if len(original) != 32 {
				t.Fatalf("missing durable token %q", original)
			}
			if err := db.Exec("UPDATE inbounds SET up = ?, down = ? WHERE id = ?", 10, 20, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			if got := read(); got != original {
				t.Fatal("usage invalidated structure")
			}
			if err := db.Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE id = ?", strings.Repeat("a", 64), ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			if got := read(); got != original {
				t.Fatal("node_delivered_fp metadata write invalidated structure")
			}
			if err := db.Exec("UPDATE inbounds SET up = up + 5, down = down + 7 WHERE tag = ? AND node_id IS NULL", ib.Tag).Error; err != nil {
				t.Fatal(err)
			}
			if got := read(); got != original {
				t.Fatal("tag-scoped usage invalidated structure")
			}
			if err := db.Exec("UPDATE inbounds SET settings = settings WHERE id = ?", ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			if got := read(); got != original {
				t.Fatal("no-op invalidated structure")
			}
			if dialect == "postgres" {
				if err := db.Exec("UPDATE inbounds SET snapshot_revision = 'forged-token' WHERE id = ?", ib.Id).Error; err != nil {
					t.Fatal(err)
				}
				if got := read(); got != original {
					t.Fatalf("token-only write overwrote revision: got %q want %q", got, original)
				}
			}
			sentinel := errors.New("rollback")
			err = db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("UPDATE inbounds SET settings = ? WHERE id = ?", `{"clients":[{"email":"new"}]}`, ib.Id).Error; err != nil {
					return err
				}
				return sentinel
			})
			if !errors.Is(err, sentinel) || read() != original {
				t.Fatalf("rollback changed structure: %v", err)
			}
			if err := db.Exec("UPDATE inbounds SET settings = ? WHERE id = ?", `{"clients":[{"email":"new"}]}`, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			changed := read()
			if changed == original {
				t.Fatal("direct SQL settings edit missed")
			}
			// Same-length edit must still invalidate.
			if err := db.Exec("UPDATE inbounds SET settings = ? WHERE id = ?", `{"clients":[{"email":"alt"}]}`, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			sameLen := read()
			if sameLen == changed {
				t.Fatal("same-length settings edit missed")
			}
			// Mixed counter + structural write must still invalidate.
			if err := db.Exec("UPDATE inbounds SET up = up + 1, remark = 'mixed' WHERE id = ?", ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			mixed := read()
			if mixed == sameLen {
				t.Fatal("mixed counter + structural edit missed")
			}
			// NULL <-> non-NULL transitions must invalidate.
			if err := db.Exec("UPDATE inbounds SET node_id = ? WHERE id = ?", 7, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			withNode := read()
			if withNode == mixed {
				t.Fatal("NULL -> non-NULL transition missed")
			}
			if err := db.Exec("UPDATE inbounds SET node_id = NULL WHERE id = ?", ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			changed = read()
			if changed == withNode {
				t.Fatal("non-NULL -> NULL transition missed")
			}
			if err := migrateSnapshotRevisions(db); err != nil {
				t.Fatal(err)
			}
			if read() != changed {
				t.Fatal("reinstall lost durable revision")
			}
			client := model.ClientRecord{Email: "snapshot-revision-test", UUID: "a"}
			if err := db.Create(&client).Error; err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Where("id = ?", client.Id).Delete(&model.ClientRecord{}) })
			var record model.ClientRecord
			if err := db.First(&record, client.Id).Error; err != nil {
				t.Fatal(err)
			}
			before := record.SnapshotRevision
			if err := db.Model(&record).UpdateColumn("updated_at", 999).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.First(&record, client.Id).Error; err != nil {
				t.Fatal(err)
			}
			if record.SnapshotRevision != before {
				t.Fatal("timestamp-only write invalidated structure")
			}
			if err := db.Exec("UPDATE clients SET enable = ? WHERE id = ?", false, client.Id).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.First(&record, client.Id).Error; err != nil {
				t.Fatal(err)
			}
			if record.SnapshotRevision == before {
				t.Fatal("automatic lifecycle write missed")
			}
		})
	}
}

func TestSnapshotRevisionInboundsTriggerScopedColumns(t *testing.T) {
	for _, dialect := range []string{DialectSQLite, DialectPostgres} {
		t.Run(dialect, func(t *testing.T) {
			db, _ := snapshotRevisionDDLDB(t, dialect)
			var inboundsDef, clientsDef string
			if dialect == DialectSQLite {
				if err := db.Raw("SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = 'snapshot_revision_inbounds_update'").Scan(&inboundsDef).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Raw("SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = 'snapshot_revision_clients_update'").Scan(&clientsDef).Error; err != nil {
					t.Fatal(err)
				}
			} else {
				if err := db.Raw("SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgname = 'snapshot_revision_inbounds' AND tgrelid = 'inbounds'::regclass").Scan(&inboundsDef).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Raw("SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgname = 'snapshot_revision_clients' AND tgrelid = 'clients'::regclass").Scan(&clientsDef).Error; err != nil {
					t.Fatal(err)
				}
			}
			idxOf := strings.Index(inboundsDef, "UPDATE OF ")
			idxOn := strings.Index(inboundsDef, " ON ")
			if idxOf < 0 || idxOn <= idxOf {
				t.Fatalf("expected scoped inbounds trigger, got: %s", inboundsDef)
			}
			if strings.Contains(clientsDef, "UPDATE OF ") {
				t.Fatalf("clients trigger must remain unscoped, got: %s", clientsDef)
			}
			colPart := inboundsDef[idxOf+len("UPDATE OF ") : idxOn]
			actualCols := make(map[string]bool)
			for _, raw := range strings.Split(colPart, ",") {
				col := strings.Trim(strings.TrimSpace(raw), `"`)
				if col != "" {
					actualCols[col] = true
				}
			}
			stmt := &gorm.Statement{DB: db}
			if err := stmt.Parse(&model.Inbound{}); err != nil {
				t.Fatal(err)
			}
			expectedCols := make(map[string]bool)
			for _, col := range stmt.Schema.DBNames {
				switch col {
				case "up", "down", "node_delivered_fp", "counter_epoch", "node_counter_up", "node_counter_down", "node_counter_epoch":
					continue
				}
				if col == "snapshot_revision" && dialect != DialectPostgres {
					continue
				}
				expectedCols[col] = true
			}
			if len(actualCols) != len(expectedCols) {
				t.Fatalf("scoped trigger columns mismatch: got %v want %v", actualCols, expectedCols)
			}
			for col := range expectedCols {
				if !actualCols[col] {
					t.Fatalf("missing expected trigger column %q in %q", col, colPart)
				}
			}
			if actualCols["up"] || actualCols["down"] || actualCols["node_delivered_fp"] {
				t.Fatalf("ignored metadata/counter columns must not appear in trigger OF list: %q", colPart)
			}
		})
	}
}
