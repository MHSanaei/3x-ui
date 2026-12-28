package service

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

const (
	// Below SQLite's 32766, yet above the largest batch the panel binds in one statement.
	testSQLVariableLimit = 8000
	pastSQLVariableLimit = testSQLVariableLimit + 200
)

// lowerSQLVariableLimit applies testSQLVariableLimit to every connection the pool can open,
// so a test overruns the limit without seeding 33,000 rows. PostgreSQL keeps its own limit.
func lowerSQLVariableLimit(t *testing.T, db *gorm.DB) {
	t.Helper()
	if db.Name() == database.DialectPostgres {
		return
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	size := pool.Stats().MaxOpenConnections
	pool.SetMaxIdleConns(size)
	conns := make([]*sql.Conn, size)
	for i := range conns {
		if conns[i], err = pool.Conn(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := conns[i].Raw(func(raw any) error {
			raw.(*sqlite3.SQLiteConn).SetLimit(sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, testSQLVariableLimit)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, conn := range conns {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	tooMany := "SELECT 1 WHERE 1 IN (?" + strings.Repeat(",?", testSQLVariableLimit) + ")"
	if err := db.Exec(tooMany, make([]any, testSQLVariableLimit+1)...).Error; err == nil {
		t.Fatalf("SQLite accepted %d variables; the lowered limit is not in effect", testSQLVariableLimit+1)
	}
}
