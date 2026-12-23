package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

const (
	postgresClientsBloatTable          = "public.clients"
	postgresClientsBloatMinRelation    = int64(128 << 20)
	postgresClientsBloatMinFreePercent = 70.0
	postgresClientsBloatMinFreeBytes   = int64(64 << 20)
	postgresClientsBloatTimeBudget     = 30 * time.Second
	postgresClientsBloatLockTimeout    = time.Second
)

const (
	PostgresClientsBloatSkipped    = "skipped"
	PostgresClientsBloatHealthy    = "healthy"
	PostgresClientsBloatUnverified = "unverified"
	PostgresClientsBloatDetected   = "bloat_detected"
	PostgresClientsBloatFailed     = "failed"
)

// PostgresClientsBloatResult holds read-only bloat diagnostics without client data.
type PostgresClientsBloatResult struct {
	Outcome            string
	Reason             string
	Duration           time.Duration
	RelationBytes      int64
	HeapBytes          int64
	IndexesBytes       int64
	LiveTuples         int64
	DeadTuples         int64
	UpdatedTuples      int64
	DeletedTuples      int64
	HotUpdatedTuples   int64
	StatsResetPresent  bool
	ApproxVerified     bool
	ApproxTableBytes   int64
	ApproxFreeBytes    int64
	ApproxFreePercent  float64
	ApproxTuplePercent float64
}

// Diagnostic renders one structured, secret-free diagnostic line.
func (r PostgresClientsBloatResult) Diagnostic() string {
	var b strings.Builder
	fmt.Fprintf(&b, "postgres clients bloat check: table=%s outcome=%s reason=%s duration_ms=%d",
		postgresClientsBloatTable, r.Outcome, r.Reason, r.Duration.Milliseconds())
	if r.RelationBytes > 0 {
		fmt.Fprintf(&b, " relation_bytes=%d heap_bytes=%d indexes_bytes=%d n_live_tup=%d n_dead_tup=%d n_tup_upd=%d n_tup_del=%d n_tup_hot_upd=%d stats_reset=%t",
			r.RelationBytes, r.HeapBytes, r.IndexesBytes,
			r.LiveTuples, r.DeadTuples, r.UpdatedTuples, r.DeletedTuples, r.HotUpdatedTuples,
			r.StatsResetPresent)
	}
	if r.ApproxVerified {
		fmt.Fprintf(&b, " approx_table_bytes=%d approx_free_bytes=%d approx_free_percent=%.2f approx_tuple_percent=%.2f",
			r.ApproxTableBytes, r.ApproxFreeBytes, r.ApproxFreePercent, r.ApproxTuplePercent)
	}
	switch r.Outcome {
	case PostgresClientsBloatDetected:
		b.WriteString(" action=operator_maintenance_recommended")
	case PostgresClientsBloatUnverified:
		b.WriteString(" action=verify_with_pgstattuple_approx")
	}
	return b.String()
}

type postgresClientsBloatApprox struct {
	tableBytes   int64
	tuplePercent float64
	freeBytes    int64
	freePercent  float64
}

type postgresClientsBloatStats struct {
	relkind           string
	relationBytes     int64
	heapBytes         int64
	indexesBytes      int64
	liveTuples        int64
	deadTuples        int64
	updatedTuples     int64
	deletedTuples     int64
	hotUpdatedTuples  int64
	statsResetPresent bool
}

type postgresClientsBloatDetector struct {
	db                   *gorm.DB
	now                  func() time.Time
	databaseRestoring    func() bool
	beginWork            func() (func(), bool)
	workContext          func(time.Duration) (context.Context, context.CancelFunc)
	connectionGeneration func() uint64
	serverContextErr     func() error

	minRelationBytes int64
	minFreePercent   float64
	minFreeBytes     int64
	timeBudget       time.Duration
	lockTimeout      time.Duration
}

