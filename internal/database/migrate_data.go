package database

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// migrationModels is the FK-aware order in which tables are created and copied
// during `x-ui migrate-db --dsn` (SQLite → PostgreSQL data migration) and in
// related tests.
//
// Important: When adding a new top-level model (like OutboundSubscription),
// you must add it here **in addition to** allModels() in internal/database/db.go;
// TestMigrationModelsMatchPanelModels fails when the two lists drift apart.
// This list is used for:
//   - Creating the destination schema during cross-DB migration
//   - Truncating tables
//   - Copying data row-by-row
//   - Resyncing Postgres sequences after bulk insert
//
// DumpSQLite / RestoreSQLite are schema-introspective (they read sqlite_master)
// so they do not need manual updates.
func migrationModels() []any {
	return []any{
		&model.User{},
		&model.Setting{},
		&model.HistoryOfSeeders{},
		&model.Node{},
		&model.ApiToken{},
		&model.Inbound{},
		&xray.ClientTraffic{},
		&model.OutboundTraffics{},
		&model.InboundClientIps{},
		&model.ClientRecord{},
		&model.ClientInbound{},
		&model.ClientHwid{},
		&model.ClientExternalLink{},
		&model.ClientGroup{},
		&model.HostGroupClientGroup{},
		&model.InboundFallback{},
		&model.Host{},
		&model.HostTombstone{},
		&model.NodeClientTraffic{},
		&model.NodeClientIp{},
		&model.ClientGlobalTraffic{},
		&model.NodePendingReset{},
		&model.NodePendingClientDelete{},
		&model.NodeClientReplica{},
		&model.NodePendingReplicaRetirement{},
		&model.NodeRosterRemoval{},
		&model.NodeInboundBase{},
		&model.NodeClientSwitch{},
		&model.NodePendingInboundDelete{},
		&model.NodeInboundLink{},
		&model.NodePendingInboundReset{},
		&model.NodePendingDepletion{},
		&model.OutboundSubscription{},
		&model.HappProfileSubscription{},
		&model.HappWhitelistProfile{},
		&model.ClientWhitelistProfile{},
		&model.SubBalancer{},
		&model.TuicTrafficReceipt{},
		&model.XrayTrafficReceipt{},
		&model.ClientTrafficWindow{},
		&model.ClientChangeLog{},
		&model.InboundMoveJob{},
		&model.InboundMoveCheckpoint{},
		&model.InboundMoveParticipant{},
		&model.InboundMoveParticipantAction{},
		&model.InboundMovePeer{},
		&model.MasterRouting{},
	}
}

// MigrateData copies every row from the configured SQLite file at srcPath into
// a fresh PostgreSQL database described by dstDSN. The destination tables are
// (re)created with AutoMigrate; truncate and copy then run in one transaction,
// so a failed migration leaves the destination data unchanged. Source data is
// left untouched.
func MigrateData(srcPath, dstDSN string) error {
	ctx, cancel := context.WithTimeout(context.Background(), MaintenanceWait)
	defer cancel()
	lease, err := AcquirePostgresMaintenance(ctx, dstDSN, true)
	if err != nil {
		return err
	}
	defer lease.Close()
	return lease.MigrateData(srcPath, dstDSN)
}

// MigrateData copies into PostgreSQL while the destination connection holds an execution fence.
func (l *MaintenanceLease) MigrateData(srcPath, dstDSN string) error {
	return l.migrateData(srcPath, dstDSN, false)
}

// RestoreSQLiteData copies into a target already marked for restore recovery.
func (l *MaintenanceLease) RestoreSQLiteData(srcPath, dstDSN string) error {
	return l.migrateData(srcPath, dstDSN, true)
}

