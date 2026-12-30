package database

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/maskcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/util/streamcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"github.com/mattn/go-sqlite3"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

var (
	db                   *gorm.DB
	publishedDB          atomic.Pointer[gorm.DB]
	connectionGeneration atomic.Uint64
	restoreGeneration    atomic.Uint64
)

// ConnectionGeneration invalidates read histories when InitDB replaces the database pool.
func ConnectionGeneration() uint64 { return connectionGeneration.Load() }

// RestoreGeneration changes when a restore replaces the data. Unlike ConnectionGeneration it
// stays put when a failed restore reopens the original database.
func RestoreGeneration() uint64 { return restoreGeneration.Load() }

// MarkRestored records that a restore replaced the data.
func MarkRestored() { restoreGeneration.Add(1) }

var backupSQLiteTimeout = 2 * time.Minute

const (
	DialectSQLite   = "sqlite"
	DialectPostgres = "postgres"
)

func IsPostgres() bool {
	return config.GetDBKind() == DialectPostgres
}

func Dialect() string {
	db := GetDB()
	if db == nil {
		return ""
	}
	return db.Name()
}

const sqliteBackupDirPrefix = ".x-ui-backup-"

func allModels() []any {
	return []any{
		&model.User{},
		&model.Inbound{},
		&model.OutboundTraffics{},
		&model.Setting{},
		&model.InboundClientIps{},
		&xray.ClientTraffic{},
		&model.HistoryOfSeeders{},
		&model.Node{},
		&model.ApiToken{},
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

func migrateClientTrafficLastSubFetchColumn() error {
	migrator := db.Migrator()
	if !migrator.HasTable(&xray.ClientTraffic{}) || migrator.HasColumn(&xray.ClientTraffic{}, "last_sub_fetch") {
		return nil
	}
	return migrator.AddColumn(&xray.ClientTraffic{}, "LastSubFetch")
}

func migrateOutboundSubscriptionUserAgentColumn() error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.OutboundSubscription{}) || migrator.HasColumn(&model.OutboundSubscription{}, "user_agent") {
		return nil
	}
	return migrator.AddColumn(&model.OutboundSubscription{}, "UserAgent")
}

func migrateInboundExcludeFromSubColumn() error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.Inbound{}) || migrator.HasColumn(&model.Inbound{}, "exclude_from_sub") {
		return nil
	}
	return migrator.AddColumn(&model.Inbound{}, "ExcludeFromSub")
}

func migrateInboundPreserveClientTrafficColumn(tx *gorm.DB) error {
	migrator := tx.Migrator()
	if !migrator.HasTable(&model.Inbound{}) || migrator.HasColumn(&model.Inbound{}, "preserve_client_traffic") {
		return nil
	}
	return migrator.AddColumn(&model.Inbound{}, "PreserveClientTraffic")
}

// The column is NOT NULL with an empty default, so rows from before it hold no delivered baseline.
func migrateInboundNodeDeliveredFpColumn(tx *gorm.DB) error {
	migrator := tx.Migrator()
	if !migrator.HasTable(&model.Inbound{}) || migrator.HasColumn(&model.Inbound{}, "node_delivered_fp") {
		return nil
	}
	return migrator.AddColumn(&model.Inbound{}, "NodeDeliveredFp")
}

func migrateNodeClientTrafficDippedWhileFrozenColumn(tx *gorm.DB) error {
	migrator := tx.Migrator()
	if !migrator.HasTable(&model.NodeClientTraffic{}) || migrator.HasColumn(&model.NodeClientTraffic{}, "dipped_while_frozen") {
		return nil
	}
	return migrator.AddColumn(&model.NodeClientTraffic{}, "DippedWhileFrozen")
}

// migrateNodeCounterColumns adds what tells a node's counters that began a new period from ones that went on.
func migrateNodeCounterColumns(tx *gorm.DB) error {
	migrator := tx.Migrator()
	for _, added := range []struct {
		table  any
		fields []string
	}{
		{&model.NodeClientTraffic{}, []string{"ResetCount", "CounterEpoch"}},
		{&model.NodePendingReset{}, []string{"AfterRenewal", "OnSchedule", "Missed", "NodeSeen", "NodeUp", "NodeDown", "NodeResetCount", "NodeCounterEpoch"}},
		{&model.NodePendingInboundReset{}, []string{"Missed"}},
		{&xray.ClientTraffic{}, []string{"CounterEpoch"}},
		{&model.Inbound{}, []string{"CounterEpoch", "NodeCounterUp", "NodeCounterDown", "NodeCounterEpoch"}},
	} {
		if !migrator.HasTable(added.table) {
			continue
		}
		for _, field := range added.fields {
			if migrator.HasColumn(added.table, field) {
				continue
			}
			if err := migrator.AddColumn(added.table, field); err != nil {
				return err
			}
		}
	}
	// Rows copied out of an older database carry a 0, which says that this panel does not count epochs.
	for _, table := range []string{"client_traffics", "inbounds"} {
		if !migrator.HasTable(table) {
			continue
		}
		if err := tx.Exec("UPDATE " + table + " SET counter_epoch = 1 WHERE counter_epoch = 0").Error; err != nil {
			return err
		}
	}
	return nil
}

// restartNodeCountersAfterAnOlderBuild has the usage of a node counted as after a first upgrade once a build
// that keeps no counter epochs has counted it: from the epochs left here, what it added would be added again.
func restartNodeCountersAfterAnOlderBuild(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		older := "last_heartbeat > last_probe_at"
		polled := func() *gorm.DB { return tx.Model(&model.Node{}).Select("id").Where(older) }
		if err := tx.Model(&model.NodeClientTraffic{}).Where("node_id IN (?)", polled()).UpdateColumn("counter_epoch", 0).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.Inbound{}).Where("node_id IN (?)", polled()).UpdateColumn("node_counter_epoch", 0).Error; err != nil {
			return err
		}
		return tx.Model(&model.Node{}).Where(older).UpdateColumn("last_probe_at", gorm.Expr("last_heartbeat")).Error
	})
}

// Deletions queued before the column carry only the record identity.
func migrateNodePendingClientDeleteNodeIdentitiesColumn(tx *gorm.DB) error {
	migrator := tx.Migrator()
	if !migrator.HasTable(&model.NodePendingClientDelete{}) || migrator.HasColumn(&model.NodePendingClientDelete{}, "node_identities") {
		return nil
	}
	return migrator.AddColumn(&model.NodePendingClientDelete{}, "NodeIdentities")
}

// Existing nodes start with NULL telemetry until their next successful heartbeat.
func migrateNodeTelemetryColumn(tx *gorm.DB) error {
	migrator := tx.Migrator()
	if !migrator.HasTable(&model.Node{}) || migrator.HasColumn(&model.Node{}, "telemetry") {
		return nil
	}
	return migrator.AddColumn(&model.Node{}, "Telemetry")
}

func migrateClientKeepAliveRangeColumn() error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.ClientRecord{}) || migrator.HasColumn(&model.ClientRecord{}, "wg_keep_alive_range") {
		return nil
	}
	return migrator.AddColumn(&model.ClientRecord{}, "KeepAliveRange")
}

func migrateClientInboundIncarnationColumn() error {
	migrator := db.Migrator()
	if !migrator.HasTable(&model.ClientInbound{}) || migrator.HasColumn(&model.ClientInbound{}, "incarnation") {
		return nil
	}
	// Repair legacy rows after the final model schema is in place.
	return migrator.AddColumn(&model.ClientInbound{}, "Incarnation")
}

func initModels() error {
	if err := dropSQLiteClientInboundOwnerGuard(); err != nil {
		return err
	}
	if err := dropSnapshotRevisionTriggers(db); err != nil {
		return err
	}
	if err := migrateClientKeepAliveRangeColumn(); err != nil {
		return err
	}
	if err := migrateClientTrafficLastSubFetchColumn(); err != nil {
		return err
	}
	if err := migrateOutboundSubscriptionUserAgentColumn(); err != nil {
		return err
	}
	if err := migrateInboundExcludeFromSubColumn(); err != nil {
		return err
	}
	if err := migrateInboundPreserveClientTrafficColumn(db); err != nil {
		return err
	}
	if err := migrateInboundNodeDeliveredFpColumn(db); err != nil {
		return err
	}
	if err := migrateNodeClientTrafficDippedWhileFrozenColumn(db); err != nil {
		return err
	}
	if err := migrateNodeCounterColumns(db); err != nil {
		return err
	}
	if err := migrateNodeTelemetryColumn(db); err != nil {
		return err
	}
	if err := migrateNodePendingClientDeleteNodeIdentitiesColumn(db); err != nil {
		return err
	}
	unrecorded := readUnrecordedNodeWork(db)
	models := allModels()
	for _, mdl := range models {
		if IsPostgres() && postgresModelSettled(mdl) {
			continue
		}
		if err := db.AutoMigrate(mdl); err != nil {
			if isIgnorableDuplicateColumnErr(db, err, mdl) {
				log.Printf("Ignoring duplicate column during auto migration for %T: %v", mdl, err)
				continue
			}
			log.Printf("Error auto migrating model: %v", err)
			return err
		}
	}
	if err := unrecorded.mark(db); err != nil {
		return err
	}
	if err := dropLegacyInboundPortUnique(); err != nil {
		return err
	}
	if err := migrateHostVerifyPeerCertByNameColumn(); err != nil {
		return err
	}
	if err := normalizeApiTokenCreatedAtSeconds(); err != nil {
		return err
	}
	if err := migrateApiTokenScopeAndExpiry(); err != nil {
		return err
	}
	if err := dropLegacyForeignKeys(); err != nil {
		return err
	}
	if err := pruneOrphanedClientInbounds(); err != nil {
		return err
	}
	if err := pruneNodeRemovals(); err != nil {
		return err
	}
	if err := pruneOrphanedHosts(); err != nil {
		return err
	}
	if err := pruneOrphanedFallbacks(); err != nil {
		return err
	}
	if err := normalizeInboundSubSortIndex(); err != nil {
		return err
	}
	if err := normalizeClientExternalLinkEnable(); err != nil {
		return err
	}
	if err := normalizeClientExternalLinkTimestamps(); err != nil {
		return err
	}
	if err := repairOverflowedTrafficCounters(); err != nil {
		return err
	}
	if err := dedupeInboundSettingsClients(); err != nil {
		return err
	}
	if err := migrateLegacySocksInboundsToMixed(); err != nil {
		return err
	}
	if err := migrateShadowsocksRemovedCiphers(); err != nil {
		return err
	}
	if err := migrateShadowsocks2022ChachaInbounds(); err != nil {
		return err
	}
	if err := repairShadowsocks2022ServerKeys(); err != nil {
		return err
	}
	if err := migrateVmessRemovedSecurities(); err != nil {
		return err
	}
	if err := migrateTgIDIndex(); err != nil {
		return err
	}
	if err := dropUnusedClientHwidIndexes(); err != nil {
		return err
	}
	if err := migrateClientTrafficResetColumns(); err != nil {
		return err
	}
	if err := migrateClientResetWeekdayColumns(); err != nil {
		return err
	}
	if err := migrateSyncOrphanColumns(); err != nil {
		return err
	}
	if err := migrateHappProfileApplyColumns(); err != nil {
		return err
	}
	if err := migrateClientEmailLowerIndex(); err != nil {
		return err
	}
	if err := migrateClientInboundReverseIndex(db); err != nil {
		return err
	}
	if err := dropNodePendingDepletionDueIndex(db); err != nil {
		return err
	}
	if IsPostgres() {
		if err := resyncPostgresSequences(db, models); err != nil {
			log.Printf("Error resyncing postgres sequences: %v", err)
			return err
		}
	}
	if err := restartNodeCountersAfterAnOlderBuild(db); err != nil {
		return err
	}
	if err := migrateClientInboundIncarnationColumn(); err != nil {
		return err
	}
	if err := initializeClientInboundIncarnations(db); err != nil {
		return err
	}
	if err := ensureClientInboundOwnerGuard(); err != nil {
		return err
	}
	if err := fillInboundClientPasswords(db); err != nil {
		return err
	}
	return migrateSnapshotRevisions(db)
}

func postgresModelSettled(mdl any) bool {
	migrator := db.Migrator()
	if !migrator.HasTable(mdl) {
		return false
	}
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(mdl); err != nil || stmt.Schema == nil {
		return false
	}
	for _, dbName := range stmt.Schema.DBNames {
		if !migrator.HasColumn(mdl, dbName) {
			return false
		}
	}
	for _, idx := range stmt.Schema.ParseIndexes() {
		if !migrator.HasIndex(mdl, idx.Name) {
			return false
		}
	}
	return true
}

func dropLegacyForeignKeys() error {
	if !IsPostgres() {
		return nil
	}
	if err := db.Exec("ALTER TABLE client_traffics DROP CONSTRAINT IF EXISTS fk_inbounds_client_stats").Error; err != nil {
		log.Printf("Error dropping legacy foreign key fk_inbounds_client_stats: %v", err)
		return err
	}
	return nil
}

type sqliteIndexListRow struct {
	Name    string `gorm:"column:name"`
	Unique  int    `gorm:"column:unique"`
	Origin  string `gorm:"column:origin"`
	Partial int    `gorm:"column:partial"`
}

func sqliteUniquePortIndexes() (autoIndexes, explicitIndexes []string, err error) {
	var list []sqliteIndexListRow
	if err = db.Raw(`PRAGMA index_list('inbounds')`).Scan(&list).Error; err != nil {
		return nil, nil, err
	}
	for _, idx := range list {
		if idx.Unique != 1 {
			continue
		}
		var cols []struct {
			Name string `gorm:"column:name"`
		}
		if err = db.Raw(`PRAGMA index_info("` + idx.Name + `")`).Scan(&cols).Error; err != nil {
			return nil, nil, err
		}
		if len(cols) != 1 || cols[0].Name != "port" {
			continue
		}
		if idx.Origin == "c" {
			explicitIndexes = append(explicitIndexes, idx.Name)
		} else {
			autoIndexes = append(autoIndexes, idx.Name)
		}
	}
	return autoIndexes, explicitIndexes, nil
}

// dropLegacyInboundPortUnique removes the pre-multi-node UNIQUE on inbounds.port,
// which AutoMigrate never drops and which blocks cross-node port reuse on old SQLite DBs.
func dropLegacyInboundPortUnique() error {
	if IsPostgres() {
		return nil
	}
	autoIndexes, explicitIndexes, err := sqliteUniquePortIndexes()
	if err != nil {
		return err
	}
	for _, name := range explicitIndexes {
		if err := db.Exec(`DROP INDEX IF EXISTS "` + name + `"`).Error; err != nil {
			return err
		}
	}
	if len(autoIndexes) == 0 {
		return nil
	}
	log.Printf("Rebuilding inbounds table to drop the legacy UNIQUE constraint on port")
	return rebuildInboundsWithoutInlineUniquePort()
}

func sqliteTableColumns(tx *gorm.DB, table string) ([]string, error) {
	var rows []struct {
		Name string `gorm:"column:name"`
	}
	if err := tx.Raw(`PRAGMA table_info("` + table + `")`).Scan(&rows).Error; err != nil {
		return nil, err
	}
	cols := make([]string, 0, len(rows))
	for _, r := range rows {
		cols = append(cols, r.Name)
	}
	return cols, nil
}

func rebuildInboundsWithoutInlineUniquePort() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var list []sqliteIndexListRow
		if err := tx.Raw(`PRAGMA index_list('inbounds')`).Scan(&list).Error; err != nil {
			return err
		}
		for _, idx := range list {
			if idx.Origin != "c" {
				continue
			}
			if err := tx.Exec(`DROP INDEX IF EXISTS "` + idx.Name + `"`).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec(`ALTER TABLE inbounds RENAME TO inbounds_legacy_rebuild`).Error; err != nil {
			return err
		}
		if err := tx.Migrator().CreateTable(&model.Inbound{}); err != nil {
			return err
		}
		newCols, err := sqliteTableColumns(tx, "inbounds")
		if err != nil {
			return err
		}
		oldCols, err := sqliteTableColumns(tx, "inbounds_legacy_rebuild")
		if err != nil {
			return err
		}
		oldSet := make(map[string]struct{}, len(oldCols))
		for _, c := range oldCols {
			oldSet[c] = struct{}{}
		}
		shared := make([]string, 0, len(newCols))
		for _, c := range newCols {
			if _, ok := oldSet[c]; ok {
				shared = append(shared, `"`+c+`"`)
			}
		}
		colList := strings.Join(shared, ", ")
		if err := tx.Exec(`INSERT INTO inbounds (` + colList + `) SELECT ` + colList + ` FROM inbounds_legacy_rebuild`).Error; err != nil {
			return err
		}
		return tx.Exec(`DROP TABLE inbounds_legacy_rebuild`).Error
	})
}

