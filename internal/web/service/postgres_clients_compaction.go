package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

const (
	postgresClientsTable                = "public.clients"
	postgresClientsLockKey        int64 = 0x337875636c69656e
	postgresClientsWaitTimeout          = 5
	postgresClientsMinRelation          = int64(128 << 20)
	postgresClientsMinFreePercent       = 70.0
	postgresClientsMinFreeBytes         = int64(64 << 20)
	postgresClientsDiskReserve          = int64(256 << 20)
	postgresClientsMinFreeDrop          = 0.25
	postgresClientsLongTx               = 30 * time.Second
	postgresClientsTimeBudget           = 30 * time.Minute
	postgresClientsMinRepackMajor       = 1
	postgresClientsMinRepackMinor       = 5
	postgresClientsMinRepackPatch       = 2
)

const (
	PostgresClientsCompactionSkipped   = "skipped"
	PostgresClientsCompactionCompacted = "compacted"
	PostgresClientsCompactionFailed    = "failed"
)

// PostgresClientsCompactionResult is one diagnostic record without client data.
type PostgresClientsCompactionResult struct {
	Outcome             string
	Reason              string
	Detail              string
	Duration            time.Duration
	RelationBytesBefore int64
	RelationBytesAfter  int64
	HeapBytesBefore     int64
	HeapBytesAfter      int64
	FreeBytesBefore     int64
	FreeBytesAfter      int64
	FreePercentBefore   float64
	FreePercentAfter    float64
}

type postgresClientsApprox struct {
	tableLen          int64
	approxFreeBytes   int64
	approxFreePercent float64
}

type postgresClientsIndexState struct {
	hasQualifying bool
	hasPrimary    bool
	indexCount    int64
}

type postgresClientsCompactor struct {
	db                   *gorm.DB
	dsn                  string
	now                  func() time.Time
	lookPath             func(string) (string, error)
	evalSymlinks         func(string) (string, error)
	runCommand           func(context.Context, string, []string, []string) (string, error)
	databaseRestoring    func() bool
	backupActive         func() bool
	beginWork            func() (func(), bool)
	workContext          func(time.Duration) (context.Context, context.CancelFunc)
	connectionGeneration func() uint64
	serverContextErr     func() error
	statfs               func(string) (int64, error)
	localDataDir         func(int) (string, error)
	diskCheck            func(context.Context, *sql.DB, *pgx.Conn, int64, int64, int) error

	minRelationBytes int64
	minFreePercent   float64
	minFreeBytes     int64
	diskReserveBytes int64
	longTransaction  time.Duration
	timeBudget       time.Duration
}

var (
	errPostgresDiskUnverified   = errors.New("postgres filesystem headroom is unverified")
	errPostgresDiskInsufficient = errors.New("postgres filesystem has insufficient free space")
	errPostgresDataDir          = errors.New("local postgres data directory could not be verified")
	postgresBackupActivity      atomic.Int64
)

func postgresBackupActive() bool {
	return postgresBackupActivity.Load() > 0
}

func newPostgresClientsCompactor() *postgresClientsCompactor {
	return &postgresClientsCompactor{
		now:                  time.Now,
		lookPath:             exec.LookPath,
		evalSymlinks:         filepath.EvalSymlinks,
		runCommand:           runPostgresClientsCompactionCommand,
		databaseRestoring:    databaseRestoring,
		backupActive:         postgresBackupActive,
		beginWork:            BeginDatabaseWork,
		workContext:          databaseWorkContext,
		connectionGeneration: database.ConnectionGeneration,
		serverContextErr:     serverContextErr,
		statfs:               postgresFilesystemFree,
		localDataDir:         readLocalPostgresDataDirectory,
		minRelationBytes:     postgresClientsMinRelation,
		minFreePercent:       postgresClientsMinFreePercent,
		minFreeBytes:         postgresClientsMinFreeBytes,
		diskReserveBytes:     postgresClientsDiskReserve,
		longTransaction:      postgresClientsLongTx,
		timeBudget:           postgresClientsTimeBudget,
	}
}

