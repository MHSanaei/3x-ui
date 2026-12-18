package database

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func snapshotRevisionDDLDB(t testing.TB, dialect string) (*gorm.DB, func() *gorm.DB) {
	t.Helper()
	driver := sqlite.Open(filepath.Join(t.TempDir(), "ddl.db"))
	if dialect == DialectPostgres {
		dsn := os.Getenv("XUI_TEST_PG_DSN")
		if dsn == "" {
			dsn = os.Getenv("XUI_DB_DSN")
		}
		if dsn == "" {
			t.Skip("set XUI_TEST_PG_DSN for PostgreSQL DDL tests")
		}
		admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		pool, err := admin.DB()
		if err != nil {
			t.Fatal(err)
		}
		schema := fmt.Sprintf("revision_ddl_%d", time.Now().UnixNano())
		if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE").Error; _ = pool.Close() })
		driver = postgres.Open(dsn + " search_path=" + schema)
	}
	open := func() *gorm.DB {
		db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return db
	}
	db := open()
	if err := db.AutoMigrate(&model.Inbound{}, &model.ClientRecord{}); err != nil {
		t.Fatal(err)
	}
	if err := migrateSnapshotRevisions(db); err != nil {
		t.Fatal(err)
	}
	return db, open
}

func TestSnapshotRevisionPostgresTypeDDL(t *testing.T) {
	db, _ := snapshotRevisionDDLDB(t, DialectPostgres)
	// clients remains unscoped and supports live column type DDL directly.
	if err := db.Exec("ALTER TABLE clients ALTER COLUMN comment TYPE VARCHAR(1024)").Error; err != nil {
		t.Fatalf("clients revision trigger blocked direct DDL: %v", err)
	}
	// inbounds uses a column-scoped UPDATE OF trigger, so type DDL runs via
	// WithInboundSnapshotRevisionTriggerSuspended (and rolls back atomically on error).
	rollbackErr := errors.New("rollback inbounds ddl")
	if err := db.Transaction(func(tx *gorm.DB) error {
		return WithInboundSnapshotRevisionTriggerSuspended(tx, func() error {
			if err := tx.Exec("ALTER TABLE inbounds ALTER COLUMN remark TYPE VARCHAR(512)").Error; err != nil {
				return err
			}
			return rollbackErr
		})
	}); !errors.Is(err, rollbackErr) {
		t.Fatalf("expected rollback error, got %v", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return WithInboundSnapshotRevisionTriggerSuspended(tx, func() error {
			return tx.Exec("ALTER TABLE inbounds ALTER COLUMN remark TYPE VARCHAR(1024)").Error
		})
	}); err != nil {
		t.Fatalf("managed DDL for inbounds failed: %v", err)
	}
	ib := model.Inbound{Tag: "after-ddl"}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	var before, after string
	if err := db.Model(&model.Inbound{}).Select("snapshot_revision").Where("id = ?", ib.Id).Scan(&before).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE inbounds SET up = up + 5, down = down + 7 WHERE id = ?", ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Select("snapshot_revision").Where("id = ?", ib.Id).Scan(&after).Error; err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("counter-only update invalidated revision after DDL: %q -> %q", before, after)
	}
	if err := db.Exec("UPDATE inbounds SET remark = 'changed' WHERE id = ?", ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Select("snapshot_revision").Where("id = ?", ib.Id).Scan(&after).Error; err != nil {
		t.Fatal(err)
	}
	if before == after || len(after) != 32 {
		t.Fatalf("DDL lost revision invalidation: %q -> %q", before, after)
	}
}