// AutoMigrate adds the columns; an older SQLite ALTER TABLE leaves them NULL,
// and a NULL traffic_reset fails every ClientRecord scan, not just the new query.
func migrateClientTrafficResetColumns() error {
	if db.Migrator().HasColumn(&model.ClientRecord{}, "traffic_reset") {
		if err := db.Exec("UPDATE clients SET traffic_reset = 'never' WHERE traffic_reset IS NULL").Error; err != nil {
			return err
		}
	}
	if db.Migrator().HasColumn(&model.ClientRecord{}, "traffic_reset_day") {
		if err := db.Exec("UPDATE clients SET traffic_reset_day = 1 WHERE traffic_reset_day IS NULL").Error; err != nil {
			return err
		}
	}
	return nil
}

// Existing clients keep weekly renewal disabled, including nullable columns
// left by an earlier ALTER TABLE; configured nonzero weekdays are preserved.
func migrateClientResetWeekdayColumns() error {
	for _, table := range []string{"clients", "client_traffics"} {
		if err := db.Table(table).Where("reset_weekday IS NULL").UpdateColumn("reset_weekday", 0).Error; err != nil {
			return err
		}
	}
	return nil
}

// Backfill the NULLs an older SQLite ALTER TABLE leaves behind. The partial
// index lets maintenance page marked clients without scanning active clients.
func migrateSyncOrphanColumns() error {
	if !db.Migrator().HasColumn(&model.ClientRecord{}, "sync_orphaned_at") {
		return nil
	}
	if err := db.Exec("UPDATE clients SET sync_orphaned_at = 0 WHERE sync_orphaned_at IS NULL").Error; err != nil {
		return err
	}
	if err := db.Exec("UPDATE clients SET sync_orphaned_by = 0 WHERE sync_orphaned_by IS NULL").Error; err != nil {
		return err
	}
	return db.Exec("CREATE INDEX IF NOT EXISTS idx_clients_sync_orphan_marked ON clients (id) WHERE sync_orphaned_at > 0").Error
}

// AutoMigrate adds the apply columns; an older SQLite ALTER TABLE leaves them
// NULL, and a NULL text/int scan fails every read of the source row.
func migrateHappProfileApplyColumns() error {
	if !db.Migrator().HasColumn(&model.HappProfileSubscription{}, "apply_state") {
		return nil
	}
	for column, value := range map[string]string{
		"apply_state":           "''",
		"whitelist_profile_ids": "''",
		"last_apply_error":      "''",
		"last_applied":          "0",
	} {
		if !db.Migrator().HasColumn(&model.HappProfileSubscription{}, column) {
			continue
		}
		if err := db.Exec("UPDATE happ_profile_subscriptions SET " + column + " = " + value + " WHERE " + column + " IS NULL").Error; err != nil {
			return err
		}
	}
	return nil
}

// The client identity checks match emails case-insensitively; without an
// expression index (which no GORM struct tag can declare) they seq-scan.
func migrateClientEmailLowerIndex() error {
	if db.Migrator().HasIndex(&model.ClientRecord{}, "idx_clients_email_lower") {
		return nil
	}
	return db.Exec("CREATE INDEX IF NOT EXISTS idx_clients_email_lower ON clients (LOWER(email))").Error
}

// PostgreSQL only: SQLite picks this covering index over clients.sub_id in subscription lookups.
func migrateClientInboundReverseIndex(conn *gorm.DB) error {
	const indexName = "idx_client_inbounds_inbound_client"
	if conn.Name() == DialectSQLite {
		return dropLegacySQLiteClientInboundReverseIndex(conn, indexName)
	}
	if conn.Name() != DialectPostgres || conn.Migrator().HasIndex(&model.ClientInbound{}, indexName) {
		return nil
	}
	return conn.Exec("CREATE INDEX IF NOT EXISTS " + indexName + " ON client_inbounds (inbound_id, client_id)").Error
}

// Drop idx_depletion_due so last_attempt_at updates use PostgreSQL HOT updates (#7659).
func dropNodePendingDepletionDueIndex(conn *gorm.DB) error {
	if !conn.Migrator().HasIndex(&model.NodePendingDepletion{}, "idx_depletion_due") {
		return nil
	}
	return conn.Migrator().DropIndex(&model.NodePendingDepletion{}, "idx_depletion_due")
}

func dropLegacySQLiteClientInboundReverseIndex(conn *gorm.DB, indexName string) error {
	var indexes []sqliteIndexListRow
	if err := conn.Raw(`PRAGMA index_list('client_inbounds')`).Scan(&indexes).Error; err != nil {
		return err
	}
	found := false
	for _, idx := range indexes {
		if idx.Name == indexName && idx.Unique == 0 && idx.Origin == "c" && idx.Partial == 0 {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	var cols []struct {
		Name string `gorm:"column:name"`
		Desc int    `gorm:"column:desc"`
		Coll string `gorm:"column:coll"`
	}
	if err := conn.Raw(`SELECT name, "desc", coll FROM pragma_index_xinfo(?) WHERE key = 1 ORDER BY seqno`, indexName).Scan(&cols).Error; err != nil {
		return err
	}
	if len(cols) != 2 ||
		cols[0].Name != "inbound_id" || cols[0].Desc != 0 || cols[0].Coll != "BINARY" ||
		cols[1].Name != "client_id" || cols[1].Desc != 0 || cols[1].Coll != "BINARY" {
		return nil
	}
	return conn.Exec(`DROP INDEX IF EXISTS ` + indexName).Error
}

func migrateHostVerifyPeerCertByNameColumn() error {
	if !db.Migrator().HasColumn(&model.Host{}, "verify_peer_cert_by_name") {
		return nil
	}
	if IsPostgres() {

		var dataType string
		if err := db.Raw(
			`SELECT data_type FROM information_schema.columns WHERE table_name = 'hosts' AND column_name = 'verify_peer_cert_by_name'`,
		).Scan(&dataType).Error; err != nil {
			return err
		}
		if dataType != "boolean" {
			return nil
		}
		if err := db.Exec(`ALTER TABLE hosts ALTER COLUMN verify_peer_cert_by_name DROP DEFAULT`).Error; err != nil {
			return err
		}
		return db.Exec(`ALTER TABLE hosts ALTER COLUMN verify_peer_cert_by_name TYPE text USING ''`).Error
	}

	return db.Exec(`UPDATE hosts SET verify_peer_cert_by_name = '' WHERE verify_peer_cert_by_name IS NULL OR typeof(verify_peer_cert_by_name) <> 'text'`).Error
}

// mihomo_x25519 was saved but ignored until it began dropping ML-KEM, so rows set
// back then are cleared once rather than silently changing their subscriptions.
func resetPreexistingMihomoX25519() error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Host{}).Where("mihomo_x25519 = ?", true).Update("mihomo_x25519", false).Error; err != nil {
			return err
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "HostMihomoX25519Reset"}).Error
	})
}

// AutoMigrate casts the boolean-era column to text before the migration above runs,
// so a saved false/true reads back as the cert name "0"/"false"/"1"/"true".
func blankLegacyBoolVerifyPeerCertByName() error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Host{}).
			Where("verify_peer_cert_by_name IN ?", []string{"0", "1", "false", "true"}).
			Update("verify_peer_cert_by_name", "").Error; err != nil {
			return err
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "HostVerifyPeerCertByNameBoolFix"}).Error
	})
}

func seedHostsFromExternalProxy() error {
	var history []string
	if err := db.Model(&model.HistoryOfSeeders{}).Pluck("seeder_name", &history).Error; err != nil {
		return err
	}
	if slices.Contains(history, "HostsFromExternalProxy") {
		return nil
	}

	var inbounds []model.Inbound
	if err := db.Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, inbound := range inbounds {
			if _, err := CreateHostsFromExternalProxy(tx, inbound.Id, inbound.StreamSettings); err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "HostsFromExternalProxy"}).Error
	})
}

func seedMtprotoCustomShareAddrToHosts() error {
	const seederName = "MtprotoCustomShareAddrToHosts"
	var count int64
	if err := db.Model(&model.HistoryOfSeeders{}).Where("seeder_name = ?", seederName).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	return db.Transaction(func(tx *gorm.DB) error {
		var inbounds []model.Inbound
		if err := tx.Where("protocol = ? AND TRIM(COALESCE(share_addr_strategy, '')) = ?", string(model.MTProto), "custom").Find(&inbounds).Error; err != nil {
			return err
		}
		for _, inbound := range inbounds {
			if err := CreateHostFromMtprotoCustomShareAddr(tx, inbound.Id, inbound.ShareAddr); err != nil {
				return err
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Updates(map[string]any{
				"share_addr_strategy": "listen",
				"share_addr":          "",
			}).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: seederName}).Error
	})
}

func CreateHostFromMtprotoCustomShareAddr(tx *gorm.DB, inboundId int, rawAddress string) error {
	address := strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(rawAddress), "]"), "[")
	if address == "" {
		return nil
	}
	var sameAddress []model.Host
	if err := tx.Where("inbound_id = ? AND address = ? AND is_disabled = ?", inboundId, address, false).
		Find(&sameAddress).Error; err != nil {
		return err
	}
	for _, host := range sameAddress {
		if !slices.Contains(host.ExcludeFromSubTypes, "raw") {
			return nil
		}
	}
	return tx.Create(&model.Host{
		GroupId: random.NumLower(16), InboundId: inboundId,
		Remark: address, Address: address, Security: "same",
	}).Error
}

func seedWireguardPeersToClients() error {
	var history []string
	if err := db.Model(&model.HistoryOfSeeders{}).Pluck("seeder_name", &history).Error; err != nil {
		return err
	}
	if slices.Contains(history, "WireguardPeersToClients") {
		return nil
	}

	var inbounds []model.Inbound
	if err := db.Where("protocol = ?", string(model.WireGuard)).Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		usedEmails := map[string]struct{}{}
		var existingEmails []string
		if err := tx.Model(&model.ClientRecord{}).Pluck("email", &existingEmails).Error; err != nil {
			return err
		}
		for _, e := range existingEmails {
			usedEmails[e] = struct{}{}
		}

		for _, inbound := range inbounds {
			if strings.TrimSpace(inbound.Settings) == "" {
				continue
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
				log.Printf("WireguardPeersToClients: skip inbound %d (invalid settings json): %v", inbound.Id, err)
				continue
			}
			peers, ok := settings["peers"].([]any)
			if !ok || len(peers) == 0 {
				continue
			}

			var linkCount int64
			if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ?", inbound.Id).Count(&linkCount).Error; err != nil {
				return err
			}
			if linkCount > 0 {
				continue
			}

			clientObjs := make([]any, 0, len(peers))
			for i, raw := range peers {
				obj, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				email := wireguardPeerEmail(inbound.Remark, obj, i, usedEmails)
				usedEmails[email] = struct{}{}
				obj["email"] = email
				if sub, _ := obj["subId"].(string); strings.TrimSpace(sub) == "" {
					obj["subId"] = random.NumLower(16)
				}
				if _, ok := obj["enable"]; !ok {
					obj["enable"] = true
				}

				blob, err := json.Marshal(obj)
				if err != nil {
					continue
				}
				var c model.Client
				if err := json.Unmarshal(blob, &c); err != nil {
					log.Printf("WireguardPeersToClients: skip peer in inbound %d: %v", inbound.Id, err)
					continue
				}
				c.Email = email

				incoming := c.ToRecord()
				var row model.ClientRecord
				err = tx.Where("email = ?", email).First(&row).Error
				if errors.Is(err, gorm.ErrRecordNotFound) {
					if err := tx.Create(incoming).Error; err != nil {
						return err
					}
					row = *incoming
				} else if err != nil {
					return err
				} else {
					model.MergeClientRecord(&row, incoming)
					if err := tx.Save(&row).Error; err != nil {
						return err
					}
				}

				link := model.ClientInbound{ClientId: row.Id, InboundId: inbound.Id}
				if err := tx.Where("client_id = ? AND inbound_id = ?", row.Id, inbound.Id).
					FirstOrCreate(&link).Error; err != nil {
					return err
				}

				clientObjs = append(clientObjs, obj)
			}

			delete(settings, "peers")
			settings["clients"] = clientObjs
			newSettings, err := json.Marshal(settings)
			if err != nil {
				return err
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
				Update("settings", string(newSettings)).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "WireguardPeersToClients"}).Error
	})
}

func wireguardPeerEmail(remark string, peer map[string]any, index int, used map[string]struct{}) string {
	base := strings.TrimSpace(remark)
	if base == "" {
		base = "wg"
	}
	suffix := strconv.Itoa(index + 1)
	if c, ok := peer["comment"].(string); ok && strings.TrimSpace(c) != "" {
		suffix = strings.TrimSpace(c)
	}
	email := strings.ReplaceAll(base+"-"+suffix, " ", "-")
	candidate := email
	for n := 2; ; n++ {
		if _, taken := used[candidate]; !taken {
			return candidate
		}
		candidate = email + "-" + strconv.Itoa(n)
	}
}

// seedMtprotoSecretsToClients converts each legacy single-secret mtproto inbound
// into a one-client inbound so MTProto joins the shared multi-client model: the
// inbound-level secret becomes the first client's FakeTLS secret, and a
// ClientRecord + client_inbounds link are created so per-client traffic, limits,
// and share links work exactly like every other protocol. One-time, self-gated
// on the "MtprotoSecretsToClients" seeder row. Mirrors seedWireguardPeersToClients.
func seedMtprotoSecretsToClients() error {
	var history []string
	if err := db.Model(&model.HistoryOfSeeders{}).Pluck("seeder_name", &history).Error; err != nil {
		return err
	}
	if slices.Contains(history, "MtprotoSecretsToClients") {
		return nil
	}

	var inbounds []model.Inbound
	if err := db.Where("protocol = ?", string(model.MTProto)).Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		usedEmails := map[string]struct{}{}
		var existingEmails []string
		if err := tx.Model(&model.ClientRecord{}).Pluck("email", &existingEmails).Error; err != nil {
			return err
		}
		for _, e := range existingEmails {
			usedEmails[e] = struct{}{}
		}

		for _, inbound := range inbounds {
			if strings.TrimSpace(inbound.Settings) == "" {
				continue
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
				log.Printf("MtprotoSecretsToClients: skip inbound %d (invalid settings json): %v", inbound.Id, err)
				continue
			}
			if clients, ok := settings["clients"].([]any); ok && len(clients) > 0 {
				continue
			}

			var linkCount int64
			if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ?", inbound.Id).Count(&linkCount).Error; err != nil {
				return err
			}
			if linkCount > 0 {
				continue
			}

			secret, _ := settings["secret"].(string)
			secret = strings.TrimSpace(secret)
			if secret == "" {
				domain, _ := settings["fakeTlsDomain"].(string)
				secret = model.GenerateFakeTLSSecret(strings.TrimSpace(domain))
			}

			email := mtprotoInboundClientEmail(inbound.Remark, usedEmails)
			usedEmails[email] = struct{}{}

			obj := map[string]any{
				"email":  email,
				"secret": secret,
				"enable": true,
				"subId":  random.NumLower(16),
			}
			c := model.Client{Email: email, Secret: secret, Enable: true, SubID: obj["subId"].(string)}

			incoming := c.ToRecord()
			var row model.ClientRecord
			err := tx.Where("email = ?", email).First(&row).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				if err := tx.Create(incoming).Error; err != nil {
					return err
				}
				row = *incoming
			} else if err != nil {
				return err
			} else {
				model.MergeClientRecord(&row, incoming)
				if err := tx.Save(&row).Error; err != nil {
					return err
				}
			}

			link := model.ClientInbound{ClientId: row.Id, InboundId: inbound.Id}
			if err := tx.Where("client_id = ? AND inbound_id = ?", row.Id, inbound.Id).
				FirstOrCreate(&link).Error; err != nil {
				return err
			}

			delete(settings, "secret")
			settings["clients"] = []any{obj}
			newSettings, err := json.Marshal(settings)
			if err != nil {
				return err
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
				Update("settings", string(newSettings)).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "MtprotoSecretsToClients"}).Error
	})
}

