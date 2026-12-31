package service

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
)

const (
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
	// Table is the qualified table that was inspected, empty until it is found.
	Table string
	// Cause is the database error behind an outcome whose reason only names the step.
	Cause              string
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
		cmp.Or(r.Table, "clients"), r.Outcome, r.Reason, r.Duration.Milliseconds())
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
	if r.Cause != "" {
		fmt.Fprintf(&b, " error=%q", r.Cause)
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

// CheckPostgresClientsBloat inspects the bloat of the panel's clients table on PostgreSQL in read-only mode.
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

	schema, found, err := pgmaintenance.ClientsSchema(ctx, tx)
	if err != nil {
		return d.finishSQLFailure(ctx, generation, finish, err, "table_inspection_failed")
	}
	if !found {
		return finish(PostgresClientsBloatSkipped, "table_missing")
	}
	result.Table = schema + ".clients"
	stats, found, err := inspectPostgresClientsBloatStats(ctx, tx, schema)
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

	approx, unverifiedReason, err := inspectPostgresClientsApprox(ctx, tx, schema)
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
	return pgmaintenance.ClassifyBloat(relationBytes, pgmaintenance.BloatApprox{
		TableBytes:   approx.tableBytes,
		TuplePercent: approx.tuplePercent,
		FreeBytes:    approx.freeBytes,
		FreePercent:  approx.freePercent,
	}, pgmaintenance.Thresholds{
		MinRelationBytes: d.minRelationBytes,
		MinFreePercent:   d.minFreePercent,
		MinFreeBytes:     d.minFreeBytes,
	})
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
	if pgmaintenance.IsPostgresSQLState(err, "55P03") {
		return finish(PostgresClientsBloatSkipped, "lock_timeout")
	}
	if pgmaintenance.IsPostgresSQLState(err, "57014") {
		return finish(PostgresClientsBloatFailed, "timeout")
	}
	if fallbackReason == "pgstattuple_approx_failed" {
		if pgmaintenance.IsPostgresSQLState(err, "42501") {
			return finish(PostgresClientsBloatUnverified, "pgstattuple_permission_denied")
		}
		return withCause(finish(PostgresClientsBloatUnverified, fallbackReason), err)
	}
	return withCause(finish(PostgresClientsBloatFailed, fallbackReason), err)
}

func withCause(result PostgresClientsBloatResult, err error) PostgresClientsBloatResult {
	result.Cause = err.Error()
	return result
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
	return pgmaintenance.ApplyReadOnlyTimeouts(ctx, tx, lockTimeout, stmtTimeout)
}

func inspectPostgresClientsBloatStats(ctx context.Context, tx *sql.Tx, schema string) (postgresClientsBloatStats, bool, error) {
	stats, found, err := pgmaintenance.InspectBloatStatsIn(ctx, tx, schema)
	if err != nil || !found {
		return postgresClientsBloatStats{}, found, err
	}
	return postgresClientsBloatStats{
		relkind:           stats.Relkind,
		relationBytes:     stats.RelationBytes,
		heapBytes:         stats.HeapBytes,
		indexesBytes:      stats.IndexesBytes,
		liveTuples:        stats.LiveTuples,
		deadTuples:        stats.DeadTuples,
		updatedTuples:     stats.UpdatedTuples,
		deletedTuples:     stats.DeletedTuples,
		hotUpdatedTuples:  stats.HotUpdatedTuples,
		statsResetPresent: stats.StatsResetPresent,
	}, true, nil
}

func inspectPostgresClientsApprox(ctx context.Context, tx *sql.Tx, schema string) (postgresClientsBloatApprox, string, error) {
	approx, reason, err := pgmaintenance.InspectBloatApproxIn(ctx, tx, schema)
	if err != nil || reason != "" {
		return postgresClientsBloatApprox{}, reason, err
	}
	return postgresClientsBloatApprox{
		tableBytes:   approx.TableBytes,
		tuplePercent: approx.TuplePercent,
		freeBytes:    approx.FreeBytes,
		freePercent:  approx.FreePercent,
	}, "", nil
}