func TestMembershipRevisionReopenAfterLegacyWrites(t *testing.T) {
	for _, dialect := range []string{DialectSQLite, DialectPostgres} {
		t.Run(dialect, func(t *testing.T) {
			db, reopen := snapshotRevisionDDLDB(t, dialect)
			require := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			closeDB := func(db *gorm.DB) {
				t.Helper()
				pool, err := db.DB()
				require(err)
				require(pool.Close())
			}
			require(db.AutoMigrate(&model.ClientInbound{}))
			require(migrateSnapshotRevisions(db))
			inbounds := []model.Inbound{{Tag: "legacy-first"}, {Tag: "legacy-second"}}
			client := model.ClientRecord{Email: "legacy-reopen@example.test"}
			require(db.Create(&inbounds).Error)
			require(db.Create(&client).Error)
			first, second := inbounds[0].Id, inbounds[1].Id
			token := func(db *gorm.DB, id int) string {
				t.Helper()
				var revision string
				require(db.Table(membershipRevisionTable).Select("revision").Where("inbound_id = ?", id).Scan(&revision).Error)
				if len(revision) != 32 {
					t.Fatalf("inbound %d membership revision = %q", id, revision)
				}
				return revision
			}
			before := token(db, first)
			closeDB(db)

			// Legacy writers use the link table directly on a database containing the new triggers.
			legacy := reopen()
			require(legacy.AutoMigrate(&model.Inbound{}, &model.ClientRecord{}, &model.ClientInbound{}))
			require(legacy.Create(&model.ClientInbound{ClientId: client.Id, InboundId: first}).Error)
			if token(legacy, first) == before {
				t.Fatal("legacy insert did not invalidate the membership revision")
			}

			// A legacy schema rebuild can leave token rows behind without their triggers.
			staleFirst, staleSecond := token(legacy, first), token(legacy, second)
			require(dropMembershipRevisionTriggers(legacy))
			require(legacy.Exec("UPDATE client_inbounds SET inbound_id = ?, flow_override = ? WHERE client_id = ?", second, "legacy-flow", client.Id).Error)
			if token(legacy, first) != staleFirst || token(legacy, second) != staleSecond {
				t.Fatal("legacy write should leave the unmaintained tokens stale")
			}
			closeDB(legacy)

			upgraded := reopen()
			require(dropSnapshotRevisionTriggers(upgraded))
			require(migrateSnapshotRevisions(upgraded))
			if token(upgraded, first) == staleFirst || token(upgraded, second) == staleSecond {
				t.Fatal("reopening reused revisions from before a legacy membership change")
			}
			var links []model.ClientInbound
			require(upgraded.Where("client_id = ?", client.Id).Find(&links).Error)
			if len(links) != 1 || links[0].InboundId != second || links[0].FlowOverride != "legacy-flow" {
				t.Fatalf("legacy membership was lost or duplicated: %+v", links)
			}
			firstReopened, secondReopened := token(upgraded, first), token(upgraded, second)
			require(upgraded.Exec("DELETE FROM client_inbounds WHERE client_id = ?", client.Id).Error)
			if token(upgraded, first) != firstReopened || token(upgraded, second) == secondReopened {
				t.Fatal("reinstalled triggers did not invalidate exactly the affected inbound")
			}
		})
	}
}