// stripMtprotoInboundSecrets removes the vestigial inbound-level `secret` from
// every mtproto inbound. seedMtprotoSecretsToClients already drops it while
// converting legacy single-secret inbounds, but inbounds that already had clients
// kept the dead field, and the old HealMtprotoSecret regenerated it on every
// save. mtg and every share link read only per-client secrets, so the
// inbound-level value is dead data that once leaked into stale, unusable links.
// One-time, self-gated on the "StripMtprotoInboundSecrets" seeder row.
func stripMtprotoInboundSecrets() error {
	var history []string
	if err := db.Model(&model.HistoryOfSeeders{}).Pluck("seeder_name", &history).Error; err != nil {
		return err
	}
	if slices.Contains(history, "StripMtprotoInboundSecrets") {
		return nil
	}

	var inbounds []model.Inbound
	if err := db.Where("protocol = ?", string(model.MTProto)).Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, inbound := range inbounds {
			stripped, ok := model.StripMtprotoInboundSecret(inbound.Settings)
			if !ok {
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
				Update("settings", stripped).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "StripMtprotoInboundSecrets"}).Error
	})
}

// mtprotoInboundClientEmail derives a stable, unique client email for a migrated
// mtproto inbound from its remark.
func mtprotoInboundClientEmail(remark string, used map[string]struct{}) string {
	base := strings.TrimSpace(remark)
	if base == "" {
		base = "mtproto"
	}
	email := strings.ReplaceAll(base, " ", "-")
	candidate := email
	for n := 2; ; n++ {
		if _, taken := used[candidate]; !taken {
			return candidate
		}
		candidate = email + "-" + strconv.Itoa(n)
	}
}

// CreateHostsFromExternalProxy parses a legacy streamSettings.externalProxy array
// and inserts one Host row per entry on tx, returning the number of rows created.
// It is the shared core of both the one-time seedHostsFromExternalProxy startup
// migration and the inbound-import path: an inbound exported from a build that
// predated the hosts table carries its external proxies inline in
// streamSettings.externalProxy, and the startup migration is gated off after its
// first run, so a freshly imported inbound must be converted here instead. Blank
// or malformed streamSettings, or one without externalProxy entries, is a no-op.
func CreateHostsFromExternalProxy(tx *gorm.DB, inboundId int, streamSettings string) (int, error) {
	imports, _ := externalProxyHosts(inboundId, streamSettings)
	created := 0
	for _, host := range imports {
		if err := tx.Create(host).Error; err != nil {
			return created, err
		}
		created++
	}
	return created, nil
}

// SyncHostsFromExternalProxy carries the entries an inbound update changed onto the hosts
// still exactly as imported; a stream without the externalProxy key leaves hosts alone.
func SyncHostsFromExternalProxy(tx *gorm.DB, inboundId int, oldStreamSettings, newStreamSettings string) error {
	newImports, listed := externalProxyHosts(inboundId, newStreamSettings)
	if !listed {
		return nil
	}
	oldImports, _ := externalProxyHosts(inboundId, oldStreamSettings)
	gone, added := changedImports(oldImports, newImports)
	if len(gone) == 0 && len(added) == 0 {
		return nil
	}
	untouched, err := untouchedImportedHosts(tx, inboundId, oldImports)
	if err != nil || untouched == nil {
		return err
	}
	for i, old := range gone {
		host := untouched[old]
		if host == nil {
			continue
		}
		if i >= len(added) {
			if _, err := DeleteHosts(tx, "id = ?", host.Id); err != nil {
				return err
			}
			continue
		}
		added[i].Id, added[i].GroupId, added[i].SortOrder, added[i].CreatedAt = host.Id, host.GroupId, host.SortOrder, host.CreatedAt
		if err := tx.Save(added[i]).Error; err != nil {
			return err
		}
	}
	for _, host := range added[min(len(gone), len(added)):] {
		if err := tx.Create(host).Error; err != nil {
			return err
		}
	}
	return nil
}

// changedImports drops the entries both lists share and returns, in list order, the old
// positions that changed or went away and the new entries that changed or appeared.
func changedImports(oldImports, newImports []*model.Host) ([]int, []*model.Host) {
	kept := make([]bool, len(oldImports))
	var added []*model.Host
	for _, next := range newImports {
		match := -1
		for i, prev := range oldImports {
			if !kept[i] && sameImportedHost(prev, next) {
				match = i
				break
			}
		}
		if match < 0 {
			added = append(added, next)
			continue
		}
		kept[match] = true
	}
	var gone []int
	for i := range oldImports {
		if !kept[i] {
			gone = append(gone, i)
		}
	}
	return gone, added
}

// untouchedImportedHosts pairs each old import with a row still equal to it and alone in its
// group (nil where the admin edited, shared or deleted it); nil when no row qualifies.
func untouchedImportedHosts(tx *gorm.DB, inboundId int, imports []*model.Host) ([]*model.Host, error) {
	var stored []*model.Host
	if err := tx.Where("inbound_id = ?", inboundId).Order("sort_order asc, id asc").Find(&stored).Error; err != nil {
		return nil, err
	}
	paired := make([]*model.Host, len(imports))
	found := false
	for i, want := range imports {
		for _, host := range stored {
			if slices.Contains(paired, host) || !sameImportedHost(host, want) {
				continue
			}
			var groupRows int64
			if err := tx.Model(&model.Host{}).Where("group_id = ?", host.GroupId).Count(&groupRows).Error; err != nil {
				return nil, err
			}
			if groupRows == 1 {
				paired[i], found = host, true
				break
			}
		}
	}
	if !found {
		return nil, nil
	}
	return paired, nil
}

// externalProxyHosts maps each entry to the host an import creates; the bool reports whether
// the stream carries an externalProxy list at all, an empty one included.
func externalProxyHosts(inboundId int, streamSettings string) ([]*model.Host, bool) {
	if strings.TrimSpace(streamSettings) == "" {
		return nil, false
	}
	var stream map[string]any
	if err := json.Unmarshal([]byte(streamSettings), &stream); err != nil {
		return nil, false
	}
	eps, listed := stream["externalProxy"].([]any)
	var hosts []*model.Host
	for i, raw := range eps {
		if ep, ok := raw.(map[string]any); ok {
			hosts = append(hosts, externalProxyEntryToHost(inboundId, i, ep))
		}
	}
	return hosts, listed
}

// sameImportedHost compares every field but row identity and placement, so a host the
// admin changed in any way no longer counts as the import; empty lists match nil.
func sameImportedHost(a, b *model.Host) bool {
	return reflect.DeepEqual(importedHostFields(*a), importedHostFields(*b))
}

func importedHostFields(h model.Host) model.Host {
	h.Id, h.GroupId, h.SortOrder, h.CreatedAt, h.UpdatedAt = 0, "", 0, 0, 0
	for _, list := range []*[]string{&h.Tags, &h.Alpn, &h.PinnedPeerCertSha256, &h.ExcludeFromSubTypes, &h.NodeGuids} {
		if len(*list) == 0 {
			*list = nil
		}
	}
	return h
}

func externalProxyEntryToHost(inboundId, index int, ep map[string]any) *model.Host {
	security, _ := ep["forceTls"].(string)
	switch security {
	case "same", "tls", "none":
	default:
		security = "same"
	}
	dest, _ := ep["dest"].(string)
	port := 0
	if p, ok := ep["port"].(float64); ok {
		port = int(p)
	}
	remark, _ := ep["remark"].(string)
	if strings.TrimSpace(remark) == "" {
		remark = "imported " + strconv.Itoa(index+1)
	}
	remark = common.CutText(remark, 256)
	sni, _ := ep["sni"].(string)
	fingerprint, _ := ep["fingerprint"].(string)
	ech, _ := ep["echConfigList"].(string)
	return &model.Host{
		GroupId:              random.NumLower(16),
		InboundId:            inboundId,
		SortOrder:            index,
		Remark:               remark,
		Address:              dest,
		Port:                 port,
		Security:             security,
		Sni:                  sni,
		Snis:                 anyToNonEmptyStrings([]any{sni}),
		Fingerprint:          fingerprint,
		Alpn:                 anyToNonEmptyStrings(ep["alpn"]),
		PinnedPeerCertSha256: anyToNonEmptyStrings(ep["pinnedPeerCertSha256"]),
		EchConfigList:        ech,
		RandomCount:          1,
	}
}

func anyToNonEmptyStrings(v any) []string {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(t))
		for _, s := range t {
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func pruneOrphanedHosts() error {
	var pruned int64
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		pruned, err = DeleteHosts(tx, "inbound_id NOT IN (SELECT id FROM inbounds)")
		return err
	})
	if err != nil {
		log.Printf("Error pruning orphaned hosts rows: %v", err)
		return err
	}
	if pruned > 0 {
		log.Printf("Pruned %d orphaned hosts row(s)", pruned)
	}
	return nil
}

// DeleteHosts deletes the hosts matching query and keeps each one's inbound in host_tombstones, in
// the caller's transaction, so a client still bound to one fails closed on that inbound alone.
func DeleteHosts(tx *gorm.DB, query any, args ...any) (int64, error) {
	var tombstones []model.HostTombstone
	if err := tx.Model(&model.Host{}).Select("id AS host_id, inbound_id").Where(query, args...).Scan(&tombstones).Error; err != nil {
		return 0, err
	}
	if len(tombstones) == 0 {
		return 0, nil
	}
	// migrate-db resyncs the hosts sequence to MAX(id), so a deleted id can return; keep its latest inbound.
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "host_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"inbound_id"}),
	}).CreateInBatches(&tombstones, 500).Error; err != nil {
		return 0, err
	}
	res := tx.Where(query, args...).Delete(&model.Host{})
	return res.RowsAffected, res.Error
}

func pruneOrphanedFallbacks() error {
	return db.Transaction(func(tx *gorm.DB) error {
		return ForgetFallbacksTx(tx, "NOT IN (SELECT id FROM inbounds)")
	})
}

// ForgetFallbacksTx drops the rules that deleted inbounds host or that lead to them; gone completes a condition
// on their id. A rule with a destination of its own only loses the link.
func ForgetFallbacksTx(tx *gorm.DB, gone string, args ...any) error {
	both := append(slices.Clone(args), args...)
	if err := tx.Where("master_id "+gone+" OR child_id > 0 AND TRIM(dest) = '' AND child_id "+gone, both...).
		Delete(&model.InboundFallback{}).Error; err != nil {
		return err
	}
	return tx.Model(&model.InboundFallback{}).Where("child_id > 0 AND child_id "+gone, args...).Update("child_id", 0).Error
}

func pruneOrphanedClientInbounds() error {
	res := db.Exec("DELETE FROM client_inbounds WHERE inbound_id NOT IN (SELECT id FROM inbounds)")
	if res.Error != nil {
		log.Printf("Error pruning orphaned client_inbounds rows: %v", res.Error)
		return res.Error
	}
	if res.RowsAffected > 0 {
		log.Printf("Pruned %d orphaned client_inbounds row(s)", res.RowsAffected)
	}
	return nil
}

// migrateLegacySocksInboundsToMixed renames legacy socks inbounds to mixed.
// The protocol enum dropped socks in favor of mixed (identical settings shape,
// same behavior plus HTTP on the shared port), so rows predating the rename
// fail model validation — most visibly when pushed to a node, where one legacy
// inbound stalled the entire node's config and traffic sync (#5685).
func migrateLegacySocksInboundsToMixed() error {
	res := db.Exec("UPDATE inbounds SET protocol = 'mixed' WHERE protocol = 'socks'")
	if res.Error != nil {
		log.Printf("Error migrating legacy socks inbounds to mixed: %v", res.Error)
		return res.Error
	}
	if res.RowsAffected > 0 {
		log.Printf("Migrated %d legacy socks inbound(s) to mixed", res.RowsAffected)
	}
	return nil
}

