package database

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMigrateData_CompositeKeyTableLargerThanBatch(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to a reachable Postgres to run this test")
	}

	// Seed a pre-outbox SQLite source with >500 client_inbounds rows.
	srcPath := t.TempDir() + "/x-ui.db"
	src, err := gorm.Open(sqlite.Open(srcPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, m := range migrationModels() {
		if _, pending := m.(*model.NodePendingClientDelete); pending {
			continue
		}
		if err := src.AutoMigrate(m); err != nil {
			t.Fatalf("automigrate %T: %v", m, err)
		}
	}
	const n = 600 // > batchSize (500) so the between-batches path is exercised
	links := make([]model.ClientInbound, 0, n)
	for i := 1; i <= n; i++ {
		links = append(links, model.ClientInbound{ClientId: i, InboundId: 1})
	}
	if err := src.CreateInBatches(links, 200).Error; err != nil {
		t.Fatalf("seed client_inbounds: %v", err)
	}
	if sqlDB, err := src.DB(); err == nil {
		sqlDB.Close() // flush before MigrateData reopens the file
	}

	// Make the test re-runnable: drop any tables from a previous run.
	dst, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := dst.Migrator().DropTable(migrationModels()...); err != nil {
		t.Fatalf("drop tables: %v", err)
	}

	if err := MigrateData(srcPath, dsn); err != nil {
		t.Fatalf("MigrateData: %v", err) // fails here before the fix
	}

	var got int64
	if err := dst.Model(&model.ClientInbound{}).Count(&got).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if got != n {
		t.Fatalf("client_inbounds rows = %d, want %d", got, n)
	}
	if err := dst.Model(&model.NodePendingClientDelete{}).Count(&got).Error; err != nil || got != 0 {
		t.Fatalf("migrated pending delete rows = %d, want 0 (%v)", got, err)
	}
}

func TestMigrateData_PreservesFalseDefaultedColumns(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to a reachable Postgres to run this test")
	}

	srcPath := t.TempDir() + "/x-ui.db"
	src, err := gorm.Open(sqlite.Open(srcPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, m := range migrationModels() {
		if err := src.AutoMigrate(m); err != nil {
			t.Fatalf("automigrate %T: %v", m, err)
		}
	}

	if err := src.Create([]*model.ClientRecord{
		{Email: "on@example.com"},
		{Email: "off@example.com"},
	}).Error; err != nil {
		t.Fatalf("seed clients: %v", err)
	}
	if err := src.Model(&model.ClientRecord{}).Where("email = ?", "off@example.com").
		Update("enable", false).Error; err != nil {
		t.Fatalf("disable client: %v", err)
	}
	if err := src.Create(&model.Node{Name: "n-off", Address: "1.2.3.4", Port: 1, ApiToken: "tok"}).Error; err != nil {
		t.Fatalf("seed node: %v", err)
	}
	if err := src.Model(&model.Node{}).Where("name = ?", "n-off").
		Update("enable", false).Error; err != nil {
		t.Fatalf("disable node: %v", err)
	}
	if sqlDB, err := src.DB(); err == nil {
		sqlDB.Close()
	}

	dst, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := dst.Migrator().DropTable(migrationModels()...); err != nil {
		t.Fatalf("drop tables: %v", err)
	}

	if err := MigrateData(srcPath, dsn); err != nil {
		t.Fatalf("MigrateData: %v", err)
	}

	var off model.ClientRecord
	if err := dst.Where("email = ?", "off@example.com").First(&off).Error; err != nil {
		t.Fatalf("load disabled client: %v", err)
	}
	if off.Enable {
		t.Fatalf("disabled client re-enabled after migration (enable=%v)", off.Enable)
	}

	var on model.ClientRecord
	if err := dst.Where("email = ?", "on@example.com").First(&on).Error; err != nil {
		t.Fatalf("load enabled client: %v", err)
	}
	if !on.Enable {
		t.Fatalf("enabled client wrongly disabled after migration")
	}

	var node model.Node
	if err := dst.Where("name = ?", "n-off").First(&node).Error; err != nil {
		t.Fatalf("load node: %v", err)
	}
	if node.Enable {
		t.Fatalf("disabled node re-enabled after migration")
	}
}

func TestMigrateData_FailedCopyLeavesDestinationUntouched(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to a reachable Postgres to run this test")
	}

	seedSource := func(username string) string {
		t.Helper()
		srcPath := t.TempDir() + "/x-ui.db"
		src, err := gorm.Open(sqlite.Open(srcPath), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		for _, m := range migrationModels() {
			if err := src.AutoMigrate(m); err != nil {
				t.Fatalf("automigrate %T: %v", m, err)
			}
		}
		if err := src.Create(&model.User{Username: username, Password: "pw"}).Error; err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if sqlDB, err := src.DB(); err == nil {
			sqlDB.Close()
		}
		return srcPath
	}

	dst, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := dst.Migrator().DropTable(migrationModels()...); err != nil {
		t.Fatalf("drop tables: %v", err)
	}

	if err := MigrateData(seedSource("keep-me"), dsn); err != nil {
		t.Fatalf("seed destination via MigrateData: %v", err)
	}

	brokenSrc := seedSource("evil")
	breaker, err := gorm.Open(sqlite.Open(brokenSrc), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("reopen broken source: %v", err)
	}
	if err := breaker.Exec("DROP TABLE outbound_subscriptions").Error; err != nil {
		t.Fatalf("drop table from broken source: %v", err)
	}
	if sqlDB, err := breaker.DB(); err == nil {
		sqlDB.Close()
	}

	if err := MigrateData(brokenSrc, dsn); err == nil {
		t.Fatal("MigrateData succeeded on a source missing outbound_subscriptions, want error")
	}

	var keepMe, evil int64
	if err := dst.Model(&model.User{}).Where("username = ?", "keep-me").Count(&keepMe).Error; err != nil {
		t.Fatalf("count keep-me: %v", err)
	}
	if err := dst.Model(&model.User{}).Where("username = ?", "evil").Count(&evil).Error; err != nil {
		t.Fatalf("count evil: %v", err)
	}
	if keepMe != 1 {
		t.Fatalf("previous destination data lost after failed migration: keep-me count = %d, want 1", keepMe)
	}
	if evil != 0 {
		t.Fatalf("failed migration leaked partial rows: evil count = %d, want 0", evil)
	}
}

func TestCopyPendingClientDeletesAcceptsLegacySourceAndPreservesNewRows(t *testing.T) {
	openDB := func(path string) *gorm.DB {
		t.Helper()
		db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return db
	}
	src := openDB(t.TempDir() + "/source.db")
	dst := openDB(t.TempDir() + "/destination.db")
	pending := &model.NodePendingClientDelete{NodeId: 1, Email: "pending@example.test", ClientId: 3, Generation: "queue-generation", LastAttemptAt: 17}
	if err := dst.AutoMigrate(pending); err != nil {
		t.Fatal(err)
	}
	if n, err := copyTable(src, dst, pending); err != nil || n != 0 {
		t.Fatalf("copy from source without delete queue: %d rows, %v", n, err)
	}
	if err := src.AutoMigrate(pending); err != nil {
		t.Fatal(err)
	}
	if err := src.Create(pending).Error; err != nil {
		t.Fatal(err)
	}
	if n, err := copyTable(src, dst, pending); err != nil || n != 1 {
		t.Fatalf("copy persisted delete queue: %d rows, %v", n, err)
	}
	var got model.NodePendingClientDelete
	if err := dst.Take(&got).Error; err != nil || got != *pending {
		t.Fatalf("copied delete intent = %+v, want %+v (%v)", got, pending, err)
	}
}

func TestResyncPostgresSequences_NeverRewindsAndPreservesEmptyStart(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		dsn = os.Getenv("XUI_DB_DSN")
	}
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to a reachable Postgres to run this test")
	}

	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres admin: %v", err)
	}
	adminSQL, err := admin.DB()
	if err != nil {
		t.Fatalf("postgres admin pool: %v", err)
	}
	schema := fmt.Sprintf("seq_resync_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_ = admin.Exec("DROP SCHEMA " + schema + " CASCADE").Error
		_ = adminSQL.Close()
	})

	pg, err := gorm.Open(postgres.Open(dsn+" search_path="+schema), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres schema: %v", err)
	}
	pgSQL, err := pg.DB()
	if err != nil {
		t.Fatalf("postgres schema pool: %v", err)
	}
	t.Cleanup(func() { _ = pgSQL.Close() })

	models := []any{
		&model.Inbound{},
		&model.ClientRecord{},
		&model.TuicTrafficReceipt{},
		&model.XrayTrafficReceipt{},
	}
	for _, m := range models {
		if err := pg.AutoMigrate(m); err != nil {
			t.Fatalf("AutoMigrate %T: %v", m, err)
		}
	}

	var execErrs []error
	const hookName = "test:capture-sequence-resync-error"
	if err := pg.Callback().Raw().After("gorm:raw").Register(hookName, func(tx *gorm.DB) {
		if tx.Error != nil {
			execErrs = append(execErrs, tx.Error)
		}
	}); err != nil {
		t.Fatalf("register raw callback: %v", err)
	}
	t.Cleanup(func() { _ = pg.Callback().Raw().Remove(hookName) })

	resync := func() {
		t.Helper()
		execErrs = nil
		if err := resyncPostgresSequences(pg, models); err != nil {
			t.Fatalf("resyncPostgresSequences: %v", err)
		}
		if len(execErrs) > 0 {
			t.Fatalf("resyncPostgresSequences logged SQL errors: %v", execErrs)
		}
	}

	// Empty table: unused sequence must still hand out id=1 on first insert.
	resync()
	firstInbound := model.Inbound{Tag: "seq-empty-start"}
	if err := pg.Create(&firstInbound).Error; err != nil {
		t.Fatalf("create first inbound: %v", err)
	}
	if firstInbound.Id != 1 {
		t.Fatalf("first inbound id after empty-table resync = %d, want 1", firstInbound.Id)
	}

	// Deleting the highest-ID row must never let a startup resync reuse its id.
	var lastClient model.ClientRecord
	for i := 1; i <= 3; i++ {
		c := model.ClientRecord{Email: fmt.Sprintf("seq-%d@example.test", i)}
		if err := pg.Create(&c).Error; err != nil {
			t.Fatalf("create client %d: %v", i, err)
		}
		lastClient = c
	}
	if err := pg.Delete(&model.ClientRecord{}, lastClient.Id).Error; err != nil {
		t.Fatalf("delete highest client: %v", err)
	}
	resync()

	fourth := model.ClientRecord{Email: "seq-4@example.test"}
	if err := pg.Create(&fourth).Error; err != nil {
		t.Fatalf("create fourth client: %v", err)
	}
	if fourth.Id != lastClient.Id+1 {
		t.Fatalf("client id after deleting highest row + resync = %d, want %d (must not reuse deleted id)", fourth.Id, lastClient.Id+1)
	}

	// Deleting every row must still preserve the high-water mark across resync.
	if err := pg.Exec("DELETE FROM clients").Error; err != nil {
		t.Fatalf("delete all clients: %v", err)
	}
	resync()

	fifth := model.ClientRecord{Email: "seq-5@example.test"}
	if err := pg.Create(&fifth).Error; err != nil {
		t.Fatalf("create fifth client: %v", err)
	}
	if fifth.Id != fourth.Id+1 {
		t.Fatalf("client id after emptying table + resync = %d, want %d", fifth.Id, fourth.Id+1)
	}

	// Explicit higher id (migration/restore) must advance the sequence past MAX(id).
	imported := model.ClientRecord{Id: 20, Email: "seq-20@example.test"}
	if err := pg.Create(&imported).Error; err != nil {
		t.Fatalf("create explicit-id client: %v", err)
	}
	resync()

	afterImport := model.ClientRecord{Email: "seq-21@example.test"}
	if err := pg.Create(&afterImport).Error; err != nil {
		t.Fatalf("create post-import client: %v", err)
	}
	if afterImport.Id != 21 {
		t.Fatalf("client id after explicit-id resync = %d, want 21", afterImport.Id)
	}
}
