package database

import (
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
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

func postgresConfigWithSearchPath(dsn, schema string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = make(map[string]string, 1)
	}
	cfg.RuntimeParams["search_path"] = schema
	return cfg, nil
}

func openPostgresWithSearchPath(dsn, schema string) (*gorm.DB, *sql.DB, error) {
	cfg, err := postgresConfigWithSearchPath(dsn, schema)
	if err != nil {
		return nil, nil, err
	}
	sqlDB := stdlib.OpenDB(*cfg)
	pg, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		_ = sqlDB.Close()
		return nil, nil, err
	}
	return pg, sqlDB, nil
}

func postgresURIFromConfig(cfg *pgx.ConnConfig) string {
	u := &url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))),
		Path:   "/" + cfg.Database,
	}
	if cfg.User != "" {
		if cfg.Password != "" {
			u.User = url.UserPassword(cfg.User, cfg.Password)
		} else {
			u.User = url.User(cfg.User)
		}
	}
	q := url.Values{}
	if cfg.TLSConfig == nil {
		q.Set("sslmode", "disable")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func TestPostgresConfigWithSearchPath_URIAndKeyValue(t *testing.T) {
	cases := []struct {
		name     string
		dsn      string
		wantHost string
		wantDB   string
		wantUser string
	}{
		{
			name:     "uri_postgres_with_query",
			dsn:      "postgres://xui:s3cr%40t@db.example.test:5433/panel?sslmode=disable",
			wantHost: "db.example.test",
			wantDB:   "panel",
			wantUser: "xui",
		},
		{
			name:     "uri_postgresql_overwrites_existing_search_path",
			dsn:      "postgresql://xui:pass@localhost:5432/panel?sslmode=disable&search_path=public",
			wantHost: "localhost",
			wantDB:   "panel",
			wantUser: "xui",
		},
		{
			name:     "uri_without_query",
			dsn:      "postgres://xui@127.0.0.1:5432/panel",
			wantHost: "127.0.0.1",
			wantDB:   "panel",
			wantUser: "xui",
		},
		{
			name:     "keyword_value",
			dsn:      "host=127.0.0.1 port=5432 user=xui password=secret dbname=panel sslmode=disable",
			wantHost: "127.0.0.1",
			wantDB:   "panel",
			wantUser: "xui",
		},
		{
			name:     "keyword_value_overwrites_search_path",
			dsn:      "host=localhost user=xui dbname=panel search_path=public sslmode=disable",
			wantHost: "localhost",
			wantDB:   "panel",
			wantUser: "xui",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const schema = "seq_resync_test"
			cfg, err := postgresConfigWithSearchPath(tc.dsn, schema)
			if err != nil {
				t.Fatalf("postgresConfigWithSearchPath(%q): %v", tc.dsn, err)
			}
			if cfg.Host != tc.wantHost || cfg.Database != tc.wantDB || cfg.User != tc.wantUser {
				t.Fatalf("parsed (%q, %q, %q), want (%q, %q, %q)", cfg.Host, cfg.Database, cfg.User, tc.wantHost, tc.wantDB, tc.wantUser)
			}
			if got := cfg.RuntimeParams["search_path"]; got != schema {
				t.Fatalf("RuntimeParams[search_path] = %q, want %q", got, schema)
			}
		})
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

	pg, pgSQL, err := openPostgresWithSearchPath(dsn, schema)
	if err != nil {
		t.Fatalf("open postgres schema: %v", err)
	}
	t.Cleanup(func() { _ = pgSQL.Close() })

	// Also exercise URI-form DSN parsing against the live Postgres server when
	// the configured DSN uses a TCP host.
	if baseCfg, err := pgx.ParseConfig(dsn); err == nil && baseCfg.Host != "" && baseCfg.Host[0] != '/' {
		uriDSN := postgresURIFromConfig(baseCfg)
		uriPG, uriSQL, err := openPostgresWithSearchPath(uriDSN, schema)
		if err != nil {
			t.Fatalf("open postgres schema via URI DSN: %v", err)
		}
		var currentSchema string
		if err := uriPG.Raw("SELECT current_schema()").Scan(&currentSchema).Error; err != nil {
			_ = uriSQL.Close()
			t.Fatalf("URI DSN current_schema(): %v", err)
		}
		_ = uriSQL.Close()
		if currentSchema != schema {
			t.Fatalf("URI DSN current_schema() = %q, want %q", currentSchema, schema)
		}
	}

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

	// Restricted-grant roles must never rewind the sequence when they cannot read
	// its state (UPDATE-only), must still honor last_val with UPDATE+USAGE (no
	// SELECT), and must skip safely without SQL errors when lacking UPDATE.
	t.Run("restricted_grants", func(t *testing.T) {
		var canCreateRole bool
		if err := pg.Raw("SELECT rolsuper OR rolcreaterole FROM pg_roles WHERE rolname = current_user").Scan(&canCreateRole).Error; err != nil || !canCreateRole {
			t.Skip("current PostgreSQL test role cannot CREATE ROLE")
		}

		// Delete highest client (id=21), leaving MAX(id)=20 while sequence last_val=21.
		if err := pg.Delete(&model.ClientRecord{}, afterImport.Id).Error; err != nil {
			t.Fatalf("delete client 21: %v", err)
		}

		grants := []struct {
			name      string
			seqGrants string
		}{
			{name: "update_only_no_select_or_usage", seqGrants: "UPDATE"},
			{name: "update_and_usage_no_select", seqGrants: "UPDATE, USAGE"},
			{name: "select_only_no_update", seqGrants: "SELECT"},
		}
		for i, tc := range grants {
			t.Run(tc.name, func(t *testing.T) {
				role := fmt.Sprintf("%s_r%d", schema, i)
				tx := pg.Begin()
				if tx.Error != nil {
					t.Fatalf("begin tx: %v", tx.Error)
				}
				defer tx.Rollback()

				for _, stmt := range []string{
					"CREATE ROLE " + role + " NOLOGIN",
					"GRANT USAGE ON SCHEMA " + schema + " TO " + role,
					"GRANT SELECT ON ALL TABLES IN SCHEMA " + schema + " TO " + role,
					"GRANT " + tc.seqGrants + " ON SEQUENCE " + schema + ".clients_id_seq TO " + role,
					"SET LOCAL ROLE " + role,
				} {
					if err := tx.Exec(stmt).Error; err != nil {
						t.Fatalf("setup %q: %v", stmt, err)
					}
				}

				execErrs = nil
				if err := resyncPostgresSequences(tx, []any{&model.ClientRecord{}}); err != nil {
					t.Fatalf("resyncPostgresSequences as %s: %v", tc.name, err)
				}
				if len(execErrs) > 0 {
					t.Fatalf("resyncPostgresSequences as %s logged SQL errors: %v", tc.name, execErrs)
				}

				if err := tx.Exec("RESET ROLE").Error; err != nil {
					t.Fatalf("RESET ROLE: %v", err)
				}
				var lastVal int64
				if err := tx.Raw("SELECT pg_sequence_last_value(pg_get_serial_sequence('clients', 'id')::regclass)").Scan(&lastVal).Error; err != nil {
					t.Fatalf("read sequence last_val: %v", err)
				}
				if lastVal != 21 {
					t.Fatalf("sequence last_val after %s resync = %d, want 21 (rewound!)", tc.name, lastVal)
				}

				// UPDATE + USAGE (without SELECT) must still advance past an explicit higher ID.
				if tc.seqGrants == "UPDATE, USAGE" {
					if err := tx.Create(&model.ClientRecord{Id: 35, Email: "seq-35@example.test"}).Error; err != nil {
						t.Fatalf("insert explicit id=35: %v", err)
					}
					if err := tx.Exec("SET LOCAL ROLE " + role).Error; err != nil {
						t.Fatalf("SET LOCAL ROLE: %v", err)
					}
					execErrs = nil
					if err := resyncPostgresSequences(tx, []any{&model.ClientRecord{}}); err != nil {
						t.Fatalf("advance resyncPostgresSequences as %s: %v", tc.name, err)
					}
					if len(execErrs) > 0 {
						t.Fatalf("advance resyncPostgresSequences as %s logged SQL errors: %v", tc.name, execErrs)
					}
					if err := tx.Exec("RESET ROLE").Error; err != nil {
						t.Fatalf("RESET ROLE: %v", err)
					}
					var advanced int64
					if err := tx.Raw("SELECT pg_sequence_last_value(pg_get_serial_sequence('clients', 'id')::regclass)").Scan(&advanced).Error; err != nil {
						t.Fatalf("read advanced last_val: %v", err)
					}
					if advanced != 35 {
						t.Fatalf("sequence last_val after UPDATE+USAGE explicit-id resync = %d, want 35", advanced)
					}
				}
			})
		}
	})
}