// migrateShadowsocksRemovedCiphers rewrites shadowsocks inbounds still using
// the "none"/"plain" ciphers that xray-core v26.7.11 removed; one such row
// makes the whole generated config unbuildable and keeps xray from starting.
func migrateShadowsocksRemovedCiphers() error {
	var inbounds []model.Inbound
	if err := db.Where("protocol = ?", model.Shadowsocks).Find(&inbounds).Error; err != nil {
		return err
	}
	migrated := int64(0)
	for _, inbound := range inbounds {
		if strings.TrimSpace(inbound.Settings) == "" {
			continue
		}
		var settings map[string]any
		if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
			continue
		}
		changed := false
		if method, _ := settings["method"].(string); method != "" {
			if replacement, removed := model.ReplaceRemovedShadowsocksCipher(method); removed {
				settings["method"] = replacement
				changed = true
			}
		}
		if clients, ok := settings["clients"].([]any); ok {
			for i := range clients {
				cm, ok := clients[i].(map[string]any)
				if !ok {
					continue
				}
				method, _ := cm["method"].(string)
				if replacement, removed := model.ReplaceRemovedShadowsocksCipher(method); removed {
					cm["method"] = replacement
					clients[i] = cm
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		newSettings, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			log.Printf("migrateShadowsocksRemovedCiphers: skip inbound %d (marshal failed): %v", inbound.Id, err)
			continue
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
			Update("settings", string(newSettings)).Error; err != nil {
			return err
		}
		migrated++
	}
	if migrated > 0 {
		log.Printf("Rewrote removed shadowsocks cipher on %d inbound(s)", migrated)
	}
	return nil
}

// migrateShadowsocks2022ChachaInbounds moves 2022-chacha20 inbounds, which the core
// refuses with users, to aes-256-gcm: same 32-byte keys, so all keys stay valid.
func migrateShadowsocks2022ChachaInbounds() error {
	var inbounds []model.Inbound
	if err := db.Where("protocol = ?", model.Shadowsocks).Find(&inbounds).Error; err != nil {
		return err
	}
	for _, inbound := range inbounds {
		var settings map[string]any
		if json.Unmarshal([]byte(inbound.Settings), &settings) != nil {
			continue
		}
		method, _ := settings["method"].(string)
		if !xray.Shadowsocks2022NoMultiUser(method) {
			continue
		}
		settings["method"] = "2022-blake3-aes-256-gcm"
		newSettings, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return err
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
			Update("settings", string(newSettings)).Error; err != nil {
			return err
		}
		log.Printf("Inbound %q: switched %s to 2022-blake3-aes-256-gcm; its share links changed", inbound.Tag, method)
	}
	return nil
}

// repairShadowsocks2022ServerKeys replaces a stored server key xray-core cannot
// parse; that inbound never worked, as the core refuses to start with it.
func repairShadowsocks2022ServerKeys() error {
	var inbounds []model.Inbound
	if err := db.Where("protocol = ?", model.Shadowsocks).Find(&inbounds).Error; err != nil {
		return err
	}
	for _, inbound := range inbounds {
		var settings map[string]any
		if json.Unmarshal([]byte(inbound.Settings), &settings) != nil {
			continue
		}
		method, _ := settings["method"].(string)
		n := xray.Shadowsocks2022KeyBytes(method)
		if key, _ := settings["password"].(string); n == 0 || xray.ValidShadowsocks2022Key(method, key) {
			continue
		}
		settings["password"] = random.Base64Bytes(n)
		newSettings, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return err
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
			Update("settings", string(newSettings)).Error; err != nil {
			return err
		}
		log.Printf("Inbound %q: replaced a %s server key of the wrong size; its share links changed", inbound.Tag, method)
	}
	return nil
}

// migrateVmessRemovedSecurities rewrites the vmess "none"/"zero" security
// values that xray-core v26.7.11 removed to "auto" (what the core now treats
// them as), on both the clients column and each vmess inbound's settings.
func migrateVmessRemovedSecurities() error {
	res := db.Exec("UPDATE clients SET security = 'auto' WHERE security IN ('none', 'zero')")
	if res.Error != nil {
		log.Printf("Error migrating removed vmess security values on clients: %v", res.Error)
		return res.Error
	}
	if res.RowsAffected > 0 {
		log.Printf("Migrated %d client(s) off removed vmess security values", res.RowsAffected)
	}
	var inbounds []model.Inbound
	if err := db.Where("protocol = ?", model.VMESS).Find(&inbounds).Error; err != nil {
		return err
	}
	migrated := int64(0)
	for _, inbound := range inbounds {
		if strings.TrimSpace(inbound.Settings) == "" {
			continue
		}
		var settings map[string]any
		if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
			continue
		}
		clients, ok := settings["clients"].([]any)
		if !ok {
			continue
		}
		changed := false
		for i := range clients {
			cm, ok := clients[i].(map[string]any)
			if !ok {
				continue
			}
			if security, _ := cm["security"].(string); security == "none" || security == "zero" {
				cm["security"] = "auto"
				clients[i] = cm
				changed = true
			}
		}
		if !changed {
			continue
		}
		newSettings, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			log.Printf("migrateVmessRemovedSecurities: skip inbound %d (marshal failed): %v", inbound.Id, err)
			continue
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
			Update("settings", string(newSettings)).Error; err != nil {
			return err
		}
		migrated++
	}
	if migrated > 0 {
		log.Printf("Rewrote removed vmess security values on %d inbound(s)", migrated)
	}
	return nil
}

// migrateTgIDIndex creates an index on the clients.tg_id column so that
// lookups by Telegram ID do not require a full table scan. The index tag
// on the struct field already causes AutoMigrate to create it on new
// installations; the explicit migration ensures existing databases get it.
func migrateTgIDIndex() error {
	if db.Migrator().HasIndex(&model.ClientRecord{}, "idx_clients_tg_id") {
		return nil
	}
	return db.Migrator().CreateIndex(&model.ClientRecord{}, "TgID")
}

// Every client_hwids read filters on sub_id, which idx_client_hwids_sub_hash leads with (#7660);
// AutoMigrate never drops the old indexes, and last_seen's blocks HOT updates on each fetch.
func dropUnusedClientHwidIndexes() error {
	for _, name := range []string{"idx_client_hwids_last_seen", "idx_client_hwids_sub_id"} {
		if err := db.Exec(`DROP INDEX IF EXISTS "` + name + `"`).Error; err != nil {
			log.Printf("Error dropping unused index %s: %v", name, err)
			return err
		}
	}
	return nil
}

// normalizeInboundSubSortIndex lifts legacy zero defaults to 1.
// Explicit negatives are left alone so primary inbounds can sort first.
func normalizeInboundSubSortIndex() error {
	res := db.Exec("UPDATE inbounds SET sub_sort_index = 1 WHERE sub_sort_index = 0")
	if res.Error != nil {
		log.Printf("Error normalizing inbound sub_sort_index: %v", res.Error)
		return res.Error
	}
	if res.RowsAffected > 0 {
		log.Printf("Normalized sub_sort_index on %d inbound(s)", res.RowsAffected)
	}
	return nil
}

// normalizeClientExternalLinkEnable keeps external-link rows written before the
// enable column existed enabled; disabled rows from newer builds stay false.
func normalizeClientExternalLinkEnable() error {
	res := db.Exec("UPDATE client_external_links SET enable = ? WHERE enable IS NULL", true)
	if res.Error != nil {
		log.Printf("Error normalizing client external link enable: %v", res.Error)
		return res.Error
	}
	if res.RowsAffected > 0 {
		log.Printf("Normalized enable on %d client external link(s)", res.RowsAffected)
	}
	return nil
}

// normalizeClientExternalLinkTimestamps zeroes the NULLs an older build could
// leave behind, so the sub-side expiry predicate never drops a legacy row.
func normalizeClientExternalLinkTimestamps() error {
	res := db.Exec("UPDATE client_external_links SET expiry_time = 0 WHERE expiry_time IS NULL")
	if res.Error != nil {
		log.Printf("Error normalizing client external link expiry_time: %v", res.Error)
		return res.Error
	}
	expiryRows := res.RowsAffected
	res = db.Exec("UPDATE client_external_links SET last_fetch_at = 0 WHERE last_fetch_at IS NULL")
	if res.Error != nil {
		log.Printf("Error normalizing client external link last_fetch_at: %v", res.Error)
		return res.Error
	}
	if expiryRows+res.RowsAffected > 0 {
		log.Printf("Normalized timestamps on %d client external link(s)", expiryRows+res.RowsAffected)
	}
	return nil
}

// repairOverflowedTrafficCounters heals traffic counters that historic
// compounding bugs pushed past int64: on SQLite an overflowing INTEGER is
// silently promoted to REAL, after which the column no longer scans into the
// Go int64 field and every reader of the table fails (#5762). REAL cells are
// cast back to INTEGER (SQLite caps the cast at math.MaxInt64), then values
// are clamped into [0, TrafficMax] on both backends so the next delta cannot
// overflow again.
func repairOverflowedTrafficCounters() error {
	targets := []struct {
		table   string
		columns []string
	}{
		{"client_traffics", []string{"up", "down"}},
		{"inbounds", []string{"up", "down"}},
		{"outbound_traffics", []string{"up", "down", "total"}},
		{"node_client_traffics", []string{"up", "down"}},
	}
	for _, target := range targets {
		for _, col := range target.columns {
			statements := []string{
				fmt.Sprintf("UPDATE %s SET %s = %d WHERE %s > %d", target.table, col, TrafficMax, col, TrafficMax),
				fmt.Sprintf("UPDATE %s SET %s = 0 WHERE %s < 0", target.table, col, col),
			}
			if !IsPostgres() {
				statements = append([]string{
					fmt.Sprintf("UPDATE %s SET %s = CAST(%s AS INTEGER) WHERE typeof(%s) = 'real'", target.table, col, col, col),
				}, statements...)
			}
			var repaired int64
			for _, statement := range statements {
				res := db.Exec(statement)
				if res.Error != nil {
					log.Printf("Error repairing %s.%s: %v", target.table, col, res.Error)
					return res.Error
				}
				repaired += res.RowsAffected
			}
			if repaired > 0 {
				log.Printf("Repaired %d overflowed %s.%s value(s)", repaired, target.table, col)
			}
		}
	}
	return nil
}

// dedupeInboundSettingsClients collapses duplicate same-email entries inside
// every inbound's settings.clients array, keeping the first occurrence.
// Retried or raced multi-node client adds on older builds appended the same
// client several times (#5770), which the client lists then rendered as
// phantom duplicates. Runs on every start (idempotent, writes only changed
// rows) because a restored backup or a not-yet-upgraded node's snapshot can
// reintroduce duplicates.
func dedupeInboundSettingsClients() error {
	var inbounds []model.Inbound
	if err := db.Find(&inbounds).Error; err != nil {
		return err
	}
	repaired := int64(0)
	for _, inbound := range inbounds {
		if strings.TrimSpace(inbound.Settings) == "" {
			continue
		}
		var settings map[string]any
		if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
			continue
		}
		clients, _ := settings["clients"].([]any)
		if len(clients) < 2 {
			continue
		}
		seen := make(map[string]struct{}, len(clients))
		kept := make([]any, 0, len(clients))
		for _, c := range clients {
			if cm, ok := c.(map[string]any); ok {
				if email, _ := cm["email"].(string); email != "" {
					key := strings.ToLower(email)
					if _, dup := seen[key]; dup {
						continue
					}
					seen[key] = struct{}{}
				}
			}
			kept = append(kept, c)
		}
		if len(kept) == len(clients) {
			continue
		}
		settings["clients"] = kept
		newSettings, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			log.Printf("dedupeInboundSettingsClients: skip inbound %d (marshal failed): %v", inbound.Id, err)
			continue
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
			Update("settings", string(newSettings)).Error; err != nil {
			return err
		}
		repaired++
	}
	if repaired > 0 {
		log.Printf("Removed duplicate client entries from %d inbound(s)", repaired)
	}
	return nil
}

func isIgnorableDuplicateColumnErr(gdb *gorm.DB, err error, mdl any) bool {
	if err == nil {
		return false
	}
	errMsg := strings.ToLower(err.Error())

	const sqlitePrefix = "duplicate column name:"
	if _, after, ok := strings.Cut(errMsg, sqlitePrefix); ok {
		col := strings.TrimSpace(after)
		col = strings.Trim(col, "`\"[]")
		return col != "" && gdb != nil && gdb.Migrator().HasColumn(mdl, col)
	}
	if strings.Contains(errMsg, "already exists") && strings.Contains(errMsg, "column ") {
		if _, after, ok := strings.Cut(errMsg, "column \""); ok {
			rest := after
			if e := strings.Index(rest, "\""); e > 0 {
				col := rest[:e]
				return col != "" && gdb != nil && gdb.Migrator().HasColumn(mdl, col)
			}
		}
	}
	return false
}

// EnsureFirstUser creates the panel's first user with random credentials and returns
// them, or returns "" when one exists; only the starting server calls it, so it can print them.
func EnsureFirstUser() (username, password string, err error) {
	empty, err := isTableEmpty("users")
	if err != nil || !empty {
		return "", "", err
	}
	username, password = random.Seq(10), random.Seq(16)
	hashedPassword, err := crypto.HashPasswordAsBcrypt(password)
	if err != nil {
		return "", "", err
	}
	if err := db.Create(&model.User{Username: username, Password: hashedPassword}).Error; err != nil {
		return "", "", err
	}
	return username, password, nil
}