func newPostgresClientsBloatDetector() *postgresClientsBloatDetector {
	return &postgresClientsBloatDetector{
		now:                  time.Now,
		databaseRestoring:    databaseRestoring,
		beginWork:            BeginDatabaseWork,
		workContext:          databaseWorkContext,
		connectionGeneration: database.ConnectionGeneration,
		serverContextErr:     serverContextErr,
		minRelationBytes:     postgresClientsBloatMinRelation,
		minFreePercent:       postgresClientsBloatMinFreePercent,
		minFreeBytes:         postgresClientsBloatMinFreeBytes,
		timeBudget:           postgresClientsBloatTimeBudget,
		lockTimeout:          postgresClientsBloatLockTimeout,
	}
}

// CheckPostgresClientsBloat inspects public.clients bloat on PostgreSQL in read-only mode.
func CheckPostgresClientsBloat(ctx context.Context) PostgresClientsBloatResult {
	return newPostgresClientsBloatDetector().run(ctx)
}

func (d *postgresClientsBloatDetector) run(parent context.Context) PostgresClientsBloatResult {
	started := d.now()
	result := PostgresClientsBloatResult{}
	finish := func(outcome, reason string) PostgresClientsBloatResult {
		result.Outcome, result.Reason = outcome, reason
		result.Duration = max(d.now().Sub(started), 0)
		return result
	}

	db := d.db
	if db == nil {
		if !database.IsPostgres() {
			return finish(PostgresClientsBloatSkipped, "postgres_required")
		}
		db = database.GetDB()
	}
	if db == nil || db.Name() != database.DialectPostgres {
		return finish(PostgresClientsBloatSkipped, "postgres_required")
	}
	if d.databaseRestoring() {
		return finish(PostgresClientsBloatSkipped, "database_maintenance_active")
	}
	endWork, admitted := d.beginWork()
	if !admitted {
		return finish(PostgresClientsBloatSkipped, "database_maintenance_active")
	}
	defer endWork()
	if parent != nil && parent.Err() != nil {
		return finish(PostgresClientsBloatSkipped, "canceled")
	}

	generation := d.connectionGeneration()
	budget := d.timeBudget
	if budget <= 0 {
		budget = postgresClientsBloatTimeBudget
	}
	ctx, cancel := d.workContext(budget)
	defer cancel()
	if parent != nil {
		stopParent := context.AfterFunc(parent, cancel)
		defer stopParent()
	}
	if reason := d.interruptedReason(ctx, generation); reason != "" {
		return finish(bloatInterruptedOutcome(reason), reason)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return finish(PostgresClientsBloatFailed, "database_unavailable")
	}
	tx, err := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return d.finishSQLFailure(ctx, generation, finish, err, "transaction_start_failed")
	}
	defer func() { _ = tx.Rollback() }()

	if err := applyPostgresReadOnlyTimeouts(ctx, tx, d.lockTimeout, budget); err != nil {
		return d.finishSQLFailure(ctx, generation, finish, err, "timeout_config_failed")
	}

	stats, found, err := inspectPostgresClientsBloatStats(ctx, tx)
	if err != nil {
		return d.finishSQLFailure(ctx, generation, finish, err, "table_inspection_failed")
	}
	if !found {
		return finish(PostgresClientsBloatSkipped, "table_missing")
	}
	if stats.relkind != "r" {
		return finish(PostgresClientsBloatSkipped, "not_ordinary_table")
	}
	result.RelationBytes = stats.relationBytes
	result.HeapBytes = stats.heapBytes
	result.IndexesBytes = stats.indexesBytes
	result.LiveTuples = stats.liveTuples
	result.DeadTuples = stats.deadTuples
	result.UpdatedTuples = stats.updatedTuples
	result.DeletedTuples = stats.deletedTuples
	result.HotUpdatedTuples = stats.hotUpdatedTuples
	result.StatsResetPresent = stats.statsResetPresent
	if reason := d.interruptedReason(ctx, generation); reason != "" {
		return finish(bloatInterruptedOutcome(reason), reason)
	}
	if stats.relationBytes < d.minRelationBytes {
		return finish(PostgresClientsBloatHealthy, "below_relation_size_threshold")
	}

	approx, unverifiedReason, err := inspectPostgresClientsApprox(ctx, tx)
	if err != nil {
		return d.finishSQLFailure(ctx, generation, finish, err, "pgstattuple_approx_failed")
	}
	if unverifiedReason != "" {
		return finish(PostgresClientsBloatUnverified, unverifiedReason)
	}
	result.ApproxVerified = true
	result.ApproxTableBytes = approx.tableBytes
	result.ApproxFreeBytes = approx.freeBytes
	result.ApproxFreePercent = approx.freePercent
	result.ApproxTuplePercent = approx.tuplePercent
	if reason := d.interruptedReason(ctx, generation); reason != "" {
		return finish(bloatInterruptedOutcome(reason), reason)
	}

	outcome, reason := d.classifyApprox(stats.relationBytes, approx)
	return finish(outcome, reason)
}