// RunPostgresClientsCompaction checks and conservatively compacts public.clients on PostgreSQL.
func RunPostgresClientsCompaction(ctx context.Context) PostgresClientsCompactionResult {
	return newPostgresClientsCompactor().run(ctx)
}

func (c *postgresClientsCompactor) run(parent context.Context) PostgresClientsCompactionResult {
	started := c.now()
	result := PostgresClientsCompactionResult{}
	finish := func(outcome, reason string) PostgresClientsCompactionResult {
		result.Outcome, result.Reason = outcome, reason
		result.Duration = max(c.now().Sub(started), 0)
		return result
	}
	if !database.IsPostgres() {
		return finish(PostgresClientsCompactionSkipped, "postgres_required")
	}
	db := c.db
	if db == nil {
		db = database.GetDB()
	}
	if db == nil || db.Name() != database.DialectPostgres {
		return finish(PostgresClientsCompactionSkipped, "postgres_required")
	}
	dsn := strings.TrimSpace(c.dsn)
	if dsn == "" {
		dsn = config.GetDBDSN()
	}
	local, err := postgresDSNIsLocal(dsn)
	if err != nil {
		return finish(PostgresClientsCompactionSkipped, "invalid_dsn")
	}
	if !local {
		return finish(PostgresClientsCompactionSkipped, "remote_database")
	}
	if c.backupActive() {
		return finish(PostgresClientsCompactionSkipped, "backup_active")
	}
	if c.databaseRestoring() {
		return finish(PostgresClientsCompactionSkipped, "database_maintenance_active")
	}
	endWork, admitted := c.beginWork()
	if !admitted {
		return finish(PostgresClientsCompactionSkipped, "database_maintenance_active")
	}
	defer endWork()
	if parent != nil && parent.Err() != nil {
		return finish(PostgresClientsCompactionSkipped, "canceled")
	}
	generation := c.connectionGeneration()
	ctx, cancel := c.workContext(c.timeBudget)
	defer cancel()
	if parent != nil {
		stopParent := context.AfterFunc(parent, cancel)
		defer stopParent()
	}
	if reason := c.interruptedReason(ctx, generation); reason != "" {
		return finish(interruptedOutcome(reason), reason)
	}
	ctx = watchPostgresClientsCompactionGeneration(ctx, generation, c.connectionGeneration)

	sqlDB, err := db.DB()
	if err != nil {
		return finish(PostgresClientsCompactionFailed, "database_unavailable")
	}
	lockConn, err := connectPostgresClientsLock(ctx, dsn)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "advisory_lock_connection_failed")
	}
	defer closePostgresClientsLock(lockConn)
	var locked bool
	if err := lockConn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", postgresClientsLockKey).Scan(&locked); err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "advisory_lock_failed")
	}
	if !locked {
		return finish(PostgresClientsCompactionSkipped, "advisory_lock_busy")
	}
	defer unlockPostgresClientsLock(lockConn)

	table, found, err := inspectPostgresClientsCatalog(ctx, sqlDB)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "table_inspection_failed")
	}
	if !found {
		return finish(PostgresClientsCompactionSkipped, "table_missing")
	}
	if table.relkind != "r" {
		return finish(PostgresClientsCompactionSkipped, "not_ordinary_table")
	}
	if conflict, err := postgresClientsConflictingLock(ctx, sqlDB, table.oid); err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionSkipped, "state_check_failed")
	} else if conflict {
		return finish(PostgresClientsCompactionSkipped, "conflicting_lock")
	}
	table.totalBytes, table.heapBytes, err = inspectPostgresClientsSizes(ctx, sqlDB, table.oid)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "table_inspection_failed")
	}
	if table.totalBytes < c.minRelationBytes {
		return finish(PostgresClientsCompactionSkipped, "relation_too_small")
	}
	if table.modifications <= 0 {
		return finish(PostgresClientsCompactionSkipped, "no_modification_history")
	}

	server, err := inspectPostgresServer(ctx, sqlDB)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "server_inspection_failed")
	}
	serverMajor := server.versionNum / 10000
	if server.address != "" && !localPostgresAddress(server.address) {
		return finish(PostgresClientsCompactionSkipped, "remote_database")
	}
	if reason := postgresServerSafetyReason(server); reason != "" {
		return finish(PostgresClientsCompactionSkipped, reason)
	}
	reason, err := c.preflightState(ctx, sqlDB, table.oid)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionSkipped, "state_check_failed")
	}
	if reason != "" {
		return finish(PostgresClientsCompactionSkipped, reason)
	}

	approx, extSchema, reason, err := c.readApprox(ctx, sqlDB)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "pgstattuple_check_failed")
	}
	if reason != "" {
		return finish(PostgresClientsCompactionSkipped, reason)
	}
	result.RelationBytesBefore = table.totalBytes
	result.HeapBytesBefore = table.heapBytes
	result.FreeBytesBefore = approx.approxFreeBytes
	result.FreePercentBefore = approx.approxFreePercent
	if reason := c.bloatSkipReason(table.totalBytes, approx); reason != "" {
		return finish(PostgresClientsCompactionSkipped, reason)
	}

	indexes, err := inspectPostgresClientsIndexes(ctx, sqlDB, table.oid)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "index_inspection_failed")
	}
	if !indexes.hasQualifying {
		return finish(PostgresClientsCompactionSkipped, "missing_qualifying_unique_index")
	}
	isSuperuser, ownerOK, err := inspectPostgresClientsOwnership(ctx, sqlDB, table.oid)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "ownership_check_failed")
	}
	if !ownerOK {
		return finish(PostgresClientsCompactionSkipped, "not_table_or_index_owner")
	}
	repackSchema, repackVersion, found, err := inspectPostgresRepackExtension(ctx, sqlDB)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "pg_repack_extension_check_failed")
	}
	if !found {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_extension_missing")
	}
	privileged, err := postgresRepackPrivileges(ctx, sqlDB, repackSchema)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "pg_repack_privilege_check_failed")
	}
	if !privileged {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_privileges_missing")
	}

	bin, err := c.lookPath("pg_repack")
	if err != nil || strings.TrimSpace(bin) == "" {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_binary_missing")
	}
	resolved, err := c.evalSymlinks(bin)
	if err != nil {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_binary_unverified")
	}
	pathMajor := pgRepackPathMajor(resolved)
	if pathMajor == "" {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_server_major_unverified")
	}
	if pathMajor != strconv.Itoa(serverMajor) {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_server_major_mismatch")
	}
	versionOut, err := c.runCommand(ctx, bin, []string{"--version"}, os.Environ())
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionSkipped, "pg_repack_version_unavailable")
	}
	clientVersion, clientParts, err := parsePgRepackVersion(versionOut)
	if err != nil {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_version_unverified")
	}
	if clientVersion != repackVersion {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_version_mismatch")
	}
	if !isSuperuser && versionLess(clientParts, [3]int{postgresClientsMinRepackMajor, postgresClientsMinRepackMinor, postgresClientsMinRepackPatch}) {
		return finish(PostgresClientsCompactionSkipped, "pg_repack_version_unsupported")
	}

	checkDisk := c.diskCheck
	if checkDisk == nil {
		checkDisk = c.checkDiskHeadroom
	}
	requiredDisk := postgresClientsRequiredDiskBytes(table.totalBytes, c.diskReserveBytes)
	if err := checkDisk(ctx, sqlDB, lockConn, table.oid, requiredDisk, serverMajor); err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		switch {
		case errors.Is(err, errPostgresDiskUnverified):
			return finish(PostgresClientsCompactionSkipped, "filesystem_unverified")
		case errors.Is(err, errPostgresDiskInsufficient):
			return finish(PostgresClientsCompactionSkipped, "insufficient_disk_space")
		default:
			return finish(PostgresClientsCompactionFailed, "disk_check_failed")
		}
	}
	if conflict, err := postgresClientsConflictingLock(ctx, sqlDB, table.oid); err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionSkipped, "state_check_failed")
	} else if conflict {
		return finish(PostgresClientsCompactionSkipped, "conflicting_lock")
	}
	if c.backupActive() {
		return finish(PostgresClientsCompactionSkipped, "backup_active")
	}
	env, _, err := pgConnEnv(dsn)
	if err != nil {
		return finish(PostgresClientsCompactionSkipped, "invalid_dsn")
	}
	var startedAt time.Time
	if err := sqlDB.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&startedAt); err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "server_time_unavailable")
	}

	output, err := c.runCommand(ctx, bin, postgresClientsRepackArgs(), env)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		result.Detail = sanitizeCompactionCommandError(err, output, env)
		return finish(PostgresClientsCompactionFailed, "pg_repack_failed")
	}
	if reason := c.interruptedReason(ctx, generation); reason != "" {
		return finish(interruptedOutcome(reason), reason)
	}

	var afterOID, afterHeap, afterTotal int64
	var afterRelkind string
	err = sqlDB.QueryRowContext(ctx, `SELECT c.oid::bigint, c.relkind, pg_relation_size(c.oid), pg_total_relation_size(c.oid)
		FROM pg_class c WHERE c.oid = to_regclass($1)`, postgresClientsTable).Scan(&afterOID, &afterRelkind, &afterHeap, &afterTotal)
	if errors.Is(err, sql.ErrNoRows) {
		return finish(PostgresClientsCompactionFailed, "post_repack_table_missing")
	}
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "post_repack_query_failed")
	}
	if afterRelkind != "r" {
		return finish(PostgresClientsCompactionFailed, "post_repack_table_invalid")
	}
	var rowCount int64
	if err := sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM public.clients").Scan(&rowCount); err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "post_repack_query_failed")
	}
	afterApprox, err := readPostgresClientsApprox(ctx, sqlDB, extSchema)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "post_repack_validation_failed")
	}
	afterIndexes, err := inspectPostgresClientsIndexes(ctx, sqlDB, afterOID)
	if err != nil {
		if reason := c.interruptedReason(ctx, generation); reason != "" {
			return finish(interruptedOutcome(reason), reason)
		}
		return finish(PostgresClientsCompactionFailed, "post_repack_index_check_failed")
	}
	result.RelationBytesAfter = afterTotal
	result.HeapBytesAfter = afterHeap
	result.FreeBytesAfter = afterApprox.approxFreeBytes
	result.FreePercentAfter = afterApprox.approxFreePercent
	if afterTotal >= table.totalBytes || afterHeap >= table.heapBytes {
		return finish(PostgresClientsCompactionFailed, "post_repack_relation_not_reduced")
	}
	if !afterIndexes.hasQualifying || (indexes.hasPrimary && !afterIndexes.hasPrimary) || afterIndexes.indexCount < indexes.indexCount {
		return finish(PostgresClientsCompactionFailed, "post_repack_index_missing")
	}
	var lastAnalyze sql.NullTime
	err = sqlDB.QueryRowContext(ctx, "SELECT last_analyze FROM pg_stat_user_tables WHERE relid = $1::oid", afterOID).Scan(&lastAnalyze)
	if err != nil || !lastAnalyze.Valid || lastAnalyze.Time.Before(startedAt) {
		if err != nil {
			if reason := c.interruptedReason(ctx, generation); reason != "" {
				return finish(interruptedOutcome(reason), reason)
			}
		}
		return finish(PostgresClientsCompactionFailed, "post_repack_analyze_missing")
	}
	if !postgresClientsFreeSpaceReduced(approx.approxFreeBytes, approx.approxFreePercent,
		approx.approxFreeBytes-afterApprox.approxFreeBytes, afterApprox.approxFreePercent) {
		return finish(PostgresClientsCompactionFailed, "post_repack_bloat_not_reduced")
	}

	return finish(PostgresClientsCompactionCompacted, "compacted")
}

