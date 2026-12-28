package nodee2e

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Give each panel a database of its own so its writer and maintenance advisory locks are independent.
func newFixturePostgres(t *testing.T, baseDSN string) string {
	t.Helper()
	name := "xui_e2e_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{name}.Sanitize()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		t.Fatalf("open disposable PostgreSQL server: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+quoted); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("create fixture database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		defer func() { _ = admin.Close(ctx) }()
		if _, err := admin.Exec(ctx, "DROP DATABASE "+quoted+" WITH (FORCE)"); err != nil {
			t.Errorf("drop fixture database: %v", err)
		}
	})
	if u, err := url.Parse(baseDSN); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		u.Path, u.RawPath = "/"+name, ""
		query := u.Query()
		query.Del("dbname")
		u.RawQuery = query.Encode()
		return u.String()
	}
	return strings.TrimSpace(baseDSN) + " dbname=" + name
}

// Read and seed the fixture without running current migrations on an old panel's database.
func (p *panel) openDB(readOnly bool) (*gorm.DB, func()) {
	p.t.Helper()
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	dialector := sqlite.Open("file:" + filepath.ToSlash(filepath.Join(p.dir, "db", "x-ui.db")) + "?mode=" + mode + "&_busy_timeout=1500")
	if p.pgDSN != "" {
		dsn := p.pgDSN
		if readOnly {
			if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
				q := u.Query()
				q.Set("default_transaction_read_only", "on")
				u.RawQuery = q.Encode()
				dsn = u.String()
			} else {
				dsn += " default_transaction_read_only=on"
			}
		}
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{})
	if err != nil {
		p.t.Fatalf("open %s fixture database: %v", p.name, err)
	}
	conn, err := db.DB()
	if err != nil {
		p.t.Fatal(err)
	}
	return db.WithContext(p.t.Context()), func() { _ = conn.Close() }
}

func setFixtureInboundSettings(p *panel, inboundID int, settings string) {
	p.t.Helper()
	db, closeDB := p.openDB(false)
	defer closeDB()
	if err := db.Exec("UPDATE inbounds SET settings = ? WHERE id = ?", settings, inboundID).Error; err != nil {
		p.t.Fatal(err)
	}
}
