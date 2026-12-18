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
			assertIndex := func(c *gorm.DB) {
				t.Helper()
				if !c.Migrator().HasIndex(&model.ClientInbound{}, indexName) {
					t.Fatalf("missing index %s", indexName)
				}
				var cols []string
				if dialect == DialectSQLite {
					var rows []struct {
						Seqno int    `gorm:"column:seqno"`
						Name  string `gorm:"column:name"`
					}
					if err := c.Raw("PRAGMA index_info(" + indexName + ")").Scan(&rows).Error; err != nil {
						t.Fatal(err)
					}
					for _, r := range rows {
						cols = append(cols, r.Name)
					}
				} else {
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
				}
				want := []string{"inbound_id", "client_id"}
				if !reflect.DeepEqual(cols, want) {
					t.Fatalf("index %s columns = %v, want %v", indexName, cols, want)
				}
			}

			// Fresh DB check.
			assertIndex(conn)

			// Upgrade from legacy schema without the reverse index.
			if err := conn.Migrator().DropIndex(&model.ClientInbound{}, indexName); err != nil {
				t.Fatal(err)
			}
			if conn.Migrator().HasIndex(&model.ClientInbound{}, indexName) {
				t.Fatalf("index %s still present after drop", indexName)
			}
			if dialect == DialectPostgres {
				prevDB := db
				db = conn
				t.Cleanup(func() { db = prevDB })
				if postgresModelSettled(&model.ClientInbound{}) {
					t.Fatal("postgresModelSettled returned true while reverse index was missing")
				}
			}
			if err := conn.AutoMigrate(&model.ClientInbound{}); err != nil {
				t.Fatal(err)
			}
			assertIndex(conn)
			if dialect == DialectPostgres && !postgresModelSettled(&model.ClientInbound{}) {
				t.Fatal("postgresModelSettled returned false after reverse index creation")
			}

			// Repeated init/reopen is idempotent.
			reopened := reopen()
			if err := reopened.AutoMigrate(&model.ClientInbound{}); err != nil {
				t.Fatal(err)
			}
			assertIndex(reopened)
		})
	}
}