func (c *postgresClientsCompactor) interruptedReason(ctx context.Context, generation uint64) string {
	switch {
	case c.connectionGeneration() != generation:
		return "connection_generation_changed"
	case c.databaseRestoring():
		return "database_maintenance_active"
	case c.serverContextErr() != nil:
		return "panel_shutdown"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case ctx.Err() != nil:
		return "canceled"
	default:
		return ""
	}
}

func interruptedOutcome(reason string) string {
	if reason == "timeout" {
		return PostgresClientsCompactionFailed
	}
	return PostgresClientsCompactionSkipped
}

func (c *postgresClientsCompactor) bloatSkipReason(relationBytes int64, approx postgresClientsApprox) string {
	if relationBytes < c.minRelationBytes {
		return "relation_too_small"
	}
	if approx.approxFreePercent < c.minFreePercent {
		return "below_free_percent_threshold"
	}
	if approx.approxFreeBytes < c.minFreeBytes {
		return "below_free_bytes_threshold"
	}
	return ""
}

type postgresClientsTableState struct {
	oid           int64
	relkind       string
	totalBytes    int64
	heapBytes     int64
	modifications int64
	deadTuples    int64
}

func inspectPostgresClientsCatalog(ctx context.Context, db *sql.DB) (postgresClientsTableState, bool, error) {
	var state postgresClientsTableState
	err := db.QueryRowContext(ctx, `SELECT c.oid::bigint, c.relkind,
		COALESCE(s.n_tup_upd, 0)::bigint + COALESCE(s.n_tup_del, 0)::bigint, COALESCE(s.n_dead_tup, 0)::bigint
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_stat_user_tables s ON s.relid = c.oid
		WHERE n.nspname = 'public' AND c.relname = 'clients'`).
		Scan(&state.oid, &state.relkind, &state.modifications, &state.deadTuples)
	if errors.Is(err, sql.ErrNoRows) {
		return state, false, nil
	}
	if err != nil {
		return state, false, err
	}
	return state, true, nil
}