func (d *postgresClientsBloatDetector) classifyApprox(relationBytes int64, approx postgresClientsBloatApprox) (string, string) {
	if relationBytes < d.minRelationBytes {
		return PostgresClientsBloatHealthy, "below_relation_size_threshold"
	}
	if approx.freePercent < d.minFreePercent {
		return PostgresClientsBloatHealthy, "below_free_percent_threshold"
	}
	if approx.freeBytes < d.minFreeBytes {
		return PostgresClientsBloatHealthy, "below_free_bytes_threshold"
	}
	return PostgresClientsBloatDetected, "bloat_threshold_exceeded"
}

func (d *postgresClientsBloatDetector) finishSQLFailure(
	ctx context.Context,
	generation uint64,
	finish func(string, string) PostgresClientsBloatResult,
	err error,
	fallbackReason string,
) PostgresClientsBloatResult {
	if reason := d.interruptedReason(ctx, generation); reason != "" {
		return finish(bloatInterruptedOutcome(reason), reason)
	}
	if isPostgresSQLState(err, "55P03") {
		return finish(PostgresClientsBloatSkipped, "lock_timeout")
	}
	if isPostgresSQLState(err, "57014") {
		return finish(PostgresClientsBloatFailed, "timeout")
	}
	if fallbackReason == "pgstattuple_approx_failed" {
		if isPostgresSQLState(err, "42501") {
			return finish(PostgresClientsBloatUnverified, "pgstattuple_permission_denied")
		}
		return finish(PostgresClientsBloatUnverified, fallbackReason)
	}
	return finish(PostgresClientsBloatFailed, fallbackReason)
}

func (d *postgresClientsBloatDetector) interruptedReason(ctx context.Context, generation uint64) string {
	switch {
	case d.connectionGeneration() != generation:
		return "connection_generation_changed"
	case d.databaseRestoring():
		return "database_maintenance_active"
	case d.serverContextErr() != nil:
		return "panel_shutdown"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case ctx.Err() != nil:
		return "canceled"
	default:
		return ""
	}
}

func bloatInterruptedOutcome(reason string) string {
	if reason == "timeout" {
		return PostgresClientsBloatFailed
	}
	return PostgresClientsBloatSkipped
}

func applyPostgresReadOnlyTimeouts(ctx context.Context, tx *sql.Tx, lockTimeout, stmtTimeout time.Duration) error {
	if lockTimeout <= 0 {
		lockTimeout = postgresClientsBloatLockTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining > 0 && remaining < stmtTimeout {
			stmtTimeout = remaining
		}
	}
	lockMs := max(lockTimeout.Milliseconds(), int64(1))
	stmtMs := max(stmtTimeout.Milliseconds(), int64(1))
	_, err := tx.ExecContext(ctx,
		`SELECT set_config('lock_timeout', $1, true), set_config('statement_timeout', $2, true)`,
		strconv.FormatInt(lockMs, 10)+"ms",
		strconv.FormatInt(stmtMs, 10)+"ms",
	)
	return err
}

