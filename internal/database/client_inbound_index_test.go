package database

import (
	"reflect"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestClientInboundReverseIndexMigration(t *testing.T) {
	const indexName = "idx_client_inbounds_inbound_client"
	for _, dialect := range []string{DialectSQLite, DialectPostgres} {
		t.Run(dialect, func(t *testing.T) {
			conn, reopen := snapshotRevisionDDLDB(t, dialect)
			if err := conn.AutoMigrate(&model.ClientInbound{}); err != nil {
				t.Fatal(err)
			}
			if err := migrateClientInboundReverseIndex(conn); err != nil {
				t.Fatal(err)
			}
			if dialect == DialectSQLite {
				// SQLite must not carry this covering index; it flips subscription lookup plans.
				if conn.Migrator().HasIndex(&model.ClientInbound{}, indexName) {
					t.Fatalf("SQLite unexpectedly created %s", indexName)
				}
				// Seed the old non-unique index plus an unrelated user index and verify targeted cleanup.
				if err := conn.Exec("CREATE INDEX " + indexName + " ON client_inbounds (inbound_id, client_id)").Error; err != nil {
					t.Fatal(err)
				}
				if err := conn.Exec("CREATE INDEX idx_client_inbounds_user_custom ON client_inbounds (created_at)").Error; err != nil {
					t.Fatal(err)
				}
				if err := migrateClientInboundReverseIndex(conn); err != nil {
					t.Fatal(err)
				}
				if conn.Migrator().HasIndex(&model.ClientInbound{}, indexName) {
					t.Fatalf("SQLite did not drop leftover %s", indexName)
				}
				if !conn.Migrator().HasIndex(&model.ClientInbound{}, "idx_client_inbounds_user_custom") {
					t.Fatal("SQLite cleanup dropped unrelated user index")
				}
				// Keep differently shaped or unique same-name indexes untouched.
				preserved := []struct {
					name string
					ddl  string
				}{
					{"partial", "CREATE INDEX " + indexName + " ON client_inbounds (inbound_id, client_id) WHERE flow_override IS NOT NULL"},
					{"descending", "CREATE INDEX " + indexName + " ON client_inbounds (inbound_id DESC, client_id)"},
					{"collation", "CREATE INDEX " + indexName + " ON client_inbounds (inbound_id, client_id COLLATE NOCASE)"},
					{"reversed", "CREATE INDEX " + indexName + " ON client_inbounds (client_id, inbound_id)"},
					{"unique", "CREATE UNIQUE INDEX " + indexName + " ON client_inbounds (inbound_id, client_id)"},
				}
				for _, tc := range preserved {
					if err := conn.Exec(tc.ddl).Error; err != nil {
						t.Fatalf("create %s fixture: %v", tc.name, err)
					}
					for range 2 {
						reopened := reopen()
						if err := migrateClientInboundReverseIndex(reopened); err != nil {
							t.Fatalf("%s reopen migrate: %v", tc.name, err)
						}
						if !reopened.Migrator().HasIndex(&model.ClientInbound{}, indexName) {
							t.Fatalf("SQLite cleanup dropped %s index %s", tc.name, indexName)
						}
					}
					if err := conn.Exec("DROP INDEX " + indexName).Error; err != nil {
						t.Fatalf("drop %s fixture: %v", tc.name, err)
					}
				}
				return
			}
			assertIndex := func(c *gorm.DB) {
				t.Helper()
				if !c.Migrator().HasIndex(&model.ClientInbound{}, indexName) {
					t.Fatalf("missing index %s", indexName)
				}
				var cols []string
				if err := c.Raw(`
					SELECT a.attname
					FROM pg_index i
					JOIN pg_class idx ON idx.oid = i.indexrelid
					JOIN pg_namespace ns ON ns.oid = idx.relnamespace
					JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON true
					JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
					WHERE idx.relname = ? AND ns.nspname = current_schema()
					ORDER BY k.ord`, indexName).Scan(&cols).Error; err != nil {
					t.Fatal(err)
				}
				want := []string{"inbound_id", "client_id"}
				if !reflect.DeepEqual(cols, want) {
					t.Fatalf("index %s columns = %v, want %v", indexName, cols, want)
				}
			}

			assertIndex(conn)

			// Upgrade from a settled PostgreSQL schema without the reverse index.
			if err := conn.Migrator().DropIndex(&model.ClientInbound{}, indexName); err != nil {
				t.Fatal(err)
			}
			if conn.Migrator().HasIndex(&model.ClientInbound{}, indexName) {
				t.Fatalf("index %s still present after drop", indexName)
			}
			prevDB := db
			db = conn
			t.Cleanup(func() { db = prevDB })
			if !postgresModelSettled(&model.ClientInbound{}) {
				t.Fatal("expected settled model without reverse index")
			}
			if err := migrateClientInboundReverseIndex(conn); err != nil {
				t.Fatal(err)
			}
			assertIndex(conn)

			// Repeated reopen/migration is idempotent.
			reopened := reopen()
			if err := migrateClientInboundReverseIndex(reopened); err != nil {
				t.Fatal(err)
			}
			assertIndex(reopened)
		})
	}
}