func (l *MaintenanceLease) migrateData(srcPath, dstDSN string, restoring bool) error {
	if _, err := os.Stat(srcPath); err != nil {
		return fmt.Errorf("source sqlite not found at %s: %w", srcPath, err)
	}
	if dstDSN == "" {
		return errors.New("destination DSN is required")
	}

	if err := os.MkdirAll(filepath.Dir(srcPath), 0o755); err != nil {
		return err
	}

	srcDSN := srcPath + "?_journal_mode=WAL&_busy_timeout=10000"
	src, err := gorm.Open(sqlite.Open(srcDSN), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return fmt.Errorf("open sqlite source: %w", err)
	}
	srcSQL, err := src.DB()
	if err != nil {
		return err
	}
	defer srcSQL.Close()

	dst, err := gorm.Open(postgres.Open(dstDSN), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return fmt.Errorf("open postgres destination: %w", err)
	}
	dstSQL, err := dst.DB()
	if err != nil {
		return err
	}
	defer dstSQL.Close()
	dstSQL.SetConnMaxLifetime(time.Hour)

	return l.WithPostgresWork(dst, func(conn *gorm.DB) error {
		pending, err := PendingPostgresRestoreForSchema(conn)
		if err != nil {
			return err
		}
		if pending && !restoring {
			return ErrPostgresRestorePending
		}
		if restoring && !pending {
			return errors.New("PostgreSQL restore must be marked pending before copying data")
		}
		if err := copyMigrationData(src, conn); err != nil {
			return err
		}
		return conn.Model(&model.Setting{}).
			Where("key = ?", "postgresAutoMaintenanceEnabled").
			Assign(model.Setting{Value: "false"}).
			FirstOrCreate(&model.Setting{Key: "postgresAutoMaintenanceEnabled"}).Error
	})
}