func inspectPostgresClientsBloatStats(ctx context.Context, tx *sql.Tx) (postgresClientsBloatStats, bool, error) {
	var stats postgresClientsBloatStats
	var statsReset sql.NullTime
	err := tx.QueryRowContext(ctx, `SELECT
		c.relkind::text,
		pg_total_relation_size(c.oid)::bigint,
		pg_relation_size(c.oid)::bigint,
		pg_indexes_size(c.oid)::bigint,
		COALESCE(s.n_live_tup, 0)::bigint,
		COALESCE(s.n_dead_tup, 0)::bigint,
		COALESCE(s.n_tup_upd, 0)::bigint,
		COALESCE(s.n_tup_del, 0)::bigint,
		COALESCE(s.n_tup_hot_upd, 0)::bigint,
		(SELECT d.stats_reset FROM pg_stat_database d WHERE d.datname = current_database())
	FROM pg_class c
	JOIN pg_namespace n ON n.oid = c.relnamespace
	LEFT JOIN pg_stat_user_tables s ON s.relid = c.oid
	WHERE n.nspname = 'public' AND c.relname = 'clients'`).Scan(
		&stats.relkind,
		&stats.relationBytes,
		&stats.heapBytes,
		&stats.indexesBytes,
		&stats.liveTuples,
		&stats.deadTuples,
		&stats.updatedTuples,
		&stats.deletedTuples,
		&stats.hotUpdatedTuples,
		&statsReset,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return stats, false, nil
	}
	if err != nil {
		return stats, false, err
	}
	stats.statsResetPresent = statsReset.Valid
	return stats, true, nil
}

func inspectPostgresClientsApprox(ctx context.Context, tx *sql.Tx) (postgresClientsBloatApprox, string, error) {
	var schema string
	var hasFunction, canUseSchema, canExecute bool
	err := tx.QueryRowContext(ctx, `SELECT
		n.nspname, d.objid IS NOT NULL,
		pg_catalog.has_schema_privilege(n.oid, 'USAGE'),
		COALESCE(pg_catalog.has_function_privilege(d.objid, 'EXECUTE'), false)
	FROM pg_catalog.pg_extension e
	JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
	LEFT JOIN pg_catalog.pg_proc p ON p.pronamespace = n.oid
		AND p.proname = 'pgstattuple_approx' AND p.prokind = 'f'
		AND p.pronargs = 1 AND p.proargtypes[0] = 'pg_catalog.regclass'::pg_catalog.regtype
	LEFT JOIN pg_catalog.pg_depend d ON d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass
		AND d.objid = p.oid AND d.refclassid = 'pg_catalog.pg_extension'::pg_catalog.regclass
		AND d.refobjid = e.oid AND d.deptype = 'e'
	WHERE e.extname = 'pgstattuple'`).Scan(&schema, &hasFunction, &canUseSchema, &canExecute)
	if errors.Is(err, sql.ErrNoRows) {
		return postgresClientsBloatApprox{}, "pgstattuple_not_installed", nil
	}
	if err != nil {
		return postgresClientsBloatApprox{}, "", err
	}
	if !hasFunction {
		return postgresClientsBloatApprox{}, "pgstattuple_approx_unavailable", nil
	}
	if !canUseSchema || !canExecute {
		return postgresClientsBloatApprox{}, "pgstattuple_permission_denied", nil
	}

	// Uses pgstattuple_approx only (VM/FSM-assisted); never runs exact pgstattuple().
	var out postgresClientsBloatApprox
	query := fmt.Sprintf("SELECT table_len, approx_tuple_percent, approx_free_space, approx_free_percent FROM %s.pgstattuple_approx(pg_catalog.to_regclass($1))",
		pgx.Identifier{schema}.Sanitize())
	if err := tx.QueryRowContext(ctx, query, postgresClientsBloatTable).Scan(
		&out.tableBytes, &out.tuplePercent, &out.freeBytes, &out.freePercent,
	); err != nil {
		return postgresClientsBloatApprox{}, "", err
	}
	return out, "", nil
}

func isPostgresSQLState(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}