func inspectPostgresClientsSizes(ctx context.Context, db *sql.DB, oid int64) (int64, int64, error) {
	var totalBytes, heapBytes int64
	err := db.QueryRowContext(ctx, `SELECT pg_total_relation_size(c.oid), pg_relation_size(c.oid)
		FROM pg_class c WHERE c.oid = $1::oid`, oid).Scan(&totalBytes, &heapBytes)
	return totalBytes, heapBytes, err
}

type postgresClientsServerState struct {
	versionNum  int
	inRecovery  bool
	archiveMode string
	address     string
}

func postgresServerSafetyReason(server postgresClientsServerState) string {
	if server.inRecovery {
		return "server_in_recovery"
	}
	if server.archiveMode != "off" {
		return "archive_mode_enabled"
	}
	return ""
}

func inspectPostgresServer(ctx context.Context, db *sql.DB) (postgresClientsServerState, error) {
	var state postgresClientsServerState
	err := db.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int,
		pg_is_in_recovery(), COALESCE(current_setting('archive_mode', true), ''),
		COALESCE(inet_server_addr()::text, '')`).
		Scan(&state.versionNum, &state.inRecovery, &state.archiveMode, &state.address)
	return state, err
}

func (c *postgresClientsCompactor) preflightState(ctx context.Context, db *sql.DB, oid int64) (string, error) {
	var replicas, slots int64
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM pg_stat_replication), (SELECT count(*) FROM pg_replication_slots)`).
		Scan(&replicas, &slots); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "replication_state_unavailable", nil
	}
	if replicas > 0 || slots > 0 {
		return "replication_or_slot_present", nil
	}
	var prepared bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_prepared_xacts WHERE database = current_database())").
		Scan(&prepared); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "transaction_state_unavailable", nil
	}
	if prepared {
		return "prepared_transaction_present", nil
	}
	var longTransaction bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_stat_activity
		WHERE pid <> pg_backend_pid() AND datname = current_database()
			AND xact_start IS NOT NULL
			AND xact_start < clock_timestamp() - make_interval(secs => $1))`, c.longTransaction.Seconds()).
		Scan(&longTransaction); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "transaction_state_unavailable", nil
	}
	if longTransaction {
		return "long_transaction_present", nil
	}
	conflict, err := postgresClientsConflictingLock(ctx, db, oid)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "lock_state_unavailable", nil
	}
	if conflict {
		return "conflicting_lock", nil
	}
	return "", nil
}

func postgresClientsConflictingLock(ctx context.Context, db *sql.DB, oid int64) (bool, error) {
	var conflict bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_locks l
		WHERE l.pid <> pg_backend_pid()
			AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND (l.relation = $1::oid OR l.relation IN (SELECT indexrelid FROM pg_index WHERE indrelid = $1::oid))
			AND (NOT l.granted OR l.mode NOT IN ('AccessShareLock', 'RowShareLock', 'RowExclusiveLock')))`, oid).Scan(&conflict)
	return conflict, err
}