func TestSnapshotRevisionMigrationRecreationAndReopen(t *testing.T) {
	for _, dialect := range []string{DialectSQLite, DialectPostgres} {
		t.Run(dialect, func(t *testing.T) {
			db, reopen := snapshotRevisionDDLDB(t, dialect)
			if dialect == DialectSQLite {
				if err := db.Exec("PRAGMA recursive_triggers = ON").Error; err != nil {
					t.Fatal(err)
				}
			}
			ib := model.Inbound{Tag: "ddl-reopen"}
			if err := db.Create(&ib).Error; err != nil {
				t.Fatal(err)
			}
			read := func(conn *gorm.DB) string {
				var revision string
				if err := conn.Model(&model.Inbound{}).Select("snapshot_revision").Where("id = ?", ib.Id).Scan(&revision).Error; err != nil {
					t.Fatal(err)
				}
				return revision
			}
			original := read(db)
			for _, table := range []string{"inbounds", "clients"} {
				if err := db.Exec("ALTER TABLE " + table + " ADD COLUMN retired_snapshot_field TEXT").Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := dropSnapshotRevisionTriggers(db); err != nil {
				t.Fatal(err)
			}
			for _, table := range []string{"inbounds", "clients"} {
				name := "snapshot_revision_" + table
				sql := fmt.Sprintf(`CREATE TRIGGER %s_update AFTER UPDATE OF retired_snapshot_field ON %s WHEN NEW.retired_snapshot_field IS NOT OLD.retired_snapshot_field BEGIN UPDATE %s SET snapshot_revision = lower(hex(randomblob(16))) WHERE id = NEW.id; END`, name, table, table)
				if dialect == DialectPostgres {
					sql = fmt.Sprintf(`CREATE TRIGGER %s BEFORE UPDATE OF retired_snapshot_field ON %s FOR EACH ROW EXECUTE FUNCTION %s()`, name, table, name)
				}
				if err := db.Exec(sql).Error; err != nil {
					t.Fatal(err)
				}
			}
			migrate := func(tx *gorm.DB) error {
				if err := dropSnapshotRevisionTriggers(tx); err != nil {
					return err
				}
				for _, table := range []string{"inbounds", "clients"} {
					if err := tx.Exec("ALTER TABLE " + table + " DROP COLUMN retired_snapshot_field").Error; err != nil {
						return err
					}
				}
				return migrateSnapshotRevisions(tx)
			}
			rollback := fmt.Errorf("roll back DDL")
			if err := db.Transaction(func(tx *gorm.DB) error {
				if err := migrate(tx); err != nil {
					return err
				}
				return rollback
			}); !errors.Is(err, rollback) {
				t.Fatalf("DDL rollback: %v", err)
			}
			if !db.Migrator().HasColumn("inbounds", "retired_snapshot_field") || read(db) != original {
				t.Fatal("DDL rollback lost schema or revision")
			}
			if err := db.Transaction(migrate); err != nil {
				t.Fatalf("retired-column migration blocked: %v", err)
			}
			if db.Migrator().HasColumn("inbounds", "retired_snapshot_field") {
				t.Fatal("retired column survived migration")
			}
			if err := db.Exec("UPDATE inbounds SET remark = 'migrated' WHERE id = ?", ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			changed := read(db)
			if changed == original {
				t.Fatal("recreated trigger missed direct SQL")
			}
			pool, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			if err := pool.Close(); err != nil {
				t.Fatal(err)
			}
			db = reopen()
			if err := dropSnapshotRevisionTriggers(db); err != nil {
				t.Fatal(err)
			}
			if err := db.AutoMigrate(&model.Inbound{}, &model.ClientRecord{}); err != nil {
				t.Fatal(err)
			}
			if err := migrateSnapshotRevisions(db); err != nil {
				t.Fatal(err)
			}
			if read(db) != changed {
				t.Fatal("reopen/recreation changed durable revision")
			}
			if err := db.Exec("UPDATE inbounds SET up = up + 1, down = down + 1 WHERE id = ?", ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			if read(db) != changed {
				t.Fatal("counter-only update invalidated reopened catalog")
			}
			if err := db.Exec("UPDATE inbounds SET remark = 'after reopen' WHERE id = ?", ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			if read(db) == changed {
				t.Fatal("reopened trigger missed configuration change")
			}
		})
	}
}

func BenchmarkSnapshotRevisionSteadyState(b *testing.B) {
	for _, dialect := range []string{DialectSQLite, DialectPostgres} {
		b.Run(dialect, func(b *testing.B) {
			for _, mode := range []string{"scoped", "generic-baseline"} {
				b.Run(mode, func(b *testing.B) {
					db, _ := snapshotRevisionDDLDB(b, dialect)
					if mode == "generic-baseline" {
						var scopedDef string
						if dialect == DialectSQLite {
							if err := db.Raw("SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = 'snapshot_revision_inbounds_update'").Scan(&scopedDef).Error; err != nil {
								b.Fatal(err)
							}
						} else {
							if err := db.Raw("SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgname = 'snapshot_revision_inbounds' AND tgrelid = 'inbounds'::regclass").Scan(&scopedDef).Error; err != nil {
								b.Fatal(err)
							}
						}
						idxOf := strings.Index(scopedDef, "UPDATE OF ")
						idxOn := strings.Index(scopedDef, " ON ")
						if idxOf < 0 || idxOn <= idxOf {
							b.Fatalf("expected scoped inbounds trigger definition, got %q", scopedDef)
						}
						genericDef := scopedDef[:idxOf] + "UPDATE" + scopedDef[idxOn:]
						if genericDef == scopedDef {
							b.Fatal("generic baseline trigger matched scoped definition")
						}
						drop := "DROP TRIGGER snapshot_revision_inbounds_update"
						if dialect == DialectPostgres {
							drop = "DROP TRIGGER snapshot_revision_inbounds ON inbounds"
						}
						if err := db.Exec(drop).Error; err != nil {
							b.Fatal(err)
						}
						if err := db.Exec(genericDef).Error; err != nil {
							b.Fatal(err)
						}
					}
					inbounds := make([]model.Inbound, 1000)
					clients := make([]model.ClientRecord, 1000)
					for i := range inbounds {
						inbounds[i] = model.Inbound{Tag: fmt.Sprintf("bench-%d", i), Settings: `{"clients":[]}`}
						clients[i] = model.ClientRecord{Email: fmt.Sprintf("bench-%d", i)}
					}
					if err := db.CreateInBatches(inbounds, 100).Error; err != nil {
						b.Fatal(err)
					}
					if err := db.CreateInBatches(clients, 100).Error; err != nil {
						b.Fatal(err)
					}
					for _, kind := range []string{"counters", "timestamps", "noop"} {
						b.Run(kind, func(b *testing.B) {
							statement := "UPDATE inbounds SET up = up + 1, down = down + 1"
							if kind == "timestamps" {
								statement = "UPDATE clients SET updated_at = updated_at + 1"
							}
							if kind == "noop" {
								statement = "UPDATE inbounds SET settings = settings"
							}
							b.ReportAllocs()
							b.ResetTimer()
							for range b.N {
								if err := db.Exec(statement).Error; err != nil {
									b.Fatal(err)
								}
							}
							b.ReportMetric(1000, "rows/op")
						})
					}
				})
			}
		})
	}
}