func seedRandomSubscriptionPaths() error {
	settings := []model.Setting{
		{Key: "subPath", Value: "/" + random.NumLower(16) + "/"},
		{Key: "subJsonPath", Value: "/" + random.NumLower(16) + "/"},
		{Key: "subClashPath", Value: "/" + random.NumLower(16) + "/"},
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for i := range settings {
			if err := tx.Where("key = ?", settings[i].Key).FirstOrCreate(&settings[i]).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func runSeeders(isUsersEmpty bool) error {
	empty, err := isTableEmpty("history_of_seeders")
	if err != nil {
		log.Printf("Error checking if users table is empty: %v", err)
		return err
	}

	if empty && isUsersEmpty {
		seeders := []string{"UserPasswordHash", "ClientsTable", "InboundClientsArrayFix", "InboundClientTgIdFix2", "InboundClientSubIdFix", "FreedomFinalRulesReverseFix", "FreedomFinalRulesPrivateEgressBlock", "UppercaseFreedomFinalRulesFix", "FreedomFinalRuleDelayFix", "InboundRealityFinalmaskTcpStrip", "ApiTokensHash", "LegacyProxySettingsCleanup", "SessionSecretRotation", "OutboundRemovedKeysFix", "FreedomDomainStrategyFix", "DNSOutboundLegacyKeysFix", "DNSOutboundQTypeZeroFix", "WireguardDomainStrategyFix", "XdnsFinalmaskNamesAddrsFix", "UDPHopClientMaskFix", "HostVerifyPeerCertByNameBoolFix", "HostMihomoX25519Reset", "WireguardPeersToClients", "MtprotoSecretsToClients", "NodeInboundsAdopted", "NodeDownNotified", "ResetIpLimitNoFail2ban", "ClientGroupNameTrim", "OwnerlessClientHwidPurge", "ClientForwardedPortsBackfill", "OutboundFlatServerFix", "OutboundMultiplexFix", "RefusedStreamValuesFix", "OutboundProtocolAliasFix", "DnsAllowRuleTagFix", "TunnelRenamedKeysFix", "RoutingScriptRemoved", "NodeSelectionOwnTags", "NodeFallbacksOutOfSettings"}
		for _, name := range seeders {
			if err := db.Create(&model.HistoryOfSeeders{SeederName: name}).Error; err != nil {
				return err
			}
		}
		return seedApiTokens()
	}

	var seedersHistory []string
	if err := db.Model(&model.HistoryOfSeeders{}).Pluck("seeder_name", &seedersHistory).Error; err != nil {
		log.Printf("Error fetching seeder history: %v", err)
		return err
	}

	if !slices.Contains(seedersHistory, "UserPasswordHash") && !isUsersEmpty {
		var users []model.User
		if err := db.Find(&users).Error; err != nil {
			log.Printf("Error fetching users for password migration: %v", err)
			return err
		}

		for _, user := range users {
			if crypto.IsHashed(user.Password) {
				continue
			}
			hashedPassword, err := crypto.HashPasswordAsBcrypt(user.Password)
			if err != nil {
				log.Printf("Error hashing password for user '%s': %v", user.Username, err)
				return err
			}
			if err := db.Model(&user).Update("password", hashedPassword).Error; err != nil {
				log.Printf("Error updating password for user '%s': %v", user.Username, err)
				return err
			}
		}

		hashSeeder := &model.HistoryOfSeeders{
			SeederName: "UserPasswordHash",
		}
		if err := db.Create(hashSeeder).Error; err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "ApiTokensTable") {
		if err := seedApiTokens(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "ApiTokensHash") {
		if err := hashExistingApiTokens(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "ClientsTable") {
		if err := seedClientsFromInboundJSON(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "InboundClientsArrayFix") {
		if err := normalizeInboundClientsArray(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "InboundClientTgIdFix2") {
		if err := normalizeInboundClientTgId(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "InboundClientSubIdFix") {
		if err := normalizeInboundClientSubId(); err != nil {
			return err
		}
	}

	// Ahead of the freedom seeders below, which match the long protocol name only.
	if !slices.Contains(seedersHistory, "OutboundProtocolAliasFix") {
		if err := upgradeStoredOutbounds("OutboundProtocolAliasFix", outboundcompat.SpellOutProtocol); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "FreedomFinalRulesReverseFix") {
		if err := normalizeFreedomFinalRules(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "FreedomFinalRulesPrivateEgressBlock") {
		if err := hardenFreedomFinalRules(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "UppercaseFreedomFinalRulesFix") {
		if err := fixUppercaseFreedomFinalRules(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "InboundRealityFinalmaskTcpStrip") {
		if err := stripRealityFinalmaskTcp(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "FreedomFinalRuleDelayFix") {
		if err := fixFreedomFinalRuleDelay(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "LegacyProxySettingsCleanup") {
		if err := clearLegacyProxySettings(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "SessionSecretRotation") {
		if err := dropPreUpgradeSessionSecret(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "OutboundRemovedKeysFix") {
		if err := migrateOutboundRemovedKeys(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "FreedomDomainStrategyFix") {
		if err := migrateFreedomDomainStrategy(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "DNSOutboundLegacyKeysFix") {
		if err := migrateDNSOutboundLegacyKeys(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "DNSOutboundQTypeZeroFix") {
		if err := migrateDNSOutboundQTypeZero(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "WireguardDomainStrategyFix") {
		if err := migrateWireguardDomainStrategy(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "XdnsFinalmaskNamesAddrsFix") {
		if err := migrateXdnsFinalmaskShape(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "UDPHopClientMaskFix") {
		if err := migrateUDPHopClientMasks(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "OutboundFlatServerFix") {
		if err := upgradeStoredOutbounds("OutboundFlatServerFix", outboundcompat.FlattenServer); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "OutboundMultiplexFix") {
		if err := upgradeStoredOutbounds("OutboundMultiplexFix", outboundcompat.LiftMux); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "RefusedStreamValuesFix") {
		if err := migrateRefusedStreamValues(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "DnsAllowRuleTagFix") {
		if err := splitDuplicateDnsAllowTags(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "TunnelRenamedKeysFix") {
		if err := migrateTunnelRenamedKeys(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "RoutingScriptRemoved") {
		if err := removeStoredRoutingScript(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "HostVerifyPeerCertByNameBoolFix") {
		if err := blankLegacyBoolVerifyPeerCertByName(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "HostMihomoX25519Reset") {
		if err := resetPreexistingMihomoX25519(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "NodeInboundsAdopted") {
		if err := seedNodeInboundsAdopted(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "NodeDownNotified") {
		if err := seedNodeDownNotified(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "NodeSelectionOwnTags") {
		if err := selectNodeInboundsByOwnTag(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "NodeFallbacksOutOfSettings") {
		if err := takeManagedFallbacksOutOfNodeSettings(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "ClientGroupNameTrim") {
		if err := trimClientGroupNames(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "OwnerlessClientHwidPurge") {
		if err := purgeOwnerlessClientHwids(); err != nil {
			return err
		}
	}

	if !slices.Contains(seedersHistory, "ClientForwardedPortsBackfill") {
		if err := backfillClientForwardedPorts(); err != nil {
			return err
		}
	}

	if err := seedHostsFromExternalProxy(); err != nil {
		return err
	}

	if err := seedMtprotoCustomShareAddrToHosts(); err != nil {
		return err
	}

	if err := resetIpLimitsWithoutFail2ban(); err != nil {
		return err
	}

	if err := seedWireguardPeersToClients(); err != nil {
		return err
	}

	if err := backfillEmptyHostGroupIds(); err != nil {
		return err
	}

	if err := EnsureClientGroupRows(); err != nil {
		return err
	}
	if err := PruneHostGroupClientGroups(); err != nil {
		return err
	}

	// Self-gated on the "MtprotoSecretsToClients" row.
	if err := seedMtprotoSecretsToClients(); err != nil {
		return err
	}

	// Self-gated on the "StripMtprotoInboundSecrets" row. Must run after the
	// seeder above so legacy single-secret inbounds are first converted to a
	// client (which preserves the secret) before the inbound-level copy is
	// dropped from every mtproto inbound.
	if err := stripMtprotoInboundSecrets(); err != nil {
		return err
	}

	// Idempotent, not seeder-gated: bad values can re-enter via a restored
	// backup, so re-check on every start.
	return normalizeSettingPaths()
}

// seedNodeInboundsAdopted keeps the pre-existing reconcile behavior for nodes
// that were already syncing before the inbounds_adopted_at gate was introduced.
func seedNodeInboundsAdopted() error {
	if err := db.Model(&model.Node{}).
		Where("inbounds_adopted_at = 0").
		Update("inbounds_adopted_at", time.Now().Unix()).Error; err != nil {
		return err
	}
	return db.Create(&model.HistoryOfSeeders{SeederName: "NodeInboundsAdopted"}).Error
}

// seedNodeDownNotified treats nodes already offline at upgrade as announced,
// so the first heartbeat after it does not re-send their node.down.
func seedNodeDownNotified() error {
	if err := db.Model(&model.Node{}).
		Where("status = ?", "offline").
		Update("down_notified", true).Error; err != nil {
		return err
	}
	return db.Create(&model.HistoryOfSeeders{SeederName: "NodeDownNotified"}).Error
}

// selectNodeInboundsByOwnTag rewrites a node's selected n<id>-x to x where it is this panel's tag for x of
// that node. A node with nodes of its own can have an n<id>-x too, and the selection now goes by its tags.
func selectNodeInboundsByOwnTag() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var nodes []model.Node
		if err := tx.Where("inbound_sync_mode = ?", "selected").Find(&nodes).Error; err != nil {
			return err
		}
		for i := range nodes {
			n := &nodes[i]
			var rows []model.Inbound
			if err := tx.Select("tag", "origin_node_guid").Where("node_id = ?", n.Id).Find(&rows).Error; err != nil {
				return err
			}
			own := make(map[string]bool, len(rows))
			for _, row := range rows {
				own[row.Tag] = n.ServerBelow(row.OriginNodeGuid) == ""
			}
			tags := make([]string, 0, len(n.InboundTags))
			for _, tag := range n.InboundTags {
				if own[tag] {
					tag = n.TagThere(tag)
				}
				if !slices.Contains(tags, tag) {
					tags = append(tags, tag)
				}
			}
			if slices.Equal(tags, n.InboundTags) {
				continue
			}
			n.InboundTags = tags
			if err := tx.Model(n).Select("InboundTags").UpdateColumns(n).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "NodeSelectionOwnTags"}).Error
	})
}

// takeManagedFallbacksOutOfNodeSettings drops the pushed list an older build adopted back from the node: the
// rows are what the panel edits, and a copy in the settings outlives them.
func takeManagedFallbacksOutOfNodeSettings() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var hosts []model.Inbound
		if err := tx.Select("id", "settings").
			Where("node_id IS NOT NULL AND id IN (?)", tx.Model(&model.InboundFallback{}).Select("master_id")).
			Find(&hosts).Error; err != nil {
			return err
		}
		for _, host := range hosts {
			settings := model.SettingsWithoutFallbacks(host.Settings)
			if settings == host.Settings {
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", host.Id).UpdateColumn("settings", settings).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "NodeFallbacksOutOfSettings"}).Error
	})
}

// backfillEmptyHostGroupIds is idempotent and not seeder-gated: builds that
// predate group ids on the inbound-import path (and restored backups) can
// re-introduce hosts rows with an empty group_id, and such rows render as a
// synthetic fallback_<id> group the update/delete API cannot address, so
// re-check on every start.
func backfillEmptyHostGroupIds() error {
	var hosts []*model.Host
	if err := db.Where("group_id = '' OR group_id IS NULL").Find(&hosts).Error; err != nil {
		return err
	}
	if len(hosts) == 0 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, h := range hosts {
			if err := tx.Model(h).Update("group_id", random.NumLower(16)).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func resetIpLimitsWithoutFail2ban() error {
	var history []string
	if err := db.Model(&model.HistoryOfSeeders{}).Pluck("seeder_name", &history).Error; err != nil {
		return err
	}
	if slices.Contains(history, "ResetIpLimitNoFail2ban") {
		return nil
	}

	// An explicit enforcement choice can change independently of client limits.
	if _, configured := os.LookupEnv("XUI_ENABLE_FAIL2BAN"); configured {
		return db.Create(&model.HistoryOfSeeders{SeederName: "ResetIpLimitNoFail2ban"}).Error
	}

	state, probeErr := fail2banEnforcementState()
	if state == fail2banEnforcing {
		return db.Create(&model.HistoryOfSeeders{SeederName: "ResetIpLimitNoFail2ban"}).Error
	}
	if state == fail2banUnknown {
		log.Printf("ResetIpLimitNoFail2ban: fail2ban-client present but not runnable (%v); keeping configured IP limits, will retry next start", probeErr)
		return nil
	}

	var inbounds []model.Inbound
	if err := db.Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, inbound := range inbounds {
			if strings.TrimSpace(inbound.Settings) == "" {
				continue
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
				log.Printf("ResetIpLimitNoFail2ban: skip inbound %d (invalid settings json): %v", inbound.Id, err)
				continue
			}
			clients, ok := settings["clients"].([]any)
			if !ok {
				continue
			}
			mutated := false
			for i, raw := range clients {
				obj, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				v, present := obj["limitIp"]
				if !present {
					continue
				}
				if n, isNum := v.(float64); isNum && n == 0 {
					continue
				}
				obj["limitIp"] = 0
				clients[i] = obj
				mutated = true
			}
			if !mutated {
				continue
			}
			settings["clients"] = clients
			newSettings, err := json.MarshalIndent(settings, "", "  ")
			if err != nil {
				log.Printf("ResetIpLimitNoFail2ban: skip inbound %d (marshal failed): %v", inbound.Id, err)
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
				Update("settings", string(newSettings)).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&model.ClientRecord{}).Where("limit_ip <> ?", 0).
			Update("limit_ip", 0).Error; err != nil {
			return err
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "ResetIpLimitNoFail2ban"}).Error
	})
}

type fail2banState int

const (
	fail2banEnforcing fail2banState = iota
	fail2banAbsent
	fail2banUnknown
)

// fail2banEnforcementState separates "fail2ban is not installed" from "the probe
// itself failed", so a transient failure never drives an irreversible cleanup.
func fail2banEnforcementState() (fail2banState, error) {
	if v, ok := os.LookupEnv("XUI_ENABLE_FAIL2BAN"); ok && v != "true" {
		return fail2banAbsent, nil
	}
	if runtime.GOOS == "windows" {
		return fail2banAbsent, nil
	}
	if _, err := exec.LookPath("fail2ban-client"); err != nil {
		return fail2banAbsent, nil
	}
	if err := exec.CommandContext(context.Background(), "fail2ban-client", "-h").Run(); err != nil {
		return fail2banUnknown, err
	}
	return fail2banEnforcing, nil
}

func clearLegacyProxySettings() error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("key IN ?", []string{"panelProxy", "tgBotProxy"}).
			Delete(&model.Setting{}).Error; err != nil {
			return err
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "LegacyProxySettingsCleanup"}).Error
	})
}

// The client editor fills forwardedPorts from the record, which kept the value it was created
// with; an emptied field now withdraws the forwards, so the record must hold the live spec.
func backfillClientForwardedPorts() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var inbounds []model.Inbound
		if err := tx.Select("id", "settings").Where("protocol = ?", model.AmneziaWG).Find(&inbounds).Error; err != nil {
			return err
		}
		for _, ib := range inbounds {
			var parsed struct {
				Clients []struct {
					Email          string `json:"email"`
					ForwardedPorts string `json:"forwardedPorts"`
				} `json:"clients"`
			}
			if json.Unmarshal([]byte(ib.Settings), &parsed) != nil {
				continue
			}
			for _, c := range parsed.Clients {
				spec := strings.TrimSpace(c.ForwardedPorts)
				if c.Email == "" || spec == "" {
					continue
				}
				if err := tx.Model(&model.ClientRecord{}).
					Where("email = ? AND (wg_forwarded_ports IS NULL OR wg_forwarded_ports = '')", c.Email).
					UpdateColumn("wg_forwarded_ports", spec).Error; err != nil {
					return err
				}
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "ClientForwardedPortsBackfill"}).Error
	})
}

// The HWID gate stored a row for any subId a request named, owned or not; those rows
// belong to no subscription and only grow the database.
func purgeOwnerlessClientHwids() error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("sub_id NOT IN (SELECT sub_id FROM clients WHERE sub_id IS NOT NULL)").
			Delete(&model.ClientHwid{}).Error; err != nil {
			return err
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "OwnerlessClientHwidPurge"}).Error
	})
}

// The groups page addresses a group by its trimmed name, so a padded stored name listed as
// its own group while every action on it hit the trimmed one.
func trimClientGroupNames() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var names []string
		if err := tx.Model(&model.ClientRecord{}).Distinct().Pluck("group_name", &names).Error; err != nil {
			return err
		}
		for _, name := range names {
			if trimmed := strings.TrimSpace(name); trimmed != name {
				if err := tx.Model(&model.ClientRecord{}).Where("group_name = ?", name).
					UpdateColumn("group_name", trimmed).Error; err != nil {
					return err
				}
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "ClientGroupNameTrim"}).Error
	})
}

// Secrets stored before v2.8.3 came from math/rand (a 31-bit clock seed up to v2.1.3);
// GetSecret draws a crypto/rand one on the next start.
func dropPreUpgradeSessionSecret() error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("key = ?", "secret").Delete(&model.Setting{}).Error; err != nil {
			return err
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "SessionSecretRotation"}).Error
	})
}

func migrateOutboundRemovedKeys() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "OutboundRemovedKeysFix"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := rewriteRemovedOutboundKeys(setting.Value)
	if rErr != nil {
		log.Printf("OutboundRemovedKeysFix: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "OutboundRemovedKeysFix"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "OutboundRemovedKeysFix"}).Error
	})
}

// rewriteRemovedOutboundKeys moves outbound proxySettings.tag to sockopt.dialerProxy
// and drops freedom sockopt.addressPortStrategy: xray-core v26.9.8 refuses both.
func rewriteRemovedOutboundKeys(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	outbounds, ok := cfg["outbounds"].([]any)
	if !ok {
		return raw, false, nil
	}
	changed := false
	for _, ob := range outbounds {
		obj, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		if proxySettings, present := obj["proxySettings"]; present {
			ps, _ := proxySettings.(map[string]any)
			if tag, _ := ps["tag"].(string); tag != "" {
				sockopt := outboundSockopt(obj, true)
				if current, _ := sockopt["dialerProxy"].(string); current == "" {
					sockopt["dialerProxy"] = tag
				}
			}
			delete(obj, "proxySettings")
			changed = true
		}
		if proto, _ := obj["protocol"].(string); strings.EqualFold(proto, "freedom") {
			if sockopt := outboundSockopt(obj, false); sockopt != nil {
				if _, present := sockopt["addressPortStrategy"]; present {
					delete(sockopt, "addressPortStrategy")
					changed = true
				}
			}
		}
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

func outboundSockopt(obj map[string]any, create bool) map[string]any {
	stream, _ := obj["streamSettings"].(map[string]any)
	if stream == nil {
		if !create {
			return nil
		}
		stream = map[string]any{}
		obj["streamSettings"] = stream
	}
	sockopt, _ := stream["sockopt"].(map[string]any)
	if sockopt == nil {
		if !create {
			return nil
		}
		sockopt = map[string]any{}
		stream["sockopt"] = sockopt
	}
	return sockopt
}

func migrateFreedomDomainStrategy() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "FreedomDomainStrategyFix"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := rewriteFreedomDomainStrategy(setting.Value)
	if rErr != nil {
		log.Printf("FreedomDomainStrategyFix: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "FreedomDomainStrategyFix"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "FreedomDomainStrategyFix"}).Error
	})
}

// rewriteFreedomDomainStrategy moves a freedom outbound's legacy strategy keys
// into sockopt.domainStrategy, the placement the core's deprecation warning names.
func rewriteFreedomDomainStrategy(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	outbounds, ok := cfg["outbounds"].([]any)
	if !ok {
		return raw, false, nil
	}
	changed := false
	for _, ob := range outbounds {
		obj, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		if proto, _ := obj["protocol"].(string); !strings.EqualFold(proto, "freedom") {
			continue
		}
		settings, hasSettings := obj["settings"].(map[string]any)
		_, hasRoot := obj["targetStrategy"]
		_, hasSettingsTarget := settings["targetStrategy"]
		_, hasSettingsDomain := settings["domainStrategy"]
		if !hasRoot && !hasSettingsTarget && !hasSettingsDomain {
			continue
		}
		strategy := freedomMigratedStrategy(obj, settings)
		delete(obj, "targetStrategy")
		if hasSettings {
			delete(settings, "targetStrategy")
			delete(settings, "domainStrategy")
		}
		if strategy != "" {
			outboundSockopt(obj, true)["domainStrategy"] = strategy
		}
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

// freedomMigratedStrategy clones the core's own resolution order for a freedom
// outbound (infra/conf/freedom.go), returning "" when none of them holds one.
func freedomMigratedStrategy(obj, settings map[string]any) string {
	if s, ok := freedomStrategyValue(obj["targetStrategy"]); ok && !strings.EqualFold(s, "asis") {
		return s
	}
	legacy := settings["targetStrategy"]
	if s, ok := legacy.(string); !ok || s == "" {
		legacy = settings["domainStrategy"]
	}
	if s, ok := freedomStrategyValue(legacy); ok && !strings.EqualFold(s, "asis") {
		return s
	}
	return ""
}

// freedomStrategyValue reports a strategy the core accepts -- anything else is a
// hard load error in freedom and sockopt alike, so it cannot be migrated.
func freedomStrategyValue(value any) (string, bool) {
	s, ok := value.(string)
	if !ok || s == "" {
		return "", false
	}
	if !freedomDomainStrategies[strings.ToLower(s)] {
		return "", false
	}
	return s, true
}

var freedomDomainStrategies = map[string]bool{
	"asis": true, "useip": true, "useipv4": true, "useipv6": true,
	"useipv4v6": true, "useipv6v4": true, "forceip": true, "forceipv4": true,
	"forceipv6": true, "forceipv4v6": true, "forceipv6v4": true,
}

func migrateWireguardDomainStrategy() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "WireguardDomainStrategyFix"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := rewriteWireguardDomainStrategy(setting.Value)
	if rErr != nil {
		log.Printf("WireguardDomainStrategyFix: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "WireguardDomainStrategyFix"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "WireguardDomainStrategyFix"}).Error
	})
}

// rewriteWireguardDomainStrategy splits the settings.domainStrategy xray-core 26.9.30 (#6771)
// ignores: sockopt.domainStrategy now picks the endpoint's family, targetStrategy the targets'.
func rewriteWireguardDomainStrategy(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	outbounds, ok := cfg["outbounds"].([]any)
	if !ok {
		return raw, false, nil
	}
	changed := false
	for _, ob := range outbounds {
		obj, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		if proto, _ := obj["protocol"].(string); !strings.EqualFold(proto, "wireguard") {
			continue
		}
		settings, _ := obj["settings"].(map[string]any)
		legacy, hasLegacy := settings["domainStrategy"]
		remoteDNS, _ := settings["remoteDNS"].([]any)
		localDNS := len(remoteDNS) == 1 && remoteDNS[0] == "local"
		if !hasLegacy && !localDNS {
			continue
		}
		delete(settings, "domainStrategy")
		strategy, _ := legacy.(string)
		if !wireguardFamilyStrategies[strings.ToLower(strategy)] {
			strategy = ""
		}
		if strategy != "" {
			if sockopt := outboundSockopt(obj, true); !strategyIsSet(sockopt["domainStrategy"]) {
				sockopt["domainStrategy"] = strategy
			}
		}
		if localDNS {
			delete(settings, "remoteDNS")
			if strategy == "" {
				strategy = "ForceIP"
			}
		}
		if strategy != "" && !strategyIsSet(obj["targetStrategy"]) {
			obj["targetStrategy"] = strategy
		}
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

// wireguardFamilyStrategies are the old wireguard values that pinned an address family;
// plain ForceIP pinned none, and any other value already failed the old core's load.
var wireguardFamilyStrategies = map[string]bool{
	"forceipv4": true, "forceipv6": true, "forceipv4v6": true, "forceipv6v4": true,
}

func strategyIsSet(value any) bool {
	s, _ := value.(string)
	return s != "" && !strings.EqualFold(s, "asis")
}

// migrateXdnsFinalmaskShape upgrades every stored xdns mask to the names/addrs shape
// xray-core 26.10.10 reads, wherever the panel keeps a finalmask.
func migrateXdnsFinalmaskShape() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var inbounds []model.Inbound
		if err := tx.Select("id", "stream_settings").Find(&inbounds).Error; err != nil {
			return err
		}
		for _, inbound := range inbounds {
			if updated, changed := upgradeJSONParts(inbound.StreamSettings, streamFinalmask, false, maskcompat.UpgradeLegacyXdns); changed {
				if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
					Update("stream_settings", updated).Error; err != nil {
					return err
				}
			}
		}
		var hosts []model.Host
		if err := tx.Select("id", "final_mask").Find(&hosts).Error; err != nil {
			return err
		}
		for _, host := range hosts {
			if updated, changed := upgradeJSONParts(host.FinalMask, wholeDocument, false, maskcompat.UpgradeLegacyXdns); changed {
				if err := tx.Model(&model.Host{}).Where("id = ?", host.Id).
					Update("final_mask", updated).Error; err != nil {
					return err
				}
			}
		}
		var subs []model.OutboundSubscription
		if err := tx.Select("id", "last_fetched_outbounds").Find(&subs).Error; err != nil {
			return err
		}
		for _, sub := range subs {
			if updated, changed := upgradeJSONParts(sub.LastFetchedOutbounds, outboundListFinalmasks, false, maskcompat.UpgradeLegacyXdns); changed {
				if err := tx.Model(&model.OutboundSubscription{}).Where("id = ?", sub.Id).
					Update("last_fetched_outbounds", updated).Error; err != nil {
					return err
				}
			}
		}
		for _, stored := range []struct {
			key    string
			locate func(any) []any
			indent bool
		}{
			{"xrayTemplateConfig", templateFinalmasks, true},
			{"subJsonFinalMask", wholeDocument, false},
		} {
			var setting model.Setting
			err := tx.Where("key = ?", stored.key).First(&setting).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if updated, changed := upgradeJSONParts(setting.Value, stored.locate, stored.indent, maskcompat.UpgradeLegacyXdns); changed {
				if err := tx.Model(&model.Setting{}).Where("key = ?", stored.key).
					Update("value", updated).Error; err != nil {
					return err
				}
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "XdnsFinalmaskNamesAddrsFix"}).Error
	})
}

// upgradeStoredOutbounds runs upgrade on the two places the panel keeps whole outbounds, the
// template and each outbound subscription's cache, and records seederName.
func upgradeStoredOutbounds(seederName string, upgrade func(map[string]any) bool) error {
	return db.Transaction(func(tx *gorm.DB) error {
		return upgradeStoredOutboundsTx(tx, seederName, upgrade)
	})
}

func upgradeStoredOutboundsTx(tx *gorm.DB, seederName string, upgrade func(map[string]any) bool) error {
	var setting model.Setting
	err := tx.Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if updated, changed := outboundcompat.UpgradeTemplate(setting.Value, upgrade); changed {
		if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
			Update("value", updated).Error; err != nil {
			return err
		}
	}
	var subs []model.OutboundSubscription
	if err := tx.Select("id", "last_fetched_outbounds").Find(&subs).Error; err != nil {
		return err
	}
	for _, sub := range subs {
		if updated, changed := outboundcompat.UpgradeList([]byte(sub.LastFetchedOutbounds), upgrade); changed {
			if err := tx.Model(&model.OutboundSubscription{}).Where("id = ?", sub.Id).
				Update("last_fetched_outbounds", string(updated)).Error; err != nil {
				return err
			}
		}
	}
	return tx.Create(&model.HistoryOfSeeders{SeederName: seederName}).Error
}

// migrateRefusedStreamValues rewrites the stored streams whose values xray-core 26.12.22 (#7564)
// began to refuse; one of them in any inbound or outbound stops the whole core.
func migrateRefusedStreamValues() error {
	upgrade := func(stream any) bool {
		decoded, _ := stream.(map[string]any)
		return streamcompat.ReplaceRefusedValues(decoded)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var inbounds []model.Inbound
		if err := tx.Select("id", "stream_settings").Find(&inbounds).Error; err != nil {
			return err
		}
		for _, inbound := range inbounds {
			if updated, changed := upgradeJSONParts(inbound.StreamSettings, wholeDocument, false, upgrade); changed {
				if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
					Update("stream_settings", updated).Error; err != nil {
					return err
				}
			}
		}
		var setting model.Setting
		err := tx.Where("key = ?", "xrayTemplateConfig").First(&setting).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if updated, changed := upgradeJSONParts(setting.Value, templateInboundStreams, true, upgrade); changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return upgradeStoredOutboundsTx(tx, "RefusedStreamValuesFix", outboundcompat.ReplaceRefusedStreamValues)
	})
}

// migrateTunnelRenamedKeys gives a Tunnel inbound saved before v3.1.0 the names the form edits;
// it dropped the target of such a row on the next save.
func migrateTunnelRenamedKeys() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var inbounds []model.Inbound
		if err := tx.Select("id", "settings").Where("protocol = ?", model.Tunnel).Find(&inbounds).Error; err != nil {
			return err
		}
		for _, inbound := range inbounds {
			if updated, changed := upgradeJSONParts(inbound.Settings, wholeDocument, false, renameTunnelKeys); changed {
				if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
					Update("settings", updated).Error; err != nil {
					return err
				}
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "TunnelRenamedKeysFix"}).Error
	})
}

// renameTunnelKeys keeps the core's precedence: an old name that is set beats the new one.
func renameTunnelKeys(doc any) bool {
	settings, _ := doc.(map[string]any)
	changed := false
	for old, renamed := range map[string]string{"address": "rewriteAddress", "port": "rewritePort", "network": "allowedNetwork"} {
		value, ok := settings[old]
		if !ok {
			continue
		}
		if value != nil && value != float64(0) {
			settings[renamed] = value
		}
		delete(settings, old)
		changed = true
	}
	return changed
}

// migrateUDPHopClientMasks moves the quicParams.udpHop xray-core 26.9.9 ignores into a
// udphop mask in every client-side finalmask; inbounds keep it, udphop refuses to run there.
func migrateUDPHopClientMasks() error {
	return db.Transaction(func(tx *gorm.DB) error {
		var hosts []model.Host
		if err := tx.Select("id", "final_mask").Find(&hosts).Error; err != nil {
			return err
		}
		for _, host := range hosts {
			if updated, changed := upgradeJSONParts(host.FinalMask, wholeDocument, false, maskcompat.UpgradeLegacyUDPHop); changed {
				if err := tx.Model(&model.Host{}).Where("id = ?", host.Id).
					Update("final_mask", updated).Error; err != nil {
					return err
				}
			}
		}
		var subs []model.OutboundSubscription
		if err := tx.Select("id", "last_fetched_outbounds").Find(&subs).Error; err != nil {
			return err
		}
		for _, sub := range subs {
			if updated, changed := upgradeJSONParts(sub.LastFetchedOutbounds, outboundListFinalmasks, false, maskcompat.UpgradeLegacyUDPHop); changed {
				if err := tx.Model(&model.OutboundSubscription{}).Where("id = ?", sub.Id).
					Update("last_fetched_outbounds", updated).Error; err != nil {
					return err
				}
			}
		}
		for _, stored := range []struct {
			key    string
			locate func(any) []any
			indent bool
		}{
			{"xrayTemplateConfig", templateOutboundFinalmasks, true},
			{"subJsonFinalMask", wholeDocument, false},
		} {
			var setting model.Setting
			err := tx.Where("key = ?", stored.key).First(&setting).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if updated, changed := upgradeJSONParts(setting.Value, stored.locate, stored.indent, maskcompat.UpgradeLegacyUDPHop); changed {
				if err := tx.Model(&model.Setting{}).Where("key = ?", stored.key).
					Update("value", updated).Error; err != nil {
					return err
				}
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "UDPHopClientMaskFix"}).Error
	})
}

// upgradeJSONParts runs upgrade on the parts locate finds in one stored JSON
// document, leaving the document byte-for-byte alone when nothing in it changed.
func upgradeJSONParts(raw string, locate func(any) []any, indent bool, upgrade func(any) bool) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return raw, false
	}
	var doc any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return raw, false
	}
	changed := false
	for _, mask := range locate(doc) {
		if upgrade(mask) {
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	var out []byte
	var err error
	if indent {
		out, err = json.MarshalIndent(doc, "", "  ")
	} else {
		out, err = json.Marshal(doc)
	}
	if err != nil {
		return raw, false
	}
	return string(out), true
}

func wholeDocument(doc any) []any { return []any{doc} }

func streamFinalmask(doc any) []any {
	stream, _ := doc.(map[string]any)
	return []any{stream["finalmask"]}
}

func outboundListFinalmasks(doc any) []any {
	list, _ := doc.([]any)
	finalmasks := make([]any, 0, len(list))
	for _, entry := range list {
		obj, _ := entry.(map[string]any)
		finalmasks = append(finalmasks, streamFinalmask(obj["streamSettings"])...)
	}
	return finalmasks
}

func templateInboundStreams(doc any) []any {
	cfg, _ := doc.(map[string]any)
	list, _ := cfg["inbounds"].([]any)
	streams := make([]any, 0, len(list))
	for _, entry := range list {
		obj, _ := entry.(map[string]any)
		streams = append(streams, obj["streamSettings"])
	}
	return streams
}

func templateOutboundFinalmasks(doc any) []any {
	cfg, _ := doc.(map[string]any)
	return outboundListFinalmasks(cfg["outbounds"])
}

func templateFinalmasks(doc any) []any {
	cfg, _ := doc.(map[string]any)
	return append(outboundListFinalmasks(cfg["inbounds"]), outboundListFinalmasks(cfg["outbounds"])...)
}

// migrateDNSOutboundLegacyKeys rewrites stored dns outbounds once, because the
// core logs nonIPQuery/blockTypes as deprecated on every config load.
func migrateDNSOutboundLegacyKeys() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "DNSOutboundLegacyKeysFix"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := rewriteDNSOutboundLegacyKeys(setting.Value)
	if rErr != nil {
		log.Printf("DNSOutboundLegacyKeysFix: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "DNSOutboundLegacyKeysFix"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "DNSOutboundLegacyKeysFix"}).Error
	})
}

// rewriteDNSOutboundLegacyKeys turns a dns outbound's legacy nonIPQuery and
// blockTypes into rules, in the order the core's legacy builder used.
func rewriteDNSOutboundLegacyKeys(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	outbounds, ok := cfg["outbounds"].([]any)
	if !ok {
		return raw, false, nil
	}
	changed := false
	for _, ob := range outbounds {
		obj, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		if proto, _ := obj["protocol"].(string); !strings.EqualFold(proto, "dns") {
			continue
		}
		settings, _ := obj["settings"].(map[string]any)
		if settings == nil {
			continue
		}
		nonIPQuery, hasMode := settings["nonIPQuery"]
		blockTypes, hasTypes := settings["blockTypes"]
		// JSON null is absent to the core, which decides on nil pointers.
		hasMode = hasMode && nonIPQuery != nil
		hasTypes = hasTypes && blockTypes != nil
		if !hasMode && !hasTypes {
			continue
		}
		// The core refuses legacy keys next to real rules, so existing rules win.
		if rules, hasRules := settings["rules"]; !hasRules || rules == nil {
			settings["rules"] = legacyDNSOutboundRules(dnsNonIPQueryMode(nonIPQuery), legacyDNSBlockTypes(blockTypes))
		}
		delete(settings, "nonIPQuery")
		delete(settings, "blockTypes")
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

// dnsNonIPQueryMode reports the mode the core resolved: everything but drop and
// skip meant reject, and any other value never loaded in the first place.
func dnsNonIPQueryMode(value any) string {
	mode, _ := value.(string)
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "drop" || mode == "skip" {
		return mode
	}
	return "reject"
}

// legacyDNSBlockTypes accepts every shape the old card could save: a list, a
// bare number, or a comma-separated string, minus the qTypes the core rejects.
func legacyDNSBlockTypes(value any) []int {
	items, ok := value.([]any)
	if !ok && value != nil {
		items = []any{value}
	}
	var out []int
	for _, item := range items {
		for _, part := range strings.Split(fmt.Sprint(item), ",") {
			qType, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || qType < 0 || qType > 65535 {
				continue
			}
			out = append(out, qType)
		}
	}
	return out
}

// legacyDNSOutboundRules mirrors the core's own legacy dns policy: the blocked
// qTypes, then the hijack, then the mode's answer for everything else.
func legacyDNSOutboundRules(mode string, blockTypes []int) []any {
	rules := make([]any, 0, 3)
	if len(blockTypes) > 0 {
		rule := map[string]any{"action": "drop", "qType": dnsQTypeValue(blockTypes)}
		if mode == "reject" {
			rule["action"] = "return"
			rule["rCode"] = 5
		}
		rules = append(rules, rule)
	}
	rules = append(rules, map[string]any{"action": "hijack", "qType": "1,28"})
	fallback := map[string]any{"action": "direct"}
	switch mode {
	case "reject":
		fallback["action"] = "return"
		fallback["rCode"] = 5
	case "drop":
		fallback["action"] = "drop"
	}
	return append(rules, fallback)
}

// dnsQTypeValue keeps a lone qType a number the way the core marshals one, except
// 0: the core drops a numeric 0, and a rule with no qTypes matches every query.
func dnsQTypeValue(blockTypes []int) any {
	if len(blockTypes) == 1 && blockTypes[0] != 0 {
		return blockTypes[0]
	}
	parts := make([]string, 0, len(blockTypes))
	for _, qType := range blockTypes {
		parts = append(parts, strconv.Itoa(qType))
	}
	return strings.Join(parts, ",")
}

// migrateDNSOutboundQTypeZero repairs the numeric qType 0 that 3.8.0's legacy-keys
// seeder stored, which that seeder's own history row keeps it from revisiting.
func migrateDNSOutboundQTypeZero() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "DNSOutboundQTypeZeroFix"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := RewriteDNSOutboundQTypeZero(setting.Value)
	if rErr != nil {
		log.Printf("DNSOutboundQTypeZeroFix: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "DNSOutboundQTypeZeroFix"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "DNSOutboundQTypeZeroFix"}).Error
	})
}

// RewriteDNSOutboundQTypeZero spells a dns rule's numeric qType 0 as "0", the one
// form the core reads as query type 0 rather than as every query.
func RewriteDNSOutboundQTypeZero(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	outbounds, _ := cfg["outbounds"].([]any)
	changed := false
	for _, ob := range outbounds {
		obj, _ := ob.(map[string]any)
		if proto, _ := obj["protocol"].(string); !strings.EqualFold(proto, "dns") {
			continue
		}
		settings, _ := obj["settings"].(map[string]any)
		rules, _ := settings["rules"].([]any)
		for _, r := range rules {
			rule, _ := r.(map[string]any)
			if qType, ok := rule["qType"].(float64); ok && qType == 0 {
				rule["qType"] = "0"
				changed = true
			}
		}
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

// splitDuplicateDnsAllowTags repairs templates in which the panel gave its private-DNS rules
// for several ports one ruleTag, which the core refuses to start with.
func splitDuplicateDnsAllowTags() error {
	return rewriteStoredTemplate("DnsAllowRuleTagFix", rewriteDuplicateDnsAllowTags)
}

// removeStoredRoutingScript drops the routing script v3.10.0 could store. The core refuses one beside
// rules, so the panel already ignored it at every start and refused each save of the template.
func removeStoredRoutingScript() error {
	return rewriteStoredTemplate("RoutingScriptRemoved", func(raw string) (string, bool, error) {
		if strings.TrimSpace(raw) == "" {
			return raw, false, nil
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return raw, false, err
		}
		routing, _ := cfg["routing"].(map[string]any)
		script, ok := routing["script"]
		if !ok {
			return raw, false, nil
		}
		delete(routing, "script")
		out, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return raw, false, err
		}
		log.Printf("RoutingScriptRemoved: dropped routing script %v, xray-core refuses it beside routing rules", script)
		return string(out), true, nil
	})
}

// rewriteStoredTemplate runs a one-time repair on the saved Xray template and records the seeder.
func rewriteStoredTemplate(seederName string, rewrite func(raw string) (string, bool, error)) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var setting model.Setting
		err := tx.Where("key = ?", "xrayTemplateConfig").First(&setting).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		updated, changed, rErr := rewrite(setting.Value)
		if rErr != nil {
			log.Printf("%s: skip (invalid xrayTemplateConfig json): %v", seederName, rErr)
		}
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: seederName}).Error
	})
}

func rewriteDuplicateDnsAllowTags(raw string) (string, bool, error) {
	const managedTag = "xui-dns-allow"
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	routing, _ := cfg["routing"].(map[string]any)
	rules, _ := routing["rules"].([]any)
	used := make(map[string]bool, len(rules))
	for _, r := range rules {
		rule, _ := r.(map[string]any)
		if tag, _ := rule["ruleTag"].(string); tag != managedTag {
			used[tag] = true
		}
	}
	changed := false
	for _, r := range rules {
		rule, _ := r.(map[string]any)
		if tag, _ := rule["ruleTag"].(string); tag != managedTag {
			continue
		}
		if !used[managedTag] {
			used[managedTag] = true
			continue
		}
		changed = true
		port, _ := rule["port"].(string)
		if tag := managedTag + "-" + port; port != "" && !used[tag] {
			used[tag] = true
			rule["ruleTag"] = tag
			continue
		}
		delete(rule, "ruleTag")
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

func normalizeSettingPaths() error {
	pathKeys := []string{"webBasePath", "subPath", "subJsonPath", "subClashPath"}
	var rows []model.Setting
	if err := db.Where("key IN ?", pathKeys).Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		fixed := row.Value
		if !strings.HasPrefix(fixed, "/") {
			fixed = "/" + fixed
		}
		if !strings.HasSuffix(fixed, "/") {
			fixed += "/"
		}
		if fixed == row.Value {
			continue
		}
		if err := db.Model(&model.Setting{}).Where("id = ?", row.Id).
			Update("value", fixed).Error; err != nil {
			return err
		}
	}
	return nil
}

func normalizeInboundClientTgId() error {
	var inbounds []model.Inbound
	if err := db.Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, inbound := range inbounds {
			if strings.TrimSpace(inbound.Settings) == "" {
				continue
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
				log.Printf("InboundClientTgIdFix: skip inbound %d (invalid settings json): %v", inbound.Id, err)
				continue
			}
			clients, ok := settings["clients"].([]any)
			if !ok {
				continue
			}
			mutated := false
			for i, raw := range clients {
				obj, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				tgRaw, present := obj["tgId"]
				if !present {
					continue
				}
				v, isFloat := tgRaw.(float64)
				if isFloat && !math.IsNaN(v) && !math.IsInf(v, 0) && v == math.Trunc(v) {
					continue
				}
				obj["tgId"] = int64(0)
				if s, isStr := tgRaw.(string); isStr {
					if id, err := strconv.ParseInt(strings.ReplaceAll(strings.TrimSpace(s), " ", ""), 10, 64); err == nil {
						obj["tgId"] = id
					}
				}
				clients[i] = obj
				mutated = true
			}
			if !mutated {
				continue
			}
			settings["clients"] = clients
			newSettings, err := json.MarshalIndent(settings, "", "  ")
			if err != nil {
				log.Printf("InboundClientTgIdFix: skip inbound %d (marshal failed): %v", inbound.Id, err)
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
				Update("settings", string(newSettings)).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "InboundClientTgIdFix2"}).Error
	})
}

