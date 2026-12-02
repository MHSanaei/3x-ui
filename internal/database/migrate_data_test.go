package database

import (
	"os"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestTransfersWithPreBreakdownSchema(t *testing.T) {
	dir := t.TempDir()
	srcPath := dir + "/legacy.db"
	open := func(t *testing.T, dialector gorm.Dialector) *gorm.DB {
		t.Helper()
		db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sqlDB.Close() })
		return db
	}
	src := open(t, sqlite.Open(srcPath))
	for _, m := range migrationModels() {
		switch m.(type) {
		case *model.ClientInboundTraffic, *model.NodeInboundUsageSnapshot:
			continue
		}
		if err := src.AutoMigrate(m); err != nil {
			t.Fatal(err)
		}
	}
	setting := model.Setting{Key: "legacy-setting", Value: "retained"}
	if err := src.Create(&setting).Error; err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, dest *gorm.DB) {
		t.Helper()
		var got model.Setting
		if err := dest.Where("key = ?", setting.Key).Take(&got).Error; err != nil || got != setting {
			t.Fatalf("copied setting = %+v, want %+v: %v", got, setting, err)
		}
		for _, m := range []any{&model.ClientInboundTraffic{}, &model.NodeInboundUsageSnapshot{}} {
			var count int64
			if err := dest.Model(m).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("destination %T has %d rows: %v", m, count, err)
			}
		}
	}
	t.Run("sqlite source", func(t *testing.T) {
		dest := open(t, sqlite.Open(dir+"/copy.db"))
		if err := copyAllModels(src, dest); err != nil {
			t.Fatal(err)
		}
		check(t, dest)
		missing := open(t, sqlite.Open(dir+"/missing.db"))
		if _, err := copyTable(missing, dest, &model.Setting{}); err == nil || !strings.Contains(err.Error(), "no such table: settings") {
			t.Fatalf("missing required table yielded %v", err)
		}
	})
	t.Run("postgres round trip", func(t *testing.T) {
		dsn := os.Getenv("XUI_TEST_PG_DSN")
		if dsn == "" {
			t.Skip("requires a disposable PostgreSQL database")
		}
		if err := MigrateData(srcPath, dsn); err != nil {
			t.Fatal(err)
		}
		postgresDB := open(t, postgres.Open(dsn))
		check(t, postgresDB)
		if err := postgresDB.Migrator().DropTable(&model.ClientInboundTraffic{}, &model.NodeInboundUsageSnapshot{}); err != nil {
			t.Fatal(err)
		}
		path := dir + "/export.db"
		if err := ExportPostgresToSQLite(dsn, path); err != nil {
			t.Fatal(err)
		}
		check(t, open(t, sqlite.Open(path)))
	})
}

func TestPostgresSequenceResyncKeepsTrafficIDs(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("requires a disposable PostgreSQL database")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	models := []any{&model.ClientRecord{}, &model.Inbound{}, &model.ClientInboundTraffic{}}
	if err := db.AutoMigrate(models...); err != nil {
		t.Fatal(err)
	}
	client := model.ClientRecord{Email: "sequence-resync-client"}
	inbounds := []model.Inbound{
		{Tag: "sequence-resync-current", Port: 10300, Protocol: model.VLESS},
		{Tag: "sequence-resync-deleted", Port: 10301, Protocol: model.VLESS},
	}
	for _, value := range []any{&client, &inbounds} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.ClientInboundTraffic{ClientID: client.Id, InboundID: inbounds[1].Id, Up: 100}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&inbounds[1]).Error; err != nil {
		t.Fatal(err)
	}
	// An older version may have moved the sequence below an id retained in history.
	if err := db.Exec("SELECT setval(pg_get_serial_sequence('inbounds', 'id'), ?, true)", inbounds[0].Id).Error; err != nil {
		t.Fatal(err)
	}
	removed := model.ClientRecord{Email: "sequence-resync-deleted"}
	if err := db.Create(&removed).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&removed).Error; err != nil {
		t.Fatal(err)
	}
	if err := resyncPostgresSequences(db, models); err != nil {
		t.Fatal(err)
	}
	nextInbound := model.Inbound{Tag: "sequence-resync-next", Port: 10302, Protocol: model.VLESS}
	if err := db.Create(&nextInbound).Error; err != nil || nextInbound.Id <= inbounds[1].Id {
		t.Fatalf("new inbound id %d reuses historical id %d: %v", nextInbound.Id, inbounds[1].Id, err)
	}
	nextClient := model.ClientRecord{Email: "sequence-resync-next"}
	if err := db.Create(&nextClient).Error; err != nil || nextClient.Id <= removed.Id {
		t.Fatalf("new client id %d reuses deleted id %d: %v", nextClient.Id, removed.Id, err)
	}
}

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
	usage := model.ClientInboundTraffic{
		ClientID: 1, InboundID: 1, Up: 100, StartedAt: 100,
		SourceClientID: 9, SourceEpoch: "test-epoch",
	}
	if err := src.Create(&usage).Error; err != nil {
		t.Fatalf("seed client inbound usage: %v", err)
	}
	snapshot := model.NodeInboundUsageSnapshot{NodeID: 1, Epoch: "test-epoch", FetchedAt: 1796181398241000000}
	if err := src.Create(&snapshot).Error; err != nil {
		t.Fatalf("seed snapshot state: %v", err)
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
	var copiedUsage model.ClientInboundTraffic
	if err := dst.Take(&copiedUsage, "client_id = ? AND inbound_id = ?", 1, 1).Error; err != nil || copiedUsage != usage {
		t.Fatalf("migrated client usage = %+v, want %+v: %v", copiedUsage, usage, err)
	}
	var copiedSnapshot model.NodeInboundUsageSnapshot
	if err := dst.Take(&copiedSnapshot, "node_id = ?", 1).Error; err != nil || copiedSnapshot != snapshot {
		t.Fatalf("migrated node snapshot state = %+v, want %+v: %v", copiedSnapshot, snapshot, err)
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
