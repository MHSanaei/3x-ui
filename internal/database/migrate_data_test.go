package database

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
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
		switch m.(type) {
		case *model.NodePendingClientDelete, *model.NodePendingDepletion:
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
	if err := dst.Model(&model.ClientInbound{}).Where("incarnation <> ''").Distinct("incarnation").Count(&got).Error; err != nil || got != n {
		t.Fatalf("destination membership identities = %d, want %d distinct nonempty identities (%v)", got, n, err)
	}
	if err := dst.Model(&model.NodePendingClientDelete{}).Count(&got).Error; err != nil || got != 0 {
		t.Fatalf("migrated pending delete rows = %d, want 0 (%v)", got, err)
	}
	if err := dst.Model(&model.NodePendingDepletion{}).Count(&got).Error; err != nil || got != 0 {
		t.Fatalf("migrated depletion rows = %d, want 0 (%v)", got, err)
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
	if err := src.Create(&model.Setting{Key: "postgresAutoMaintenanceEnabled", Value: "true"}).Error; err != nil {
		t.Fatalf("seed maintenance setting: %v", err)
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

	var maintenance model.Setting
	if err := dst.Where("key = ?", "postgresAutoMaintenanceEnabled").First(&maintenance).Error; err != nil {
		t.Fatalf("load migrated maintenance setting: %v", err)
	}
	if maintenance.Value != "false" {
		t.Fatalf("migrated automatic maintenance setting = %q, want false", maintenance.Value)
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

func openCopyTestDB(t *testing.T, path string) *gorm.DB {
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

func migrationPasskey() model.Passkey {
	return model.Passkey{
		ID: 23, UserID: 7, Origin: "https://panel.example:8443", Name: "phone",
		Handle: "user-handle", CredentialID: "credential-id", Credential: `{"id":"AQID"}`,
		CreatedAt: 123, LastUsed: 456,
	}
}

func TestCopyPasskeysPreservesCredentialsAndReportsErrors(t *testing.T) {
	src := openCopyTestDB(t, t.TempDir()+"/source.db")
	dst := openCopyTestDB(t, t.TempDir()+"/destination.db")
	want := migrationPasskey()
	for _, db := range []*gorm.DB{src, dst} {
		if err := db.AutoMigrate(&model.Passkey{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.Create(&want).Error; err != nil {
		t.Fatal(err)
	}
	if n, err := copyTable(src, dst, &model.Passkey{}); err != nil || n != 1 {
		t.Fatalf("copy passkeys = %d rows, %v", n, err)
	}
	var got model.Passkey
	if err := dst.Take(&got).Error; err != nil || got != want {
		t.Fatalf("copied passkey = %+v, want %+v (%v)", got, want, err)
	}
	if _, err := copyTable(src, dst, &model.Passkey{}); err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed") {
		t.Fatalf("duplicate copy should report a constraint violation, got %v", err)
	}
	if err := src.Exec("ALTER TABLE passkeys RENAME COLUMN id TO broken_id").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := copyTable(src, dst, &model.Passkey{}); err == nil || !strings.Contains(err.Error(), "no such column: id") {
		t.Fatalf("malformed source should report the missing column, got %v", err)
	}
}

func TestCopyPendingClientDeletesAcceptsLegacySourceAndPreservesNewRows(t *testing.T) {
	src := openCopyTestDB(t, t.TempDir()+"/source.db")
	dst := openCopyTestDB(t, t.TempDir()+"/destination.db")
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
			if os.Getenv("CI") != "" {
				t.Fatalf("CI PostgreSQL test role must be able to CREATE ROLE (canCreateRole=%v, err=%v)", canCreateRole, err)
			}
			t.Skip("current PostgreSQL test role cannot CREATE ROLE")
		}

		grants := []struct {
			name            string
			seqGrants       string
			wantAfterHigher int64
		}{
			{name: "update_only_no_select_or_usage", seqGrants: "UPDATE", wantAfterHigher: 21},
			{name: "update_and_usage_no_select", seqGrants: "UPDATE, USAGE", wantAfterHigher: 35},
			{name: "select_only_no_update", seqGrants: "SELECT", wantAfterHigher: 21},
		}
		for i, tc := range grants {
			t.Run(tc.name, func(t *testing.T) {
				// Isolate each grant case in its own schema/table/sequence because
				// PostgreSQL setval() mutations are non-transactional and survive ROLLBACK.
				subSchema := fmt.Sprintf("%s_g%d", schema, i)
				if err := admin.Exec("CREATE SCHEMA " + subSchema).Error; err != nil {
					t.Fatalf("create subtest schema %s: %v", subSchema, err)
				}
				t.Cleanup(func() {
					_ = admin.Exec("DROP SCHEMA " + subSchema + " CASCADE").Error
				})

				subPG, subSQL, err := openPostgresWithSearchPath(dsn, subSchema)
				if err != nil {
					t.Fatalf("open subtest schema %s: %v", subSchema, err)
				}
				t.Cleanup(func() { _ = subSQL.Close() })

				if err := subPG.AutoMigrate(&model.ClientRecord{}); err != nil {
					t.Fatalf("AutoMigrate subtest clients: %v", err)
				}

				var subExecErrs []error
				subHook := fmt.Sprintf("test:capture-sequence-resync-error-g%d", i)
				if err := subPG.Callback().Raw().After("gorm:raw").Register(subHook, func(tx *gorm.DB) {
					if tx.Error != nil {
						subExecErrs = append(subExecErrs, tx.Error)
					}
				}); err != nil {
					t.Fatalf("register subtest raw callback: %v", err)
				}
				t.Cleanup(func() { _ = subPG.Callback().Raw().Remove(subHook) })

				// Establish known baseline: MAX(id)=20 while sequence last_val=21.
				if err := subPG.Create(&model.ClientRecord{Id: 20, Email: "seq-20@example.test"}).Error; err != nil {
					t.Fatalf("seed explicit id=20: %v", err)
				}
				if err := resyncPostgresSequences(subPG, []any{&model.ClientRecord{}}); err != nil {
					t.Fatalf("baseline resync: %v", err)
				}
				baselineNext := model.ClientRecord{Email: "seq-21@example.test"}
				if err := subPG.Create(&baselineNext).Error; err != nil {
					t.Fatalf("seed auto id=21: %v", err)
				}
				if baselineNext.Id != 21 {
					t.Fatalf("baseline auto id = %d, want 21", baselineNext.Id)
				}
				if err := subPG.Delete(&model.ClientRecord{}, baselineNext.Id).Error; err != nil {
					t.Fatalf("delete baseline id=21: %v", err)
				}

				role := fmt.Sprintf("%s_r%d", schema, i)
				tx := subPG.Begin()
				if tx.Error != nil {
					t.Fatalf("begin tx: %v", tx.Error)
				}
				defer tx.Rollback()

				for _, stmt := range []string{
					"CREATE ROLE " + role + " NOLOGIN",
					"GRANT USAGE ON SCHEMA " + subSchema + " TO " + role,
					"GRANT SELECT ON ALL TABLES IN SCHEMA " + subSchema + " TO " + role,
					"GRANT " + tc.seqGrants + " ON SEQUENCE " + subSchema + ".clients_id_seq TO " + role,
					"SET LOCAL ROLE " + role,
				} {
					if err := tx.Exec(stmt).Error; err != nil {
						t.Fatalf("setup %q: %v", stmt, err)
					}
				}

				subExecErrs = nil
				if err := resyncPostgresSequences(tx, []any{&model.ClientRecord{}}); err != nil {
					t.Fatalf("resyncPostgresSequences as %s: %v", tc.name, err)
				}
				if len(subExecErrs) > 0 {
					t.Fatalf("resyncPostgresSequences as %s logged SQL errors: %v", tc.name, subExecErrs)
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

				// Insert an explicit higher ID (35 > 21): UPDATE+USAGE must advance to 35,
				// while UPDATE-only (unreadable) and SELECT-only (no UPDATE) must leave
				// last_val at 21 without logging permission errors.
				if err := tx.Create(&model.ClientRecord{Id: 35, Email: "seq-35@example.test"}).Error; err != nil {
					t.Fatalf("insert explicit id=35: %v", err)
				}
				if err := tx.Exec("SET LOCAL ROLE " + role).Error; err != nil {
					t.Fatalf("SET LOCAL ROLE: %v", err)
				}
				subExecErrs = nil
				if err := resyncPostgresSequences(tx, []any{&model.ClientRecord{}}); err != nil {
					t.Fatalf("higher-id resyncPostgresSequences as %s: %v", tc.name, err)
				}
				if len(subExecErrs) > 0 {
					t.Fatalf("higher-id resyncPostgresSequences as %s logged SQL errors: %v", tc.name, subExecErrs)
				}
				if err := tx.Exec("RESET ROLE").Error; err != nil {
					t.Fatalf("RESET ROLE: %v", err)
				}
				var afterHigher int64
				if err := tx.Raw("SELECT pg_sequence_last_value(pg_get_serial_sequence('clients', 'id')::regclass)").Scan(&afterHigher).Error; err != nil {
					t.Fatalf("read higher-id last_val: %v", err)
				}
				if afterHigher != tc.wantAfterHigher {
					t.Fatalf("sequence last_val after %s explicit-id resync = %d, want %d", tc.name, afterHigher, tc.wantAfterHigher)
				}
			})
		}
	})
}

func TestCopyInboundMoveTablesAcceptLegacySourceAndPreserveReservations(t *testing.T) {
	src := openCopyTestDB(t, t.TempDir()+"/source.db")
	dst := openCopyTestDB(t, t.TempDir()+"/destination.db")
	inboundID, resource := 7, "tag:target"
	job := &model.InboundMoveJob{
		Epoch: 42, OperationID: "d2670194-3828-45f1-ae2d-36f73d299c03", InboundID: inboundID,
		ActiveInboundID: &inboundID, DestinationNodeID: 4, Phase: "recovery_required",
		SnapshotDigest: strings.Repeat("a", 64),
	}
	receipt := &model.InboundMoveParticipant{
		Epoch: job.Epoch, OperationID: job.OperationID, InboundID: job.InboundID,
		Role: "destination", CoordinatorGUID: "coordinator", Resource: resource,
		ActiveResource: &resource, SnapshotDigest: job.SnapshotDigest,
	}
	for _, row := range []any{job, receipt} {
		if err := dst.AutoMigrate(row); err != nil {
			t.Fatal(err)
		}
		if n, err := copyTable(src, dst, row); err != nil || n != 0 {
			t.Fatalf("copy %T from legacy source = %d, %v", row, n, err)
		}
		if err := src.AutoMigrate(row); err != nil {
			t.Fatal(err)
		}
		if err := src.Create(row).Error; err != nil {
			t.Fatal(err)
		}
		if n, err := copyTable(src, dst, row); err != nil || n != 1 {
			t.Fatalf("copy persisted %T = %d, %v", row, n, err)
		}
	}
	var gotJob model.InboundMoveJob
	if err := dst.Take(&gotJob).Error; err != nil || !reflect.DeepEqual(gotJob, *job) {
		t.Fatalf("copied job = %+v, want %+v (%v)", gotJob, *job, err)
	}
	var gotReceipt model.InboundMoveParticipant
	if err := dst.Take(&gotReceipt).Error; err != nil || !reflect.DeepEqual(gotReceipt, *receipt) {
		t.Fatalf("copied receipt = %+v, want %+v (%v)", gotReceipt, *receipt, err)
	}
}

func migrationRoundTripDSN(t *testing.T, name string) string {
	t.Helper()
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN for PostgreSQL migration tests")
	}
	t.Setenv("XUI_DB_TYPE", DialectPostgres)
	t.Setenv("XUI_DB_DSN", dsn)
	cleanup, err := testpg.IsolatePackage(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return os.Getenv("XUI_DB_DSN")
}

func TestMigrateData_PasskeysRoundTrip(t *testing.T) {
	dsn := migrationRoundTripDSN(t, "passkey_round_trip")
	pg, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeGorm(pg) })

	// Reuse the populated destination to detect stale keys surviving a legacy restore.
	for _, tc := range []struct {
		name string
		keys []model.Passkey
	}{
		{"populated", []model.Passkey{migrationPasskey()}},
		{"legacy", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srcPath := t.TempDir() + "/source.db"
			src := openCopyTestDB(t, srcPath)
			for _, m := range migrationModels() {
				if _, ok := m.(*model.Passkey); ok && tc.keys == nil {
					continue
				}
				if err := src.AutoMigrate(m); err != nil {
					t.Fatal(err)
				}
			}
			user := model.User{Id: 7, Username: tc.name, Password: "pw", LoginEpoch: 5}
			if err := src.Create(&user).Error; err != nil {
				t.Fatal(err)
			}
			for _, key := range tc.keys {
				if err := src.Create(&key).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := MigrateData(srcPath, dsn); err != nil {
				t.Fatal(err)
			}
			dstPath := t.TempDir() + "/restored.db"
			if err := ExportPostgresToSQLite(dsn, dstPath); err != nil {
				t.Fatal(err)
			}
			for _, db := range []*gorm.DB{pg, openCopyTestDB(t, dstPath)} {
				var users []model.User
				if err := db.Find(&users).Error; err != nil || len(users) != 1 || users[0] != user {
					t.Fatalf("%s failed to preserve the user and epoch: %v", db.Name(), err)
				}
				var keys []model.Passkey
				if err := db.Find(&keys).Error; err != nil || !slices.Equal(keys, tc.keys) {
					t.Fatalf("%s passkey mismatch: got %d rows, want %d (%v)", db.Name(), len(keys), len(tc.keys), err)
				}
			}
		})
	}
}

func TestMigrateData_InboundMoveReservationsRoundTrip(t *testing.T) {
	dsn := migrationRoundTripDSN(t, "inbound_move_round_trip")
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	srcPath := t.TempDir() + "/source.db"
	src := openCopyTestDB(t, srcPath)
	for _, mdl := range migrationModels() {
		require(src.AutoMigrate(mdl))
	}
	inboundID, resource := 7, "tag:target"
	require(src.Create(&[]model.Inbound{
		{Id: inboundID, Tag: "reserved"}, {Id: 8, Tag: "postgres-next"}, {Id: 9, Tag: "sqlite-next"},
	}).Error)
	require(src.Create(&model.Node{Id: 4, Name: "destination", Address: "192.0.2.1", Enable: true}).Error)
	digest := strings.Repeat("a", 64)
	jobs := []model.InboundMoveJob{
		{
			Epoch: 5000, OperationID: "d2670194-3828-45f1-ae2d-36f73d299c03", InboundID: inboundID,
			DestinationNodeID: 4, SnapshotDigest: digest, Phase: "cancelled",
		},
		{
			Epoch: 9000, OperationID: "9552a237-c1fd-46f2-a325-894db62ceb25", InboundID: inboundID,
			ActiveInboundID: &inboundID, DestinationNodeID: 4, SnapshotDigest: digest, Phase: "recovery_required",
		},
	}
	receipts := make([]model.InboundMoveParticipant, 0, len(jobs))
	for _, job := range jobs {
		receipts = append(receipts, model.InboundMoveParticipant{
			OperationID: job.OperationID, Role: "destination", CoordinatorGUID: "coordinator",
			InboundID: job.InboundID, Epoch: job.Epoch, Resource: resource, SnapshotDigest: job.SnapshotDigest,
		})
	}
	receipts[1].ActiveResource = &resource
	sourceResource := "tag:source"
	receipts = append(receipts, model.InboundMoveParticipant{
		OperationID: jobs[1].OperationID, Role: "source", CoordinatorGUID: "coordinator",
		InboundID: inboundID, Epoch: jobs[1].Epoch, Resource: sourceResource, ActiveResource: &sourceResource,
		SnapshotDigest: digest, SourceBatchID: "867b7af6-456a-4b32-8108-c20be77903e3",
	})
	checkpoint := model.InboundMoveCheckpoint{
		OperationID: jobs[1].OperationID, Step: "quiesce_source", Epoch: jobs[1].Epoch,
		EvidenceDigest: strings.Repeat("b", 64),
	}
	authority := model.InboundMoveAuthority{
		CoordinatorIncarnation: strings.Repeat("c", 64),
		ParticipantIncarnation: strings.Repeat("d", 64),
		CredentialDigest:       strings.Repeat("e", 64),
	}
	peer := model.InboundMovePeer{
		CoordinatorGUID: "coordinator", CoordinatorIncarnation: authority.CoordinatorIncarnation,
		ParticipantIncarnation: authority.ParticipantIncarnation, CredentialDigest: authority.CredentialDigest,
		RecoveryRequired: true,
	}
	action := model.InboundMoveParticipantAction{
		OperationID: jobs[1].OperationID, Role: "source", Epoch: jobs[1].Epoch, Step: "quiesce_source",
		RequestDigest: digest, ResultDigest: checkpoint.EvidenceDigest,
	}
	receipts[2].Authority = authority
	jobs[1].CoordinatorIncarnation = authority.CoordinatorIncarnation
	jobs[1].PendingStep = "account_source"
	jobs[1].StepDispatchUntil = 1000
	require(src.Create(&jobs).Error)
	require(src.Create(&receipts).Error)
	require(src.Create(&checkpoint).Error)
	require(src.Create(&peer).Error)
	require(src.Create(&action).Error)

	checkCopied := func(db *gorm.DB) {
		t.Helper()
		var copiedJobs []model.InboundMoveJob
		require(db.Order("id").Find(&copiedJobs).Error)
		if !reflect.DeepEqual(copiedJobs, jobs) {
			t.Fatalf("%s jobs = %+v, want %+v", db.Name(), copiedJobs, jobs)
		}
		var copiedReceipts []model.InboundMoveParticipant
		require(db.Order("epoch, role").Find(&copiedReceipts).Error)
		if !reflect.DeepEqual(copiedReceipts, receipts) {
			t.Fatalf("%s receipts = %+v, want %+v", db.Name(), copiedReceipts, receipts)
		}
		var copiedCheckpoint model.InboundMoveCheckpoint
		require(db.Take(&copiedCheckpoint).Error)
		if copiedCheckpoint != checkpoint {
			t.Fatalf("%s checkpoint = %+v, want %+v", db.Name(), copiedCheckpoint, checkpoint)
		}
		var copiedPeer model.InboundMovePeer
		require(db.Take(&copiedPeer).Error)
		if copiedPeer != peer {
			t.Fatalf("%s peer recovery record = %+v, want %+v", db.Name(), copiedPeer, peer)
		}
		var copiedAction model.InboundMoveParticipantAction
		require(db.Take(&copiedAction).Error)
		if copiedAction != action {
			t.Fatalf("%s participant action = %+v, want %+v", db.Name(), copiedAction, action)
		}
	}
	generate := func(db *gorm.DB, id int, operationID string) model.InboundMoveJob {
		t.Helper()
		next := model.InboundMoveJob{
			OperationID: operationID, InboundID: id, ActiveInboundID: &id,
			DestinationNodeID: 4, SnapshotDigest: digest, Phase: "reserved",
		}
		require(db.Create(&next).Error)
		if maxEpoch := jobs[len(jobs)-1].Epoch; next.Epoch <= maxEpoch {
			t.Fatalf("%s generated epoch = %d, want > %d", db.Name(), next.Epoch, maxEpoch)
		}
		return next
	}

	pg, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	require(err)
	pool, err := pg.DB()
	require(err)
	t.Cleanup(func() { _ = pool.Close() })
	require(pg.AutoMigrate(&model.InboundMoveJob{}))
	previous := jobs[0]
	previous.Epoch = 314
	require(pg.Create(&previous).Error)
	const fault = "test:inbound_step_sequence_restart"
	injected := errors.New("injected failure restarting inbound move sequence")
	require(pg.Callback().Raw().Before("gorm:raw").Register(fault, func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "ALTER SEQUENCE ") {
			tx.AddError(injected)
		}
	}))
	err = copyMigrationData(src, pg)
	require(pg.Callback().Raw().Remove(fault))
	if !errors.Is(err, injected) {
		t.Fatalf("migration did not report sequence repair failure: %v", err)
	}
	var retained []model.InboundMoveJob
	require(pg.Find(&retained).Error)
	if !reflect.DeepEqual(retained, []model.InboundMoveJob{previous}) {
		t.Fatalf("failed sequence repair published copied history: %+v", retained)
	}
	require(MigrateData(srcPath, dsn))
	require(MigrateData(srcPath, dsn))
	checkCopied(pg)
	jobs = append(jobs, generate(pg, 8, "507c181f-0ace-4608-a1e1-543ee106b633"))

	dstPath := t.TempDir() + "/restored.db"
	require(ExportPostgresToSQLite(dsn, dstPath))
	dst := openCopyTestDB(t, dstPath)
	checkCopied(dst)
	generate(dst, 9, "27e9a06e-4d32-45c7-9766-24519727e0e0")
}

func TestCopyMigrationDataHandlesScopedInboundTrigger(t *testing.T) {
	dst, _ := snapshotRevisionDDLDB(t, DialectPostgres)
	for _, m := range migrationModels() {
		if err := dst.AutoMigrate(m); err != nil {
			t.Fatalf("seed destination %T: %v", m, err)
		}
	}
	if err := migrateSnapshotRevisions(dst); err != nil {
		t.Fatal(err)
	}
	// Narrow inbounds.remark while the scoped trigger is installed so AutoMigrate must ALTER it.
	if err := WithInboundSnapshotRevisionTriggerSuspended(dst, func(tx *gorm.DB) error {
		return tx.Exec(`ALTER TABLE inbounds ALTER COLUMN remark TYPE VARCHAR(64)`).Error
	}); err != nil {
		t.Fatalf("seed legacy remark type: %v", err)
	}

	srcPath := t.TempDir() + "/src.db"
	src := openCopyTestDB(t, srcPath)
	for _, m := range migrationModels() {
		if err := src.AutoMigrate(m); err != nil {
			t.Fatalf("automigrate source %T: %v", m, err)
		}
	}
	if err := src.Create(&model.User{Username: "admin", Password: "pw"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := src.Create(&model.Inbound{UserId: 1, Tag: "copied-ib", Remark: "from-sqlite", Enable: true, Port: 32001, Protocol: model.VLESS}).Error; err != nil {
		t.Fatal(err)
	}

	if err := copyMigrationData(src, dst); err != nil {
		t.Fatalf("copyMigrationData failed with scoped inbounds trigger: %v", err)
	}

	var dataType string
	if err := dst.Raw(`
		SELECT format_type(a.atttypid, a.atttypmod)
		FROM pg_catalog.pg_attribute a
		WHERE a.attrelid = pg_catalog.to_regclass('inbounds') AND a.attname = 'remark' AND a.attnum > 0 AND NOT a.attisdropped`).Scan(&dataType).Error; err != nil {
		t.Fatal(err)
	}
	if dataType != "text" {
		t.Fatalf("inbounds.remark type = %q, want text", dataType)
	}
	var copied model.Inbound
	if err := dst.Where("tag = ?", "copied-ib").First(&copied).Error; err != nil {
		t.Fatalf("load copied inbound: %v", err)
	}
	if copied.Remark != "from-sqlite" || len(copied.SnapshotRevision) != 32 {
		t.Fatalf("copied inbound = (%q, rev=%q), want (from-sqlite, 32-char rev)", copied.Remark, copied.SnapshotRevision)
	}
	var triggerDef string
	if err := dst.Raw(`SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgname = 'snapshot_revision_inbounds' AND tgrelid = pg_catalog.to_regclass('inbounds') AND NOT tgisinternal`).Scan(&triggerDef).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(triggerDef, "UPDATE OF ") {
		t.Fatalf("expected scoped inbounds trigger after copyMigrationData, got %q", triggerDef)
	}
}

// `x-ui migrate-db` copies an old SQLite file straight into PostgreSQL.
func TestCopyMigrationDataMarksRemovalsAnOldSourceNeverRecorded(t *testing.T) {
	dst, _ := snapshotRevisionDDLDB(t, DialectPostgres)
	srcPath := t.TempDir() + "/src.db"
	inboundID := writeBackupWithoutRosterRemovals(t, srcPath)

	if err := copyMigrationData(openCopyTestDB(t, srcPath), dst); err != nil {
		t.Fatalf("copyMigrationData: %v", err)
	}

	var rows []model.NodeRosterRemoval
	if err := dst.Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].InboundId != inboundID || rows[0].Email != "" {
		t.Fatalf("removal rows = %+v, want one unnamed row for inbound %d", rows, inboundID)
	}
}

var tablesOfV3130 = []string{
	"users", "settings", "history_of_seeders", "nodes", "api_tokens", "inbounds", "client_traffics", "outbound_traffics",
	"inbound_client_ips", "clients", "client_inbounds", "client_hwids", "client_external_links", "client_groups",
	"host_group_client_groups", "inbound_fallbacks", "hosts", "host_tombstones", "node_client_traffics", "node_client_ips",
	"client_global_traffics", "node_pending_resets", "node_pending_client_deletes", "node_client_replicas",
	"node_pending_replica_retirements", "node_pending_depletions", "outbound_subscriptions", "sub_balancers",
	"tuic_traffic_receipts", "xray_traffic_receipts", "client_traffic_windows", "client_change_logs", "inbound_move_jobs",
	"inbound_move_checkpoints", "inbound_move_participants", "inbound_move_participant_actions", "inbound_move_peers",
	"master_routings",
}

// `x-ui migrate-db` reads a backup as it is, before any upgrade gave it the tables of this release.
func TestCopyAcceptsASourceWithoutTheTablesAddedSince(t *testing.T) {
	src := openCopyTestDB(t, t.TempDir()+"/source.db")
	dst := openCopyTestDB(t, t.TempDir()+"/destination.db")
	for _, m := range migrationModels() {
		if err := src.AutoMigrate(m); err != nil {
			t.Fatal(err)
		}
	}
	tables, err := src.Migrator().GetTables()
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if !slices.Contains(tablesOfV3130, table) && !strings.HasPrefix(table, "sqlite_") {
			if err := src.Migrator().DropTable(table); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := src.Create(&model.User{Username: "admin", Password: "pw"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := copyAllModels(src, dst); err != nil {
		t.Fatalf("copy a v3.13.0 database: %v", err)
	}
	var user model.User
	if err := dst.Take(&user).Error; err != nil || user.Username != "admin" {
		t.Fatalf("copied user = %+v (%v), want admin", user, err)
	}
}