func normalizeInboundClientSubId() error {
	var inbounds []model.Inbound
	if err := db.Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, inbound := range inbounds {
			if strings.TrimSpace(inbound.Settings) == "" {
				continue
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
				log.Printf("InboundClientSubIdFix: skip inbound %d (invalid settings json): %v", inbound.Id, err)
				continue
			}
			clients, ok := settings["clients"].([]any)
			if !ok {
				continue
			}
			mutated := false
			for i, raw := range clients {
				obj, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				existing, _ := obj["subId"].(string)
				if strings.TrimSpace(existing) != "" {
					continue
				}
				obj["subId"] = random.NumLower(16)
				clients[i] = obj
				mutated = true
			}
			if !mutated {
				continue
			}
			settings["clients"] = clients
			newSettings, err := json.MarshalIndent(settings, "", "  ")
			if err != nil {
				log.Printf("InboundClientSubIdFix: skip inbound %d (marshal failed): %v", inbound.Id, err)
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
				Update("settings", string(newSettings)).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "InboundClientSubIdFix"}).Error
	})
}

func normalizeInboundClientsArray() error {
	var inbounds []model.Inbound
	if err := db.Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, inbound := range inbounds {
			if strings.TrimSpace(inbound.Settings) == "" {
				continue
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
				log.Printf("InboundClientsArrayFix: skip inbound %d (invalid settings json): %v", inbound.Id, err)
				continue
			}
			raw, exists := settings["clients"]
			if !exists || raw != nil {
				continue
			}
			settings["clients"] = []any{}
			newSettings, err := json.MarshalIndent(settings, "", "  ")
			if err != nil {
				log.Printf("InboundClientsArrayFix: skip inbound %d (marshal failed): %v", inbound.Id, err)
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).
				Update("settings", string(newSettings)).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "InboundClientsArrayFix"}).Error
	})
}