func copyMigrationData(src, dst *gorm.DB) error {
	log.Println("Creating destination schema...")
	if err := WithInboundSnapshotRevisionTriggerSuspended(dst, func(tx *gorm.DB) error {
		for _, m := range migrationModels() {
			if err := tx.AutoMigrate(m); err != nil {
				return fmt.Errorf("AutoMigrate %T: %w", m, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	unrecorded := readUnrecordedNodeWork(src)
	totalRows := 0
	txErr := dst.Transaction(func(tx *gorm.DB) error {
		// AutoMigrate re-creates the legacy client_traffics -> inbounds foreign key,
		// but the running panel drops it (see dropLegacyForeignKeys) and tolerates
		// client_traffics rows whose inbound was deleted. Drop it here too so copying
		// such orphaned rows can't fail with an fk_inbounds_client_stats violation.
		if err := tx.Exec("ALTER TABLE client_traffics DROP CONSTRAINT IF EXISTS fk_inbounds_client_stats").Error; err != nil {
			return fmt.Errorf("drop legacy foreign key: %w", err)
		}

		// Empty the destination tables before copying: a fresh PostgreSQL DB
		// already holds an auto-seeded admin (id=1) from any prior panel start,
		// so a plain INSERT with explicit ids would collide on users_pkey. Only
		// the panel's own tables are cleared, and a failure anywhere in this
		// transaction rolls the clear back with everything else.
		if err := truncatePostgresTables(tx, migrationModels()); err != nil {
			return fmt.Errorf("clear destination tables: %w", err)
		}

		for _, m := range migrationModels() {
			n, err := copyTable(src, tx, m)
			if err != nil {
				return fmt.Errorf("copy %T: %w", m, err)
			}
			totalRows += n
			log.Printf("  %-32s %d rows", reflect.TypeOf(m).Elem().Name(), n)
		}
		if err := unrecorded.mark(tx); err != nil {
			return fmt.Errorf("mark unrecorded node work: %w", err)
		}
		if err := installAndBackfillClientInboundIncarnations(tx); err != nil {
			return err
		}
		return restartInboundMoveSequence(tx)
	})
	if txErr != nil {
		return txErr
	}

	// setval is never rolled back by PostgreSQL, so sequences are resynced only
	// after the transaction has committed.
	if err := resetPostgresSequences(dst); err != nil {
		log.Printf("warning: failed to reset some postgres sequences: %v", err)
	}

	log.Printf("Migration complete: %d rows across %d tables.", totalRows, len(migrationModels()))
	log.Println("Set XUI_DB_TYPE=postgres and XUI_DB_DSN=... in /etc/default/x-ui, then restart x-ui.")
	return nil
}

// ALTER SEQUENCE RESTART is transactional in PostgreSQL. The copied history
// and its epoch floor must become visible together.
func restartInboundMoveSequence(tx *gorm.DB) error {
	var statement string
	if err := tx.Raw(`
		SELECT format('ALTER SEQUENCE %s RESTART WITH %s', seq::regclass, next_epoch)
		FROM (SELECT pg_get_serial_sequence('inbound_move_jobs', 'id') AS seq,
		             COALESCE(MAX(id), 0) + 1 AS next_epoch FROM inbound_move_jobs) AS epoch
		WHERE seq IS NOT NULL`).Scan(&statement).Error; err != nil {
		return fmt.Errorf("read inbound move epoch sequence: %w", err)
	}
	if statement == "" {
		return errors.New("inbound move epoch sequence is missing")
	}
	if err := tx.Exec(statement).Error; err != nil {
		return fmt.Errorf("restart inbound move epoch sequence: %w", err)
	}
	return nil
}

// ExportPostgresToSQLite copies every row from the PostgreSQL database described
// by srcDSN into a fresh SQLite file at dstPath. It is the reverse of
// MigrateData and is used to hand a PostgreSQL-backed panel a portable .db file.
// dstPath is created/overwritten; the PostgreSQL source is left untouched.
func ExportPostgresToSQLite(srcDSN, dstPath string) error {
	if srcDSN == "" {
		return errors.New("source DSN is required")
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	// Start from an empty file so AutoMigrate creates the canonical schema.
	if err := os.Remove(dstPath); err != nil && !os.IsNotExist(err) {
		return err
	}

	src, err := gorm.Open(postgres.Open(srcDSN), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return fmt.Errorf("open postgres source: %w", err)
	}
	srcSQL, err := src.DB()
	if err != nil {
		return err
	}
	defer srcSQL.Close()

	// No WAL: keep all data in the main file so it is complete once closed.
	dst, err := gorm.Open(sqlite.Open(dstPath+"?_busy_timeout=10000"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return fmt.Errorf("open sqlite destination: %w", err)
	}
	dstSQL, err := dst.DB()
	if err != nil {
		return err
	}
	defer dstSQL.Close()

	return copyAllModels(src, dst)
}

// copyAllModels (re)creates the schema on dst and copies every migrated table
// from src to dst in FK-safe order. src/dst may be any gorm backend.
func copyAllModels(src, dst *gorm.DB) error {
	for _, m := range migrationModels() {
		if err := dst.AutoMigrate(m); err != nil {
			return fmt.Errorf("AutoMigrate %T: %w", m, err)
		}
	}
	for _, m := range migrationModels() {
		if _, err := copyTable(src, dst, m); err != nil {
			return fmt.Errorf("copy %T: %w", m, err)
		}
	}
	return initializeClientInboundIncarnations(dst)
}

func copyTable(src, dst *gorm.DB, mdl any) (int, error) {
	const batchSize = 500

	sliceType := reflect.SliceOf(reflect.PointerTo(reflect.TypeOf(mdl).Elem()))

	stmt := &gorm.Statement{DB: src}
	if err := stmt.Parse(mdl); err != nil {
		return 0, err
	}
	order := strings.Join(stmt.Schema.PrimaryFieldDBNames, ", ")
	table := stmt.Schema.Table
	switch mdl.(type) {
	case *model.NodePendingClientDelete, *model.NodeClientReplica, *model.NodePendingReplicaRetirement,
		*model.NodePendingDepletion, *model.InboundMoveJob, *model.InboundMoveCheckpoint,
		*model.InboundMoveParticipant, *model.InboundMoveParticipantAction, *model.InboundMovePeer,
		*model.NodeRosterRemoval, *model.NodePendingInboundDelete, *model.NodeInboundLink, *model.NodePendingInboundReset,
		*model.NodeInboundBase, *model.NodeClientSwitch, *model.HappProfileSubscription,
		*model.HappWhitelistProfile, *model.ClientWhitelistProfile:
		// Older backups can predate these tables; the destination starts empty.
		tables, err := src.Migrator().GetTables()
		if err != nil {
			return 0, err
		}
		if !slices.Contains(tables, table) {
			return 0, nil
		}
	}
	columns := stmt.Schema.DBNames

	ctx := context.Background()
	total := 0
	for offset := 0; ; offset += batchSize {
		batchPtr := reflect.New(sliceType)
		q := src.Model(mdl).Limit(batchSize).Offset(offset)
		if order != "" {
			q = q.Order(order)
		}
		if err := q.Find(batchPtr.Interface()).Error; err != nil {
			return total, err
		}
		slice := batchPtr.Elem()
		n := slice.Len()
		if n == 0 {
			break
		}

		rows := make([]map[string]any, n)
		for i := range n {
			rv := reflect.Indirect(slice.Index(i))
			row := make(map[string]any, len(columns))
			for _, name := range columns {
				value, _ := stmt.Schema.FieldsByDBName[name].ValueOf(ctx, rv)
				row[name] = value
			}
			rows[i] = row
		}

		if err := dst.Table(table).CreateInBatches(rows, 200).Error; err != nil {
			return total, err
		}
		total += n
		if n < batchSize {
			break
		}
	}
	return total, nil
}

// truncatePostgresTables empties every migrated table on dst in a single
// statement, resetting identity sequences. CASCADE covers the inbound/client
// foreign keys regardless of insertion order. Only the panel's own tables are
// touched, never the rest of the schema.
func truncatePostgresTables(dst *gorm.DB, models []any) error {
	tables := make([]string, 0, len(models))
	for _, m := range models {
		stmt := &gorm.Statement{DB: dst}
		if err := stmt.Parse(m); err != nil {
			return err
		}
		tables = append(tables, `"`+stmt.Schema.Table+`"`)
	}
	if len(tables) == 0 {
		return nil
	}
	log.Println("Clearing destination tables...")
	return dst.Exec("TRUNCATE TABLE " + strings.Join(tables, ", ") + " RESTART IDENTITY CASCADE").Error
}

// resetPostgresSequences advances each migrated table's id sequence past MAX(id),
// otherwise the next INSERT-without-id would clash with copied rows.
func resetPostgresSequences(dst *gorm.DB) error {
	return resyncPostgresSequences(dst, migrationModels())
}

// resyncPostgresSequences advances each model's id sequence up to MAX(id) without
// rewinding past deleted rows, bumping unused sequences on empty tables (#5665),
// or mistaking privilege-denied / recovery NULLs for uninitialized sequences.
func resyncPostgresSequences(db *gorm.DB, models []any) error {
	for _, m := range models {
		// The ownership sequence is repaired transactionally by migration.
		// A best-effort reset must not rewind it during startup or after copy.
		if _, ok := m.(*model.InboundMoveJob); ok {
			continue
		}
		t, ok := tableWithIdColumn(db, m)
		if !ok {
			continue
		}
		// t comes from the trusted model set parsed by GORM, not user input, so
		// interpolating it as an identifier is safe. We ignore errors per-table.
		// Match pg_catalog.pg_sequences' privilege gate (SELECT or USAGE) inside
		// CASE so pg_sequence_last_value is never invoked without read privilege
		// and an unreadable sequence is skipped instead of treated as unused.
		_ = db.Exec(
			`WITH seq AS (
				SELECT pg_get_serial_sequence(?, 'id')::regclass AS name
			),
			state AS (
				SELECT seq.name,
				       (SELECT MAX(id)::bigint FROM "`+t+`") AS max_id,
				       has_sequence_privilege(seq.name, 'SELECT, USAGE') AS can_read,
				       CASE
				           WHEN has_sequence_privilege(seq.name, 'SELECT, USAGE')
				           THEN pg_sequence_last_value(seq.name)
				           ELSE NULL::bigint
				       END AS last_val
				FROM seq
				WHERE seq.name IS NOT NULL
				  AND NOT pg_is_in_recovery()
				  AND has_sequence_privilege(seq.name, 'UPDATE')
			)
			SELECT setval(name, max_id, true)
			FROM state
			WHERE can_read
			  AND max_id IS NOT NULL
			  AND max_id >= 1
			  AND (last_val IS NULL OR max_id > last_val)`,
			t,
		).Error
	}
	return nil
}

// tableWithIdColumn resolves a model's table name when its GORM schema maps an
// auto-increment "id" column, skipping composite, text, and fixed primary keys.
func tableWithIdColumn(db *gorm.DB, m any) (string, bool) {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(m); err != nil {
		return "", false
	}
	if stmt.Schema == nil {
		return "", false
	}
	field := stmt.Schema.LookUpField("id")
	if field == nil || !field.AutoIncrement {
		return "", false
	}
	return stmt.Table, true
}

// PrepareSQLiteForMigration rejects SQLite files that are not a panel database
// before the caller causes any downtime, then AutoMigrates the panel schema
// onto the file so backups from older versions gain the newer tables and
// columns the row copy reads. Other data-level upgrades are not needed here:
// they run dialect-agnostically on the destination via InitDB after the import.
func PrepareSQLiteForMigration(dbPath string) error {
	gdb, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=10000"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return err
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()

	for _, table := range []string{"users", "settings", "inbounds"} {
		exists, err := sqliteTableExists(context.Background(), sqlDB, table)
		if err != nil {
			return fmt.Errorf("check required table %q: %w", table, err)
		}
		if !exists {
			return fmt.Errorf("not a 3x-ui panel database: required table %q is missing", table)
		}
	}
	unrecorded := readUnrecordedNodeWork(gdb)
	for _, m := range migrationModels() {
		if err := gdb.AutoMigrate(m); err != nil && !isIgnorableDuplicateColumnErr(gdb, err, m) {
			return fmt.Errorf("upgrade panel schema for %T: %w", m, err)
		}
	}
	// The file now has the tables, so InitDB can no longer tell that it predates them.
	if err := unrecorded.mark(gdb); err != nil {
		return fmt.Errorf("mark unrecorded node work: %w", err)
	}
	return nil
}