func (c *postgresClientsCompactor) readApprox(ctx context.Context, db *sql.DB) (postgresClientsApprox, string, string, error) {
	var schema string
	err := db.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e
		JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'pgstattuple'`).Scan(&schema)
	if errors.Is(err, sql.ErrNoRows) {
		return postgresClientsApprox{}, "", "pgstattuple_unavailable", nil
	}
	if err != nil {
		return postgresClientsApprox{}, "", "", err
	}
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	var hasFunction, canExecute, canUseSchema, canScan bool
	if err := db.QueryRowContext(ctx, `SELECT to_regprocedure($1) IS NOT NULL,
		COALESCE(has_function_privilege(current_user, to_regprocedure($1), 'EXECUTE'), false),
		has_schema_privilege(current_user, $2, 'USAGE'),
		COALESCE((SELECT rolsuper FROM pg_roles WHERE rolname = current_user), false)
			OR pg_has_role(current_user, 'pg_stat_scan_tables', 'USAGE')`,
		quotedSchema+".pgstattuple_approx(regclass)", schema).Scan(&hasFunction, &canExecute, &canUseSchema, &canScan); err != nil {
		return postgresClientsApprox{}, "", "", err
	}
	if !hasFunction {
		return postgresClientsApprox{}, "", "pgstattuple_unavailable", nil
	}
	if !canExecute || !canUseSchema || !canScan {
		return postgresClientsApprox{}, "", "pgstattuple_permission_denied", nil
	}
	approx, err := readPostgresClientsApprox(ctx, db, schema)
	if err != nil {
		if ctx.Err() != nil {
			return postgresClientsApprox{}, "", "", ctx.Err()
		}
		return postgresClientsApprox{}, "", "pgstattuple_failed", nil
	}
	return approx, schema, "", nil
}

func readPostgresClientsApprox(ctx context.Context, db *sql.DB, schema string) (postgresClientsApprox, error) {
	var out postgresClientsApprox
	query := fmt.Sprintf("SELECT table_len, approx_free_space, approx_free_percent FROM %s.pgstattuple_approx(to_regclass($1))",
		pgx.Identifier{schema}.Sanitize())
	err := db.QueryRowContext(ctx, query, postgresClientsTable).
		Scan(&out.tableLen, &out.approxFreeBytes, &out.approxFreePercent)
	return out, err
}

func inspectPostgresClientsIndexes(ctx context.Context, db *sql.DB, oid int64) (postgresClientsIndexState, error) {
	var state postgresClientsIndexState
	err := db.QueryRowContext(ctx, `SELECT
		EXISTS (
			SELECT 1 FROM pg_index i
			JOIN pg_class idx ON idx.oid = i.indexrelid
			JOIN pg_am am ON am.oid = idx.relam
			WHERE i.indrelid = $1::oid
				AND i.indisunique AND i.indisvalid AND i.indisready AND i.indislive
				AND i.indpred IS NULL AND i.indexprs IS NULL AND am.amname = 'btree'
				AND i.indnkeyatts > 0
				AND NOT EXISTS (
					SELECT 1 FROM unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
					LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
					WHERE k.ord <= i.indnkeyatts
						AND (a.attnum IS NULL OR a.attisdropped OR a.attnotnull IS NOT TRUE))
		),
		EXISTS (
			SELECT 1 FROM pg_index i
			WHERE i.indrelid = $1::oid
				AND i.indisprimary AND i.indisvalid AND i.indisready AND i.indislive
		),
		(SELECT count(*) FROM pg_index i WHERE i.indrelid = $1::oid)`, oid).
		Scan(&state.hasQualifying, &state.hasPrimary, &state.indexCount)
	return state, err
}

func inspectPostgresClientsOwnership(ctx context.Context, db *sql.DB, oid int64) (bool, bool, error) {
	var superuser, tableOwner, indexOwners bool
	err := db.QueryRowContext(ctx, `SELECT
		COALESCE(r.rolsuper, false),
		COALESCE(r.rolsuper, false) OR pg_has_role(current_user, c.relowner, 'USAGE'),
		NOT EXISTS (
			SELECT 1 FROM pg_index i JOIN pg_class idx ON idx.oid = i.indexrelid
			WHERE i.indrelid = c.oid
				AND NOT (COALESCE(r.rolsuper, false)
					OR pg_has_role(current_user, idx.relowner, 'USAGE'))
		)
		FROM pg_class c
		JOIN pg_roles r ON r.rolname = current_user
		WHERE c.oid = $1::oid`, oid).Scan(&superuser, &tableOwner, &indexOwners)
	if err != nil {
		return false, false, err
	}
	return superuser, tableOwner && indexOwners, nil
}

func inspectPostgresRepackExtension(ctx context.Context, db *sql.DB) (string, string, bool, error) {
	var schema, version string
	err := db.QueryRowContext(ctx, `SELECT n.nspname, e.extversion
		FROM pg_extension e
		JOIN pg_depend d ON d.refclassid = 'pg_extension'::regclass AND d.refobjid = e.oid AND d.deptype = 'e'
		JOIN pg_proc p ON d.classid = 'pg_proc'::regclass AND d.objid = p.oid
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE e.extname = 'pg_repack' AND p.proname = 'repack_swap'
		LIMIT 1`).Scan(&schema, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return schema, version, true, nil
}

func postgresRepackPrivileges(ctx context.Context, db *sql.DB, schema string) (bool, error) {
	var usage, create, tables, primaryKeys, functions bool
	err := db.QueryRowContext(ctx, `SELECT
		has_schema_privilege(current_user, n.oid, 'USAGE'),
		has_schema_privilege(current_user, n.oid, 'CREATE'),
		COALESCE(has_table_privilege(current_user, tbl.oid, 'SELECT'), false),
		COALESCE(has_table_privilege(current_user, pk.oid, 'SELECT'), false),
		NOT EXISTS (SELECT 1 FROM pg_proc p WHERE p.pronamespace = n.oid
			AND NOT has_function_privilege(current_user, p.oid, 'EXECUTE'))
		FROM pg_namespace n
		LEFT JOIN pg_class tbl ON tbl.relnamespace = n.oid AND tbl.relname = 'tables'
		LEFT JOIN pg_class pk ON pk.relnamespace = n.oid AND pk.relname = 'primary_keys'
		WHERE n.nspname = $1`, schema).
		Scan(&usage, &create, &tables, &primaryKeys, &functions)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return usage && create && tables && primaryKeys && functions, err
}

func postgresClientsRequiredDiskBytes(relationBytes, reserve int64) int64 {
	if relationBytes <= 0 || reserve < 0 || relationBytes > (math.MaxInt64-reserve)/2 {
		return math.MaxInt64
	}
	return relationBytes*2 + reserve
}

func postgresClientsFreeSpaceReduced(beforeBytes int64, beforePercent float64, freedBytes int64, afterPercent float64) bool {
	if beforeBytes <= 0 || freedBytes <= 0 || afterPercent >= beforePercent {
		return false
	}
	return float64(freedBytes) >= float64(beforeBytes)*postgresClientsMinFreeDrop
}

func postgresClientsRepackArgs() []string {
	return []string{
		"--no-superuser-check",
		"--no-kill-backend",
		"--wait-timeout=" + strconv.Itoa(postgresClientsWaitTimeout),
		"--table=" + postgresClientsTable,
	}
}

func postgresDSNIsLocal(dsn string) (bool, error) {
	u, err := url.Parse(strings.TrimSpace(dsn))
	if err != nil {
		return false, err
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return false, errors.New("unsupported PostgreSQL DSN scheme")
	}
	if strings.TrimPrefix(u.Path, "/") == "" {
		return false, errors.New("PostgreSQL DSN is missing a database name")
	}
	if queryHost := strings.TrimSpace(u.Query().Get("host")); queryHost != "" {
		for host := range strings.SplitSeq(queryHost, ",") {
			if !localPostgresHostname(host) {
				return false, nil
			}
		}
		return true, nil
	}
	return localPostgresHostname(u.Hostname()), nil
}

func localPostgresHostname(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" || host == "localhost" || host == "localhost.localdomain" {
		return true
	}
	if strings.HasPrefix(host, "/") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func localPostgresAddress(value string) bool {
	value = strings.TrimSpace(value)
	if index := strings.IndexByte(value, '/'); index >= 0 {
		value = value[:index]
	}
	ip := net.ParseIP(strings.Trim(value, "[]"))
	return ip != nil && ip.IsLoopback()
}

var pgRepackVersionPattern = regexp.MustCompile(`(?i)\bpg_repack\s+v?([0-9]+(\.[0-9]+)+)`)

func parsePgRepackVersion(output string) (string, [3]int, error) {
	var parts [3]int
	match := pgRepackVersionPattern.FindStringSubmatch(strings.TrimSpace(output))
	if len(match) != 3 {
		return "", parts, errors.New("unrecognized pg_repack version")
	}
	pieces := strings.Split(match[1], ".")
	for i, piece := range pieces {
		if i >= len(parts) {
			return "", parts, errors.New("invalid pg_repack version")
		}
		value, err := strconv.Atoi(piece)
		if err != nil || value < 0 {
			return "", parts, errors.New("invalid pg_repack version")
		}
		parts[i] = value
	}
	return match[1], parts, nil
}

func versionLess(got, want [3]int) bool {
	for i := range got {
		if got[i] != want[i] {
			return got[i] < want[i]
		}
	}
	return false
}

var pgRepackPathMajorPattern = regexp.MustCompile(`(/postgresql/|/pgsql-)([0-9]+)/bin/pg_repack(\.exe)?$`)

func pgRepackPathMajor(path string) string {
	match := pgRepackPathMajorPattern.FindStringSubmatch(filepath.ToSlash(filepath.Clean(path)))
	if len(match) != 4 {
		return ""
	}
	return match[2]
}

func runPostgresClientsCompactionCommand(ctx context.Context, name string, args, env []string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.WaitDelay = 5 * time.Second
	configurePostgresClientsCommandCancellation(cmd)
	var output strings.Builder
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	return output.String(), err
}

func sanitizeCompactionCommandError(err error, output string, env []string) string {
	message := strings.TrimSpace(output)
	if message == "" && err != nil {
		message = err.Error()
	}
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "PGPASSWORD="); ok && value != "" {
			message = strings.ReplaceAll(message, value, "[redacted]")
		}
	}
	message = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, message)
	message = strings.Join(strings.Fields(message), " ")
	runes := []rune(message)
	if len(runes) > 240 {
		message = string(runes[:240])
	}
	return message
}

func (r PostgresClientsCompactionResult) Diagnostic() string {
	line := fmt.Sprintf("postgres clients compaction: outcome=%s reason=%s duration_ms=%d relation_bytes_before=%d relation_bytes_after=%d heap_bytes_before=%d heap_bytes_after=%d free_bytes_before=%d free_bytes_after=%d free_percent_before=%.2f free_percent_after=%.2f",
		r.Outcome, r.Reason, r.Duration.Milliseconds(),
		r.RelationBytesBefore, r.RelationBytesAfter, r.HeapBytesBefore, r.HeapBytesAfter,
		r.FreeBytesBefore, r.FreeBytesAfter, r.FreePercentBefore, r.FreePercentAfter)
	if r.Detail != "" {
		line += " detail=" + strconv.Quote(r.Detail)
	}
	return line
}

func watchPostgresClientsCompactionGeneration(parent context.Context, generation uint64, current func() uint64) context.Context {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if current() != generation {
					cancel()
					return
				}
			}
		}
	}()
	return ctx
}

func connectPostgresClientsLock(ctx context.Context, dsn string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.RuntimeParams["application_name"] = "3x-ui-clients-maintenance"
	return pgx.ConnectConfig(ctx, cfg)
}

func unlockPostgresClientsLock(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var unlocked bool
	_ = conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", postgresClientsLockKey).Scan(&unlocked)
}

func closePostgresClientsLock(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}