func normalizeFreedomFinalRules() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRulesReverseFix"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := rewriteFreedomFinalRules(setting.Value)
	if rErr != nil {
		log.Printf("FreedomFinalRulesReverseFix: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRulesReverseFix"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRulesReverseFix"}).Error
	})
}

func rewriteFreedomFinalRules(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	outbounds, ok := cfg["outbounds"].([]any)
	if !ok {
		return raw, false, nil
	}
	changed := false
	for _, ob := range outbounds {
		obj, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		if proto, _ := obj["protocol"].(string); !strings.EqualFold(proto, "freedom") {
			continue
		}
		settings, ok := obj["settings"].(map[string]any)
		if !ok {
			continue
		}
		if !isLegacyPrivateOnlyFinalRules(settings["finalRules"]) {
			continue
		}
		settings["finalRules"] = []any{map[string]any{"action": "allow"}}
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

func isLegacyPrivateOnlyFinalRules(v any) bool {
	rules, ok := v.([]any)
	if !ok || len(rules) != 1 {
		return false
	}
	rule, ok := rules[0].(map[string]any)
	if !ok {
		return false
	}
	if action, _ := rule["action"].(string); action != "allow" {
		return false
	}
	ips, ok := rule["ip"].([]any)
	if !ok || len(ips) != 1 {
		return false
	}
	if s, _ := ips[0].(string); s != "geoip:private" {
		return false
	}
	for k := range rule {
		if k != "action" && k != "ip" {
			return false
		}
	}
	return true
}

func isUnrestrictedFreedomFinalRules(v any, present bool) bool {
	if !present || v == nil {
		return true
	}
	rules, ok := v.([]any)
	return ok && len(rules) == 0
}

func hardenFreedomFinalRules() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRulesPrivateEgressBlock"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := rewriteFreedomFinalRulesPrivateEgress(setting.Value)
	if rErr != nil {
		log.Printf("FreedomFinalRulesPrivateEgressBlock: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRulesPrivateEgressBlock"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRulesPrivateEgressBlock"}).Error
	})
}

func rewriteFreedomFinalRulesPrivateEgress(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	outbounds, ok := cfg["outbounds"].([]any)
	if !ok {
		return raw, false, nil
	}
	changed := false
	for _, ob := range outbounds {
		obj, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		if proto, _ := obj["protocol"].(string); !strings.EqualFold(proto, "freedom") {
			continue
		}
		settings, ok := obj["settings"].(map[string]any)
		if !ok {
			continue
		}
		finalRules, present := settings["finalRules"]
		if !isUnrestrictedFreedomFinalRules(finalRules, present) &&
			!isAllowOnlyFinalRules(finalRules) &&
			!isLegacyPrivateOnlyFinalRules(finalRules) {
			continue
		}
		settings["finalRules"] = []any{
			map[string]any{"action": "block", "ip": []any{"geoip:private"}},
			map[string]any{"action": "allow"},
		}
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

func fixUppercaseFreedomFinalRules() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "UppercaseFreedomFinalRulesFix"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := rewriteUppercaseFreedomFinalRules(setting.Value)
	if rErr != nil {
		log.Printf("UppercaseFreedomFinalRulesFix: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "UppercaseFreedomFinalRulesFix"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "UppercaseFreedomFinalRulesFix"}).Error
	})
}

// Re-runs both finalRules rewrites, because the rows of the two seeders above it
// already exist on any panel that walked past a differently spelled outbound.
func rewriteUppercaseFreedomFinalRules(raw string) (string, bool, error) {
	if !hasNonLowercaseFreedomOutbound(raw) {
		return raw, false, nil
	}
	reversed, reversedChanged, err := rewriteFreedomFinalRules(raw)
	if err != nil {
		return raw, false, err
	}
	hardened, hardenedChanged, err := rewriteFreedomFinalRulesPrivateEgress(reversed)
	if err != nil {
		return raw, false, err
	}
	if !reversedChanged && !hardenedChanged {
		return raw, false, nil
	}
	return hardened, true, nil
}

func fixFreedomFinalRuleDelay() error {
	var setting model.Setting
	err := db.Model(model.Setting{}).Where("key = ?", "xrayTemplateConfig").First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return db.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRuleDelayFix"}).Error
	}
	if err != nil {
		return err
	}

	updated, changed, rErr := rewriteFreedomFinalRuleDelay(setting.Value)
	if rErr != nil {
		log.Printf("FreedomFinalRuleDelayFix: skip (invalid xrayTemplateConfig json): %v", rErr)
		return db.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRuleDelayFix"}).Error
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if changed {
			if err := tx.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").
				Update("value", updated).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "FreedomFinalRuleDelayFix"}).Error
	})
}

// xray-core 26.11.9 (#7329) renamed finalRules blockDelay to delay and refuses
// delay or logLevel on a rule that is not a block, which stops the core.
func rewriteFreedomFinalRuleDelay(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return raw, false, err
	}
	outbounds, _ := cfg["outbounds"].([]any)
	changed := false
	for _, ob := range outbounds {
		obj, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		if proto, _ := obj["protocol"].(string); !strings.EqualFold(proto, "freedom") {
			continue
		}
		settings, _ := obj["settings"].(map[string]any)
		rules, _ := settings["finalRules"].([]any)
		for _, r := range rules {
			rule, ok := r.(map[string]any)
			if !ok {
				continue
			}
			legacyDelay, hasLegacyDelay := rule["blockDelay"]
			if action, _ := rule["action"].(string); !strings.EqualFold(action, "block") {
				for _, key := range []string{"blockDelay", "delay", "logLevel"} {
					if _, present := rule[key]; present {
						delete(rule, key)
						changed = true
					}
				}
				continue
			}
			if hasLegacyDelay {
				delete(rule, "blockDelay")
				rule["delay"] = legacyDelay
				changed = true
			}
		}
	}
	if !changed {
		return raw, false, nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return raw, false, err
	}
	return string(out), true, nil
}

func hasNonLowercaseFreedomOutbound(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return false
	}
	outbounds, ok := cfg["outbounds"].([]any)
	if !ok {
		return false
	}
	for _, ob := range outbounds {
		obj, ok := ob.(map[string]any)
		if !ok {
			continue
		}
		if proto, _ := obj["protocol"].(string); strings.EqualFold(proto, "freedom") && proto != "freedom" {
			return true
		}
	}
	return false
}

func stripRealityFinalmaskTcp() error {
	var inbounds []model.Inbound
	if err := db.Find(&inbounds).Error; err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for i := range inbounds {
			updated, changed := stripRealityFinalmaskTcpFromStream(inbounds[i].StreamSettings)
			if !changed {
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", inbounds[i].Id).
				Update("stream_settings", updated).Error; err != nil {
				return err
			}
			log.Printf("InboundRealityFinalmaskTcpStrip: removed finalmask.tcp from REALITY inbound %d (%s)", inbounds[i].Id, inbounds[i].Tag)
		}
		return tx.Create(&model.HistoryOfSeeders{SeederName: "InboundRealityFinalmaskTcpStrip"}).Error
	})
}

func stripRealityFinalmaskTcpFromStream(raw string) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return raw, false
	}
	var stream map[string]any
	if err := json.Unmarshal([]byte(raw), &stream); err != nil {
		return raw, false
	}
	if sec, _ := stream["security"].(string); sec != "reality" {
		return raw, false
	}
	finalmask, ok := stream["finalmask"].(map[string]any)
	if !ok {
		return raw, false
	}
	if tcp, _ := finalmask["tcp"].([]any); len(tcp) == 0 {
		return raw, false
	}
	delete(finalmask, "tcp")
	if len(finalmask) == 0 {
		delete(stream, "finalmask")
	}
	out, err := json.Marshal(stream)
	if err != nil {
		return raw, false
	}
	return string(out), true
}

func isAllowOnlyFinalRules(v any) bool {
	rules, ok := v.([]any)
	if !ok || len(rules) != 1 {
		return false
	}
	rule, ok := rules[0].(map[string]any)
	if !ok {
		return false
	}
	if action, _ := rule["action"].(string); action != "allow" {
		return false
	}
	for k := range rule {
		if k != "action" {
			return false
		}
	}
	return true
}

