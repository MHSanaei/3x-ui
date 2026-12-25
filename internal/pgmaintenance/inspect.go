package pgmaintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	TargetSchema = "public"
	TargetTable  = TargetSchema + ".clients"

	DetectorMinRelationBytes = int64(128 << 20)
	DetectorMinFreePercent   = 70.0
	DetectorMinFreeBytes     = int64(64 << 20)
	AutoMinRelationBytes     = int64(64 << 20)
	AutoMinFreePercent       = 50.0
	AutoMinFreeBytes         = int64(24 << 20)
	DetectionTimeout         = 30 * time.Second
	DetectionLockTimeout     = time.Second
	RepackParallelJobs       = 1
	RepackLockWaitSeconds    = 2
	RepackOverallTimeout     = 30 * time.Minute
	SuccessCooldownDuration  = 7 * 24 * time.Hour
	ScheduleGraceDuration    = 5 * time.Minute
)

const (
	BloatSkipped    = "skipped"
	BloatHealthy    = "healthy"
	BloatUnverified = "unverified"
	BloatDetected   = "bloat_detected"
	BloatFailed     = "failed"
)

// Thresholds are the three simultaneous conditions for retained clients bloat.
type Thresholds struct {
	MinRelationBytes int64
	MinFreePercent   float64
	MinFreeBytes     int64
}

var DetectorThresholds = Thresholds{
	MinRelationBytes: DetectorMinRelationBytes,
	MinFreePercent:   DetectorMinFreePercent,
	MinFreeBytes:     DetectorMinFreeBytes,
}

var AutoThresholds = Thresholds{
	MinRelationBytes: AutoMinRelationBytes,
	MinFreePercent:   AutoMinFreePercent,
	MinFreeBytes:     AutoMinFreeBytes,
}

// QueryRower matches *sql.Tx, *sql.Conn and *sql.DB.
type QueryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// BloatStats holds cheap catalog and cumulative statistics for public.clients.
type BloatStats struct {
	Relkind           string
	RelationBytes     int64
	HeapBytes         int64
	IndexesBytes      int64
	LiveTuples        int64
	DeadTuples        int64
	UpdatedTuples     int64
	DeletedTuples     int64
	HotUpdatedTuples  int64
	StatsResetPresent bool
}

// BloatApprox holds pgstattuple_approx metrics for public.clients.
type BloatApprox struct {
	TableBytes   int64
	TuplePercent float64
	FreeBytes    int64
	FreePercent  float64
}

// ClientsSchema names the schema an unqualified "clients" resolves to on q, which is how the
// panel's own queries find the table: a DSN with a search_path keeps it outside public.
func ClientsSchema(ctx context.Context, q QueryRower) (string, bool, error) {
	var schema string
	err := q.QueryRowContext(ctx, `SELECT n.nspname
	FROM pg_catalog.pg_class c
	JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	WHERE c.oid = pg_catalog.to_regclass('clients')`).Scan(&schema)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return schema, err == nil, err
}

// InspectBloatStats reads cheap catalog/statistics information without scanning the table.
func InspectBloatStats(ctx context.Context, q QueryRower) (BloatStats, bool, error) {
	return InspectBloatStatsIn(ctx, q, TargetSchema)
}

// InspectBloatStatsIn is InspectBloatStats for the clients table of another schema.
func InspectBloatStatsIn(ctx context.Context, q QueryRower, schema string) (BloatStats, bool, error) {
	var stats BloatStats
	var statsReset sql.NullTime
	err := q.QueryRowContext(ctx, `SELECT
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
	WHERE n.nspname = $1 AND c.relname = 'clients'`, schema).Scan(
		&stats.Relkind,
		&stats.RelationBytes,
		&stats.HeapBytes,
		&stats.IndexesBytes,
		&stats.LiveTuples,
		&stats.DeadTuples,
		&stats.UpdatedTuples,
		&stats.DeletedTuples,
		&stats.HotUpdatedTuples,
		&statsReset,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return stats, false, nil
	}
	if err != nil {
		return stats, false, err
	}
	stats.StatsResetPresent = statsReset.Valid
	return stats, true, nil
}

// InspectBloatApprox verifies the extension-owned pgstattuple_approx function
// and reads its approximate metrics. It never falls back to exact pgstattuple scans.
func InspectBloatApprox(ctx context.Context, q QueryRower) (BloatApprox, string, error) {
	return InspectBloatApproxIn(ctx, q, TargetSchema)
}

// InspectBloatApproxIn is InspectBloatApprox for the clients table of another schema.
func InspectBloatApproxIn(ctx context.Context, q QueryRower, schema string) (BloatApprox, string, error) {
	extension, reason, err := inspectPgstattupleFunction(ctx, q)
	if err != nil || reason != "" {
		return BloatApprox{}, reason, err
	}

	var out BloatApprox
	query := fmt.Sprintf("SELECT table_len, approx_tuple_percent, approx_free_space, approx_free_percent FROM %s.pgstattuple_approx(pg_catalog.to_regclass($1))",
		pgx.Identifier{extension}.Sanitize())
	if err := q.QueryRowContext(ctx, query, pgx.Identifier{schema, "clients"}.Sanitize()).Scan(
		&out.TableBytes, &out.TuplePercent, &out.FreeBytes, &out.FreePercent,
	); err != nil {
		return BloatApprox{}, "", err
	}
	return out, "", nil
}

func inspectPgstattupleFunction(ctx context.Context, q QueryRower) (string, string, error) {
	var schema string
	var hasFunction, canUseSchema, canExecute bool
	err := q.QueryRowContext(ctx, `SELECT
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
		return "", "pgstattuple_not_installed", nil
	}
	if err != nil {
		return "", "", err
	}
	if !hasFunction {
		return "", "pgstattuple_approx_unavailable", nil
	}
	if !canUseSchema || !canExecute {
		return "", "pgstattuple_permission_denied", nil
	}
	return schema, "", nil
}

// ClassifyBloat evaluates all three thresholds simultaneously.
func ClassifyBloat(relationBytes int64, approx BloatApprox, thresholds Thresholds) (outcome, reason string) {
	if relationBytes < thresholds.MinRelationBytes {
		return BloatHealthy, "below_relation_size_threshold"
	}
	if approx.FreePercent < thresholds.MinFreePercent {
		return BloatHealthy, "below_free_percent_threshold"
	}
	if approx.FreeBytes < thresholds.MinFreeBytes {
		return BloatHealthy, "below_free_bytes_threshold"
	}
	return BloatDetected, "bloat_threshold_exceeded"
}

// IsPostgresSQLState reports whether err is a PostgreSQL SQLSTATE error with code.
func IsPostgresSQLState(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

// ApplyReadOnlyTimeouts configures transaction-local lock and statement timeouts.
func ApplyReadOnlyTimeouts(ctx context.Context, tx *sql.Tx, lockTimeout, stmtTimeout time.Duration) error {
	if lockTimeout <= 0 {
		lockTimeout = DetectionLockTimeout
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
		fmt.Sprintf("%dms", lockMs), fmt.Sprintf("%dms", stmtMs),
	)
	return err
}
