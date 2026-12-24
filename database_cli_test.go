package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/op/go-logging"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func TestPostgresPendingRestoreRetriesBeforeServing(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL migration locks")
	}
	cleanup, err := testpg.IsolatePackage("pending_restore")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	logger.InitLogger(logging.ERROR)
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, filepath.Join(config.GetDBFolderPath(), "x-ui.db"))
	db := database.GetDB()
	lease, err := database.AcquireConfiguredMaintenance(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := db.Exec(`DELETE FROM settings WHERE key = ?`, pgmaintenance.EnabledSettingKey).Error; err != nil {
		t.Fatalf("clear automatic maintenance before pending restore: %v", err)
	}
	if err := db.Exec(`INSERT INTO settings(key, value) VALUES (?, 'true')`, pgmaintenance.EnabledSettingKey).Error; err != nil {
		t.Fatalf("enable automatic maintenance before pending restore: %v", err)
	}
	if err := lease.WithPostgresWork(db, database.MarkPostgresRestorePending); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	wait, cancel := context.WithTimeout(t.Context(), database.MaintenanceWait)
	defer cancel()
	if shared, err := database.AcquireConfiguredMaintenance(wait, false); !errors.Is(err, database.ErrPostgresRestorePending) {
		if shared != nil {
			_ = shared.Close()
		}
		t.Fatalf("another installation acquired shared access before repair: %v", err)
	}

	reader := db.Begin()
	defer reader.Rollback()
	if err := reader.Exec("LOCK TABLE inbounds IN ROW EXCLUSIVE MODE").Error; err != nil {
		t.Fatal(err)
	}
	lease, err = database.AcquireConfiguredMaintenance(wait, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.WithPostgresWork(db, recoverPendingPostgresRestore); err == nil {
		t.Fatal("startup recovery succeeded while another session blocked migration")
	}
	if pending, err := database.PostgresRestorePending(db); err != nil || !pending {
		t.Fatalf("pending state after failure = %t, %v", pending, err)
	}

	if err := reader.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err := lease.InitDB(config.GetDBPath(), recoverPendingPostgresRestore); err != nil {
		t.Fatal(err)
	}
	if pending, err := database.PostgresRestorePending(database.GetDB()); err != nil || pending {
		t.Fatalf("pending state after successful recovery = %t, %v", pending, err)
	}
	var maintenanceEnabled string
	if err := database.GetDB().Raw(`SELECT value FROM settings WHERE key = ?`, pgmaintenance.EnabledSettingKey).Scan(&maintenanceEnabled).Error; err != nil {
		t.Fatal(err)
	}
	if maintenanceEnabled != "false" {
		t.Fatalf("automatic maintenance after pending restore recovery = %q, want false", maintenanceEnabled)
	}
	if err := lease.SetExclusive(wait, false); err != nil {
		t.Fatalf("cannot resume runtime after repair: %v", err)
	}
}

func testCompactionMarker(t *testing.T, dsn string) *pgmaintenance.Marker {
	t.Helper()
	t.Setenv(pgmaintenance.StateDirEnv, t.TempDir())
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	enrolled := pgmaintenance.Enrollment{
		Host: cfg.Host, Port: int(cfg.Port), Database: cfg.Database, RelationOID: 2,
		PgRepackVersion: "1.5.3", PgstattupleVersion: "1.5",
	}
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if err := conn.QueryRow(t.Context(), `SELECT system_identifier::text,
		(SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database())
		FROM pg_catalog.pg_control_system()`).Scan(&enrolled.SystemIdentifier, &enrolled.DatabaseOID); err != nil {
		t.Fatal(err)
	}
	lockKey := sha256.Sum256([]byte(enrolled.Host + "\x00" + strconv.Itoa(enrolled.Port) + "\x00" + enrolled.Database))
	lockPath := filepath.Join(pgmaintenance.StateDir(), fmt.Sprintf("operations-%x.lock", lockKey))
	if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := pgmaintenance.WriteEnrollment(pgmaintenance.EnrollmentPath(), enrolled); err != nil {
		t.Fatal(err)
	}
	marker, err := pgmaintenance.BeginMarker(pgmaintenance.CompactionMarkerPath(), "compaction", "fixture", pgmaintenance.TargetKey(enrolled))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = marker.Complete() })
	return marker
}