func seedClientsFromInboundJSON() error {
	var inbounds []model.Inbound
	if err := db.Find(&inbounds).Error; err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		byEmail := map[string]*model.ClientRecord{}

		var existing []model.ClientRecord
		if err := tx.Find(&existing).Error; err != nil {
			return err
		}
		for i := range existing {
			byEmail[existing[i].Email] = &existing[i]
		}

		for _, inbound := range inbounds {
			if strings.TrimSpace(inbound.Settings) == "" {
				continue
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
				log.Printf("ClientsTable seed: skip inbound %d (invalid settings json): %v", inbound.Id, err)
				continue
			}
			rawList, ok := settings["clients"].([]any)
			if !ok {
				continue
			}

			for _, raw := range rawList {
				obj, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				model.NormalizeLegacyClientFields(obj)
				// Releases before 3.1.0 served a client whose JSON carries no
				// switch; only an explicit false means disabled.
				if obj["enable"] == nil {
					obj["enable"] = true
				}
				blob, err := json.Marshal(obj)
				if err != nil {
					continue
				}
				var c model.Client
				if err := json.Unmarshal(blob, &c); err != nil {
					log.Printf("ClientsTable seed: skip client in inbound %d (unmarshal failed): %v; payload=%s",
						inbound.Id, err, string(blob))
					continue
				}
				email := strings.TrimSpace(c.Email)
				if email == "" {
					continue
				}
				incoming := c.ToRecord()

				row, dup := byEmail[email]
				if !dup {
					if err := tx.Create(incoming).Error; err != nil {
						return err
					}
					// gorm default:true drops enable=false on Create — restate (#6478).
					if !c.Enable {
						if err := tx.Model(&model.ClientRecord{}).Where("id = ?", incoming.Id).
							UpdateColumn("enable", false).Error; err != nil {
							return err
						}
						incoming.Enable = false
					}
					byEmail[email] = incoming
					row = incoming
				} else {
					conflicts := model.MergeClientRecord(row, incoming)
					for _, x := range conflicts {
						log.Printf("client merge: email=%s conflict on %s old=%v new=%v kept=%v",
							email, x.Field, x.Old, x.New, x.Kept)
					}
					if err := tx.Save(row).Error; err != nil {
						return err
					}
				}

				link := model.ClientInbound{
					ClientId:     row.Id,
					InboundId:    inbound.Id,
					FlowOverride: c.Flow,
				}
				if inbound.Protocol.HasClientPassword() {
					link.Password = c.Password
				}
				if err := tx.Where("client_id = ? AND inbound_id = ?", row.Id, inbound.Id).
					FirstOrCreate(&link).Error; err != nil {
					return err
				}
			}
		}

		return tx.Create(&model.HistoryOfSeeders{SeederName: "ClientsTable"}).Error
	})
}

func seedApiTokens() error {
	empty, err := isTableEmpty("api_tokens")
	if err != nil {
		return err
	}
	if empty {
		var legacy model.Setting
		err := db.Model(model.Setting{}).Where("key = ?", "apiToken").First(&legacy).Error
		if err == nil && legacy.Value != "" {
			row := &model.ApiToken{
				Name:    "default",
				Token:   legacy.Value,
				Enabled: true,
			}
			if err := db.Create(row).Error; err != nil {
				log.Printf("Error migrating legacy apiToken: %v", err)
				return err
			}
		}
	}
	return db.Create(&model.HistoryOfSeeders{SeederName: "ApiTokensTable"}).Error
}

func hashExistingApiTokens() error {
	var rows []*model.ApiToken
	if err := db.Find(&rows).Error; err != nil {
		return err
	}
	for _, r := range rows {
		if crypto.IsSHA256Hex(r.Token) {
			continue
		}
		hashed := crypto.HashTokenSHA256(r.Token)
		if err := db.Model(model.ApiToken{}).Where("id = ?", r.Id).Update("token", hashed).Error; err != nil {
			log.Printf("Error hashing api token %d: %v", r.Id, err)
			return err
		}
	}
	return db.Create(&model.HistoryOfSeeders{SeederName: "ApiTokensHash"}).Error
}

func isTableEmpty(tableName string) (bool, error) {
	var count int64
	err := db.Table(tableName).Count(&count).Error
	return count == 0, err
}

func InitDB(dbPath string) error {
	return InitDBBeforePublish(dbPath, nil)
}

// InitDBBeforePublish initializes a replacement pool and runs finish before
// making it visible to requests and jobs. If finish fails, the initialized
// pool is still published so the panel can report the error and recover.
func InitDBBeforePublish(dbPath string, finish func(*gorm.DB) error) error {
	return openDB(dbPath, true, nil, finish)
}

// InitDB completes startup or recovery on a fenced connection before publishing the pool.
func (l *MaintenanceLease) InitDB(dbPath string, finish func(*gorm.DB) error) error {
	return openDB(dbPath, true, l, finish)
}

// OpenInitializedDB opens a pool for routine CLI work while a panel owns the schema.
func OpenInitializedDB(dbPath string) error {
	return openDB(dbPath, false, nil, nil)
}

func openDB(dbPath string, initialize bool, lease *MaintenanceLease, finish func(*gorm.DB) error) error {
	var gormLogger logger.Interface
	if config.IsDebug() {
		gormLogger = logger.New(
			log.New(os.Stdout, "\r\n", log.LstdFlags),
			logger.Config{
				SlowThreshold:             time.Second,
				LogLevel:                  logger.Info,
				IgnoreRecordNotFoundError: true,
				ParameterizedQueries:      true,
				Colorful:                  true,
			},
		)
	} else {
		gormLogger = logger.Discard
	}
	c := &gorm.Config{Logger: gormLogger, DisableForeignKeyConstraintWhenMigrating: true}

	// Reopening replaces the process pool; the replaced one would keep its file open.
	if err := CloseDB(); err != nil {
		log.Printf("close the replaced database pool: %v", err)
	}

	var err error
	switch config.GetDBKind() {
	case "postgres":
		dsn := config.GetDBDSN()
		if dsn == "" {
			return errors.New("XUI_DB_TYPE=postgres but XUI_DB_DSN is empty")
		}
		db, err = openPostgresWithRetry(dsn, c)
		if err != nil {
			return err
		}
	default:
		dir := filepath.Dir(dbPath)
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err = cleanupSQLiteBackupDirs(dir); err != nil {
			log.Printf("clean SQLite backup directories: %v", err)
		}

		sync := sqliteSynchronous()
		journal := sqliteJournalMode()
		dsn := dbPath + "?_journal_mode=" + journal + "&_busy_timeout=10000&_synchronous=" + sync + "&_txlock=immediate"
		db, err = gorm.Open(sqlite.Dialector{DriverName: panelSQLiteDriver, DSN: dsn}, c)
		if err != nil {
			return err
		}
		if err := restrictSQLiteFilePerms(dbPath); err != nil {
			log.Printf("restrict SQLite file permissions: %v", err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			return err
		}

		pragmas := []string{
			"PRAGMA journal_mode=" + journal,
			"PRAGMA busy_timeout=10000",
			"PRAGMA synchronous=" + sync,
			fmt.Sprintf("PRAGMA cache_size=-%d", envInt("XUI_DB_CACHE_MB", 32)*1024),
			fmt.Sprintf("PRAGMA mmap_size=%d", int64(envInt("XUI_DB_MMAP_MB", 256))*1024*1024),
			"PRAGMA temp_store=MEMORY",
		}
		for _, p := range pragmas {
			if _, err := sqlDB.ExecContext(context.Background(), p); err != nil {
				return err
			}
		}
	}

	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	var maxOpen, maxIdle int
	switch config.GetDBKind() {
	case "postgres":
		maxOpen = envInt("XUI_DB_MAX_OPEN_CONNS", 25)
		maxIdle = envInt("XUI_DB_MAX_IDLE_CONNS", 25)
	default:
		maxOpen = envInt("XUI_DB_MAX_OPEN_CONNS", 8)
		maxIdle = envInt("XUI_DB_MAX_IDLE_CONNS", 4)
	}
	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
	sqlDB.SetConnMaxLifetime(time.Hour)
	sqlDB.SetConnMaxIdleTime(30 * time.Minute)

	if err := runInitHooks(db); err != nil {
		return err
	}
	beginConfigRun(db)
	if !initialize {
		publishedDB.Store(db)
		connectionGeneration.Add(1)
		return nil
	}
	var finishErr error
	initializeOn := func(conn *gorm.DB) error {
		// The schema and seeder helpers use the private handle, never the published pool.
		pool := db
		db = conn
		defer func() { db = pool }()
		if lease != nil && conn.Name() == DialectPostgres {
			if _, err := PendingPostgresRestoreForSchema(conn); err != nil {
				return err
			}
		}
		if err := initModels(); err != nil {
			return err
		}
		isUsersEmpty, err := isTableEmpty("users")
		if err != nil {
			return err
		}
		if isUsersEmpty {
			if err := seedRandomSubscriptionPaths(); err != nil {
				return err
			}
		}
		if err := runSeeders(isUsersEmpty); err != nil {
			return err
		}
		if err := nameConfigData(conn); err != nil {
			return err
		}
		if finish != nil {
			finishErr = finish(conn)
		}
		if lease != nil {
			return finishErr
		}
		return nil
	}
	if lease == nil {
		err = initializeOn(db)
	} else {
		err = lease.WithPostgresWork(db, initializeOn)
	}
	if err != nil {
		return err
	}
	publishedDB.Store(db)
	connectionGeneration.Add(1)
	return finishErr
}

func normalizeApiTokenCreatedAtSeconds() error {
	return db.Model(&model.ApiToken{}).
		Where("created_at >= ?", model.ApiTokenUnixMillisecondsThreshold).
		UpdateColumn("created_at", gorm.Expr("created_at / ?", 1000)).Error
}

// Keep restore state in its own schema so a full archive can replace application
// schemas without dropping the admission barrier or depending on a local file.
func migratePostgresRestoreState(conn *gorm.DB) error {
	var exists bool
	if err := conn.Raw("SELECT to_regnamespace(?) IS NOT NULL", PostgresMaintenanceSchema).Scan(&exists).Error; err != nil {
		return err
	}
	if !exists {
		if err := conn.Exec("CREATE SCHEMA IF NOT EXISTS " + PostgresMaintenanceSchema).Error; err != nil {
			return err
		}
	}
	return conn.Exec("CREATE TABLE IF NOT EXISTS " + postgresRestoreStateTable +
		" (id smallint PRIMARY KEY CHECK (id = 1), app_schema text NOT NULL)").Error
}

func migrateApiTokenScopeAndExpiry() error {
	m := db.Migrator()
	if !m.HasColumn(&model.ApiToken{}, "Scope") {
		if err := m.AddColumn(&model.ApiToken{}, "Scope"); err != nil {
			return err
		}
	}
	if !m.HasColumn(&model.ApiToken{}, "ExpiresAt") {
		if err := m.AddColumn(&model.ApiToken{}, "ExpiresAt"); err != nil {
			return err
		}
	}
	return db.Model(&model.ApiToken{}).Where("scope IS NULL OR TRIM(scope) = ''").
		Updates(map[string]any{"scope": model.ApiScopeAdmin, "expires_at": 0}).Error
}

var postgresStartupDelays = [...]time.Duration{0, 2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second}

// openPostgresWithRetry retries the initial PostgreSQL connection with
// backoff so a database that starts slower than the panel (or drops out
// briefly) does not immediately kill the process and trip systemd's
// restart loop. Every failed attempt logs the real driver error, which
// used to be buried behind a generic startup failure.
func openPostgresWithRetry(dsn string, c *gorm.Config) (*gorm.DB, error) {
	delays := postgresStartupDelays
	var lastErr error
	for i, delay := range delays {
		if delay > 0 {
			time.Sleep(delay)
		}
		conn, err := gorm.Open(postgres.Open(dsn), c)
		if err == nil {
			if i > 0 {
				log.Printf("postgres connection established on attempt %d/%d", i+1, len(delays))
			}
			return conn, nil
		}
		lastErr = err
		log.Printf("postgres connection attempt %d/%d failed: %v", i+1, len(delays), err)
	}
	return nil, fmt.Errorf("postgres unreachable after %d attempts: %w", len(delays), lastErr)
}

// The store holds client secrets, so it and its WAL/SHM side files stay
// owner-only. Best effort: a store the panel cannot chmod still opens.
func restrictSQLiteFilePerms(dbPath string) error {
	for _, name := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Chmod(name, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func sqliteJournalMode() string {
	switch strings.ToUpper(strings.TrimSpace(os.Getenv("XUI_DB_JOURNAL_MODE"))) {
	case "DELETE":
		return "DELETE"
	default:
		return "WAL"
	}
}

func backupSQLiteStepPages() int {
	if sqliteJournalMode() == "DELETE" {
		return 128
	}
	return -1
}

func cleanupSQLiteBackupDirs(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), sqliteBackupDirPrefix) {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func sqliteSynchronous() string {
	switch strings.ToUpper(strings.TrimSpace(os.Getenv("XUI_DB_SYNCHRONOUS"))) {
	case "OFF":
		return "OFF"
	case "NORMAL":
		return "NORMAL"
	case "EXTRA":
		return "EXTRA"
	default:
		return "FULL"
	}
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func CloseDB() error {
	if db != nil {
		sqlDB, err := db.DB()
		if err != nil {
			return err
		}
		return sqlDB.Close()
	}
	return nil
}

func GetDB() *gorm.DB {
	return publishedDB.Load()
}

func IsNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

func IsSQLiteDB(file io.ReaderAt) (bool, error) {
	signature := []byte("SQLite format 3\x00")
	buf := make([]byte, len(signature))
	_, err := file.ReadAt(buf, 0)
	if err != nil {
		return false, err
	}
	return bytes.Equal(buf, signature), nil
}

func BackupSQLite(dstPath string) (err error) {
	if IsPostgres() {
		return errors.New("sqlite backup is unavailable for PostgreSQL")
	}
	if db == nil {
		return errors.New("database is not initialized")
	}
	if _, err := os.Lstat(dstPath); err == nil {
		return fmt.Errorf("sqlite backup destination already exists: %s", dstPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(dstPath)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), backupSQLiteTimeout)
	defer cancel()

	sourceDB, err := db.DB()
	if err != nil {
		return err
	}
	sourceConn, err := sourceDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer sourceConn.Close()

	destinationDB, err := sql.Open("sqlite3", dstPath)
	if err != nil {
		return err
	}
	defer destinationDB.Close()
	destinationConn, err := destinationDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer destinationConn.Close()

	return sourceConn.Raw(func(sourceDriver any) error {
		source, ok := sourceDriver.(*sqlite3.SQLiteConn)
		if !ok {
			return fmt.Errorf("unexpected SQLite source connection type %T", sourceDriver)
		}
		return destinationConn.Raw(func(destinationDriver any) error {
			destination, ok := destinationDriver.(*sqlite3.SQLiteConn)
			if !ok {
				return fmt.Errorf("unexpected SQLite destination connection type %T", destinationDriver)
			}
			backup, err := destination.Backup("main", source, "main")
			if err != nil {
				return err
			}
			finished := false
			defer func() {
				if !finished {
					_ = backup.Finish()
				}
			}()
			for {
				done, err := backup.Step(backupSQLiteStepPages())
				if err != nil {
					return err
				}
				if done {
					finished = true
					return backup.Finish()
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
			}
		})
	})
}

// ReadSQLiteInboundsAndSettings reads a panel database file that is not the live one,
// so a restore can be judged before it replaces anything.
func ReadSQLiteInboundsAndSettings(dbPath string) ([]*model.Inbound, []model.Setting, error) {
	gdb, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return nil, nil, err
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, nil, err
	}
	defer sqlDB.Close()
	var inbounds []*model.Inbound
	if err := gdb.Order("id").Find(&inbounds).Error; err != nil {
		return nil, nil, err
	}
	var settings []model.Setting
	if err := gdb.Find(&settings).Error; err != nil {
		return nil, nil, err
	}
	return inbounds, settings, nil
}

func ValidateSQLiteDB(dbPath string) error {
	if _, err := os.Stat(dbPath); err != nil {
		return err
	}
	gdb, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return err
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	var res string
	if err := gdb.Raw("PRAGMA integrity_check;").Scan(&res).Error; err != nil {
		return err
	}
	if res != "ok" {
		return errors.New("sqlite integrity check failed: " + res)
	}
	return nil
}