func TestMigrateDatabaseFileRefusesUnresolvedCompactionMarker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("host file locks require Unix")
	}
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL migration locks")
	}
	source := filepath.Join(t.TempDir(), "source.db")
	if !t.Run("prepare SQLite source", func(t *testing.T) {
		t.Setenv("XUI_DB_TYPE", "sqlite")
		dbtest.InitDB(t, source)
	}) {
		t.FailNow()
	}
	cleanup, err := testpg.IsolatePackage("migration_compaction")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	dsn := config.GetDBDSN()
	target, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close(context.Background())
	if _, err := target.Exec(t.Context(), `CREATE TABLE settings (id bigint PRIMARY KEY, key text NOT NULL, value text NOT NULL);
		INSERT INTO settings VALUES (1, 'remarkTemplate', 'destination sentinel')`); err != nil {
		t.Fatal(err)
	}
	marker := testCompactionMarker(t, dsn)
	if err := marker.Abandon(); err != nil {
		t.Fatal(err)
	}
	if err := migrateDatabaseFile(source, dsn); !errors.Is(err, pgmaintenance.ErrMaintenanceActive) {
		t.Fatalf("migration with compaction marker error = %v, want maintenance refusal", err)
	}
	var value string
	var usersCreated bool
	if err := target.QueryRow(t.Context(), `SELECT value, to_regclass('users') IS NOT NULL
		FROM settings WHERE id = 1 AND key = 'remarkTemplate'`).Scan(&value, &usersCreated); err != nil {
		t.Fatal(err)
	}
	if value != "destination sentinel" || usersCreated {
		t.Fatalf("blocked migration changed the destination: setting=%q users table exists=%t", value, usersCreated)
	}
}

func TestSQLiteStartupIgnoresPostgresCompactionMarker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("host file locks require Unix")
	}
	t.Setenv(pgmaintenance.StateDirEnv, t.TempDir())
	marker, err := pgmaintenance.BeginMarker(pgmaintenance.CompactionMarkerPath(), "compaction", "fixture", "1:1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = marker.Complete() })
	if err := marker.Abandon(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_DB_TYPE", "sqlite")
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	lease, err := openPanelDatabaseForStartup(func(*gorm.DB) error { return nil })
	if err != nil {
		t.Fatalf("unrelated SQLite startup blocked: %v", err)
	}
	defer closePanelDatabase(lease)
	if marker := pgmaintenance.InspectMarker(pgmaintenance.CompactionMarkerPath()); marker.State != pgmaintenance.MarkerStale {
		t.Fatalf("SQLite startup changed the PostgreSQL marker: %v", marker.State)
	}
}

func TestPostgresPanelStartupWaitsForCompactionLease(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL migration locks")
	}
	cleanup, err := testpg.IsolatePackage("startup_compaction")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	logger.InitLogger(logging.ERROR)
	marker := testCompactionMarker(t, config.GetDBDSN())
	dsn, err := url.Parse(config.GetDBDSN())
	if err != nil {
		t.Fatal(err)
	}
	if dsn.Hostname() == "127.0.0.1" {
		dsn.Host = net.JoinHostPort("localhost", dsn.Port())
		t.Setenv("XUI_DB_DSN", dsn.String())
	}
	oldWait, oldRetry := startupMaintenanceWait, startupMaintenanceRetry
	startupMaintenanceWait, startupMaintenanceRetry = 20*time.Second, time.Second
	t.Cleanup(func() {
		startupMaintenanceWait, startupMaintenanceRetry = oldWait, oldRetry
	})
	holder, err := database.AcquirePostgresCoordination(context.Background(), config.GetDBDSN(), true)
	if err != nil {
		t.Fatalf("hold compaction coordination: %v", err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(6500 * time.Millisecond)
		_ = holder.Close()
		_ = marker.Complete()
		close(released)
	}()
	t.Cleanup(func() {
		select {
		case <-released:
		default:
			_ = holder.Close()
			<-released
		}
	})
	started := time.Now()
	lease, err := openPanelDatabaseForStartup(func(*gorm.DB) error { return nil })
	if err != nil {
		t.Fatalf("startup while compaction active: %v", err)
	}
	defer closePanelDatabase(lease)
	if elapsed := time.Since(started); elapsed < 5*time.Second {
		t.Fatalf("startup returned after %v, want wait past 5s compaction lease", elapsed)
	}
	if err := lease.SetExclusive(context.Background(), false); err != nil {
		t.Fatalf("runtime lease after startup wait: %v", err)
	}
}

// A CLI command beside a running panel is not a failed lock: it must report
// the shared access it falls back to, never `acquired=false`.
func TestCLIBesideRunningPanelLogsSharedAccess(t *testing.T) {
	t.Setenv("XUI_DB_TYPE", "sqlite")
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, config.GetDBPath())
	runningPanel, err := database.AcquireConfiguredMaintenance(t.Context(), false)
	if err != nil {
		t.Fatalf("hold the panel's runtime lease: %v", err)
	}
	defer runningPanel.Close()

	var logged bytes.Buffer
	output, flags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(output)
		log.SetFlags(flags)
	})

	if err := withCLIWorkingDatabase(func() error { return nil }); err != nil {
		t.Fatalf("CLI command beside a running panel: %v", err)
	}
	want := fmt.Sprintf("database maintenance: pid=%d database is in use by another process (normally the running panel); using shared access\n", os.Getpid())
	if got := logged.String(); got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}
