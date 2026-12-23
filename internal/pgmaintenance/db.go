package pgmaintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
)

var pgRepackVersionPattern = regexp.MustCompile(`pg_repack\s+([0-9]+(?:\.[0-9]+)+)`)

type TargetIdentity struct {
	ServerVersionNum  int
	ServerMajor       int
	SystemIdentifier  string
	Database          string
	DatabaseOID       uint32
	ServerAddress     string
	ServerPort        int
	InRecovery        bool
	DefaultReadOnly   bool
	RelationOID       uint32
	Relkind           string
	Relpersistence    string
	RelationPartition bool
}

// Check the session identity before any query against panel-owned relations.
func verifyRestrictedRole(ctx context.Context, db *sql.DB) error {
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT current_user = session_user AND NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_roles WHERE pg_catalog.pg_has_role(session_user, oid, 'MEMBER') AND
		(rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls OR rolname IN (
			'pg_read_all_settings', 'pg_execute_server_program', 'pg_read_server_files', 'pg_write_server_files'
		))
	)`).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return errors.New("maintenance requires a restricted PostgreSQL table owner")
	}
	return nil
}

func openInspectionDB(cfg *RunnerConfig) (*sql.DB, error) {
	db := stdlib.OpenDB(*cfg.ConnConfig)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := verifyRestrictedRole(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func readTargetIdentity(ctx context.Context, q *sql.Conn, cfg *RunnerConfig) (TargetIdentity, string, error) {
	var id TargetIdentity
	if err := q.QueryRowContext(ctx, `SELECT
		current_setting('server_version_num')::int,
		current_database(),
		(SELECT oid FROM pg_database WHERE datname = current_database()),
		(SELECT system_identifier::text FROM pg_control_system()),
		COALESCE(host(inet_server_addr()), ''),
		COALESCE(inet_server_port(), 0),
		pg_is_in_recovery(),
		current_setting('default_transaction_read_only') = 'on'`).Scan(
		&id.ServerVersionNum, &id.Database, &id.DatabaseOID, &id.SystemIdentifier,
		&id.ServerAddress, &id.ServerPort, &id.InRecovery, &id.DefaultReadOnly,
	); err != nil {
		return id, "database_identity_query_failed", err
	}
	id.ServerMajor = id.ServerVersionNum / 10000
	if id.ServerMajor < MinPostgresMajor || id.ServerMajor > MaxPostgresMajor {
		return id, "unsupported_postgres_version", nil
	}
	if id.InRecovery || id.DefaultReadOnly {
		return id, "postgres_read_only", nil
	}
	if id.Database != cfg.Database {
		return id, "database_endpoint_mismatch", nil
	}
	if cfg.IsUnixSocket() {
		if id.ServerAddress != "" || id.ServerPort != 0 {
			return id, "database_endpoint_mismatch", nil
		}

	} else {
		if id.ServerAddress == "" || !isLocalPostgresHost(id.ServerAddress) {
			return id, "local_endpoint_unverified", nil
		}
		if id.ServerPort == 0 || id.ServerPort != cfg.Port {
			return id, "database_endpoint_mismatch", nil
		}
	}
	err := q.QueryRowContext(ctx, `SELECT c.oid::bigint, c.relkind::text, c.relpersistence::text, c.relispartition
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'clients'`).Scan(
		&id.RelationOID, &id.Relkind, &id.Relpersistence, &id.RelationPartition,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return id, "target_table_missing", nil
	}
	if err != nil {
		return id, "target_table_query_failed", err
	}
	if id.Relkind != "r" {
		return id, "target_not_ordinary_table", nil
	}
	if id.Relpersistence != "p" || id.RelationPartition {
		return id, "unsupported_table_structure", nil
	}
	var accessible bool
	if err := q.QueryRowContext(ctx, "SELECT relowner = (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user) FROM pg_catalog.pg_class WHERE oid = $1",
		id.RelationOID).Scan(&accessible); err != nil {
		return id, "target_privilege_query_failed", err
	}
	if !accessible {
		return id, "target_privilege_missing", nil
	}
	return id, "", nil
}

func (id TargetIdentity) MatchesEnrollment(e Enrollment) bool {
	return id.SystemIdentifier == e.SystemIdentifier && id.Database == e.Database &&
		id.DatabaseOID == e.DatabaseOID && id.RelationOID == e.RelationOID
}

func readPgToolVersion(ctx context.Context, cfg *RunnerConfig) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, cfg.PGRepackPath, "--version")
	cmd.Env = cfg.PGEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("read pg_repack version failed")
	}
	match := pgRepackVersionPattern.FindSubmatch(out)
	if match == nil {
		return "", errors.New("pg_repack version output is unrecognized")
	}
	return string(match[1]), nil
}

func readPgstattupleVersion(ctx context.Context, q *sql.Conn) (string, string, error) {
	var version string
	err := q.QueryRowContext(ctx, `SELECT extversion FROM pg_extension WHERE extname = 'pgstattuple'`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "pgstattuple_not_installed", nil
	}
	if err != nil {
		return "", "pgstattuple_query_failed", err
	}
	return version, "", nil
}

func readPgRepackExtension(ctx context.Context, q *sql.Conn) (version, schema, reason string, err error) {
	err = q.QueryRowContext(ctx, `SELECT e.extversion, n.nspname
		FROM pg_extension e
		JOIN pg_depend d ON d.refclassid = 'pg_catalog.pg_extension'::pg_catalog.regclass
			AND d.refobjid = e.oid AND d.deptype = 'e'
			AND d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass
		JOIN pg_proc p ON p.oid = d.objid AND p.proname = 'repack_swap'
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE e.extname = 'pg_repack'
		LIMIT 1`).Scan(&version, &schema)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "pg_repack_extension_not_installed", nil
	}
	if err != nil {
		return "", "", "pg_repack_extension_query_failed", err
	}
	var trusted bool
	if err := q.QueryRowContext(ctx, `SELECT n.nspowner = e.extowner
		AND NOT pg_catalog.pg_has_role(current_user, e.extowner, 'MEMBER')
		AND pg_catalog.has_schema_privilege(n.oid, 'USAGE') AND pg_catalog.has_schema_privilege(n.oid, 'CREATE')
		FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.nspname = $1
		WHERE e.extname = 'pg_repack'`, schema).Scan(&trusted); err != nil {
		return "", "", "pg_repack_extension_query_failed", err
	}
	if schema != "repack" || !trusted {
		return "", "", "pg_repack_extension_owner_or_acl_invalid", nil
	}
	var functions int
	if err := q.QueryRowContext(ctx, `SELECT count(DISTINCT p.proname)
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = $1 AND p.proname IN (
			'repack_apply', 'repack_trigger', 'repack_swap', 'repack_drop', 'repack_index_swap',
			'version', 'create_table', 'create_log_table'
		)`, schema).Scan(&functions); err != nil {
		return "", "", "pg_repack_extension_query_failed", err
	}
	if functions != 8 {
		return "", "", "pg_repack_extension_incomplete", nil
	}
	return version, schema, "", nil
}

func compareVersions(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var av, bv int
		if i < len(pa) {
			av, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			bv, _ = strconv.Atoi(pb[i])
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

func readRepackSchema(ctx context.Context, q *sql.Conn) (string, error) {
	_, schema, reason, err := readPgRepackExtension(ctx, q)
	if err != nil {
		return "", err
	}
	if reason != "" {
		return "", errors.New(reason)
	}
	return schema, nil
}

func verifyRepackKey(ctx context.Context, q *sql.Conn, relationOID uint32) (string, error) {
	var supported bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1
		FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_am am ON am.oid = ic.relam
		WHERE i.indrelid = $1::oid
		  AND am.amname = 'btree'
		  AND i.indisvalid AND i.indisready
		  AND i.indpred IS NULL AND i.indexprs IS NULL
		  AND (
			i.indisprimary OR (
			  i.indisunique AND NOT EXISTS (
				SELECT 1
				FROM unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				WHERE k.ord <= i.indnkeyatts AND (NOT a.attnotnull OR a.attisdropped)
			  )
			)
		  )
	)`, relationOID).Scan(&supported)
	if err != nil {
		return "target_key_query_failed", err
	}
	if !supported {
		return "no_supported_primary_key_or_unique_index", nil
	}
	return "", nil
}

func detectRepackResidue(ctx context.Context, q *sql.Conn, schema string, relationOID uint32) (string, error) {
	var trigger, workTables, workTypes, workFunctions bool
	err := q.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = $1::oid AND NOT tgisinternal AND tgname LIKE 'repack\_%' ESCAPE '\'),
		EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $2 AND c.relname ~ '^(table|log)_[0-9]+$'),
		EXISTS (SELECT 1 FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
			WHERE n.nspname = $2 AND t.typname ~ '^pk_[0-9]+$'),
		EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = $2 AND p.proname LIKE 'repack\_%' ESCAPE '\' AND p.proname NOT IN (
				'repack_apply', 'repack_trigger', 'repack_swap', 'repack_drop', 'repack_index_swap',
				'repack_indexdef'
			))`, relationOID, schema).Scan(&trigger, &workTables, &workTypes, &workFunctions)
	if err != nil {
		return "residue_query_failed", err
	}
	if trigger || workTables || workTypes || workFunctions {
		return "pg_repack_residue_detected", nil
	}
	// Any repack_trigger on any table is unexpected maintenance residue.
	var anyTrigger bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger
		WHERE NOT tgisinternal AND tgname LIKE 'repack\_%' ESCAPE '\')`).Scan(&anyTrigger); err != nil {
		return "residue_query_failed", err
	}
	if anyTrigger {
		return "pg_repack_residue_detected", nil
	}
	return "", nil
}

func verifyPostExecutionCatalog(ctx context.Context, q *sql.Conn, cfg *RunnerConfig, enrollment Enrollment, repackSchema string) (string, error) {
	identity, reason, err := readTargetIdentity(ctx, q, cfg)
	if err != nil || reason != "" {
		if reason == "" {
			reason = "identity_verification_failed"
		}
		return reason, err
	}
	if !identity.MatchesEnrollment(enrollment) {
		return "target_identity_mismatch", nil
	}
	var accessible bool
	if err := q.QueryRowContext(ctx, `SELECT relowner = (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user) FROM pg_catalog.pg_class WHERE oid = $1`, enrollment.RelationOID).Scan(&accessible); err != nil {
		return "target_access_failed", err
	}
	if !accessible {
		return "target_privilege_missing", nil
	}
	var invalidIndexes, invalidConstraints int
	if err := q.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM pg_index WHERE indrelid = $1::oid AND (NOT indisvalid OR NOT indisready)),
		(SELECT count(*) FROM pg_constraint WHERE conrelid = $1::oid AND NOT convalidated)`, enrollment.RelationOID).
		Scan(&invalidIndexes, &invalidConstraints); err != nil {
		return "catalog_verify_failed", err
	}
	if invalidIndexes > 0 || invalidConstraints > 0 {
		return "table_integrity_invalid", nil
	}
	if keyReason, err := verifyRepackKey(ctx, q, enrollment.RelationOID); err != nil || keyReason != "" {
		if keyReason == "" {
			keyReason = "target_key_verification_failed"
		}
		return keyReason, err
	}
	if reason, err := detectRepackResidue(ctx, q, repackSchema, enrollment.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "residue_check_failed"
		}
		return reason, err
	}
	var pgstattupleVersion, pgstattupleReason string
	if pgstattupleVersion, pgstattupleReason, err = readPgstattupleVersion(ctx, q); err != nil || pgstattupleReason != "" {
		if pgstattupleReason != "" {
			return pgstattupleReason, err
		}
		return "pgstattuple_query_failed", err
	}
	if pgstattupleVersion != enrollment.PgstattupleVersion {
		return "pgstattuple_version_changed", nil
	}
	version, schema, reason, err := readPgRepackExtension(ctx, q)
	if err != nil || reason != "" {
		return reason, err
	}
	if schema != repackSchema || version != enrollment.PgRepackVersion {
		return "pg_repack_extension_changed", nil
	}
	return "", nil
}

var supportedPgRepackVersion = MinPgRepackVersion

func checkToolAndExtensions(ctx context.Context, q *sql.Conn, cfg *RunnerConfig, enrollment Enrollment) (string, error) {
	toolVersion, err := readPgToolVersion(ctx, cfg)
	if err != nil {
		return "pg_repack_tool_unavailable", err
	}
	repackVersion, _, reason, err := readPgRepackExtension(ctx, q)
	if err != nil || reason != "" {
		return reason, err
	}
	if repackVersion != toolVersion {
		return "pg_repack_version_mismatch", nil
	}
	if repackVersion != enrollment.PgRepackVersion || compareVersions(repackVersion, supportedPgRepackVersion) < 0 {
		return "pg_repack_version_unsupported", nil
	}
	pgstattupleVersion, reason, err := readPgstattupleVersion(ctx, q)
	if err != nil || reason != "" {
		return reason, err
	}
	if pgstattupleVersion != enrollment.PgstattupleVersion {
		return "pgstattuple_version_mismatch", nil
	}
	return "", nil
}

func postgresRestorePending(ctx context.Context, q *sql.Conn) (bool, error) {
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT to_regclass('xui_maintenance.restore_pending') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return false, err
	}
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM xui_maintenance.restore_pending)`).Scan(&pending)
	return pending, err
}

func verifyTargetExecutionSafety(ctx context.Context, q *sql.Conn, relationOID uint32) (string, error) {
	var hasRules, hasRowSecurity bool
	if err := q.QueryRowContext(ctx, `SELECT relhasrules, relrowsecurity FROM pg_class WHERE oid = $1::oid`,
		relationOID).Scan(&hasRules, &hasRowSecurity); err != nil {
		return "target_safety_query_failed", err
	}
	if hasRules {
		return "target_has_rules", nil
	}
	if hasRowSecurity {
		return "target_has_row_security", nil
	}
	var unsafeColumns int
	if err := q.QueryRowContext(ctx, `SELECT count(*)
		FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		WHERE a.attrelid = $1::oid AND a.attnum > 0 AND NOT a.attisdropped
		  AND (a.attgenerated <> '' OR a.attidentity <> ''
		       OR t.typtype <> 'b' OR t.typnamespace <> 'pg_catalog'::regnamespace)`,
		relationOID).Scan(&unsafeColumns); err != nil {
		return "target_safety_query_failed", err
	}
	if unsafeColumns > 0 {
		return "target_column_unsupported", nil
	}
	var unsafeIndexes int
	if err := q.QueryRowContext(ctx, `SELECT count(*)
		FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_am am ON am.oid = ic.relam
		WHERE i.indrelid = $1::oid
		  AND (am.amname <> 'btree'
		       OR EXISTS (
		         SELECT 1 FROM unnest(i.indclass) AS cls(oid)
		         JOIN pg_opclass opc ON opc.oid = cls.oid
		         WHERE opc.opcnamespace <> 'pg_catalog'::regnamespace
		       ))`,
		relationOID).Scan(&unsafeIndexes); err != nil {
		return "target_safety_query_failed", err
	}
	if unsafeIndexes == 0 {
		if err := q.QueryRowContext(ctx, `SELECT count(*)
			FROM pg_depend d
			WHERE d.classid = 'pg_class'::regclass
			  AND d.objid IN (SELECT indexrelid FROM pg_index WHERE indrelid = $1::oid)
			  AND (
			    (d.refclassid = 'pg_proc'::regclass AND NOT EXISTS (
			      SELECT 1 FROM pg_proc p WHERE p.oid = d.refobjid AND p.pronamespace = 'pg_catalog'::regnamespace))
			    OR (d.refclassid = 'pg_operator'::regclass AND NOT EXISTS (
			      SELECT 1 FROM pg_operator o WHERE o.oid = d.refobjid AND o.oprnamespace = 'pg_catalog'::regnamespace))
			    OR (d.refclassid = 'pg_collation'::regclass AND NOT EXISTS (
			      SELECT 1 FROM pg_collation c WHERE c.oid = d.refobjid AND c.collnamespace = 'pg_catalog'::regnamespace))
			    OR (d.refclassid = 'pg_type'::regclass AND NOT EXISTS (
			      SELECT 1 FROM pg_type t WHERE t.oid = d.refobjid AND t.typnamespace = 'pg_catalog'::regnamespace))
			  )`,
			relationOID).Scan(&unsafeIndexes); err != nil {
			return "target_safety_query_failed", err
		}
	}
	if unsafeIndexes > 0 {
		return "target_index_unsupported", nil
	}
	var unsafeConstraints int
	if err := q.QueryRowContext(ctx, `SELECT count(*)
		FROM pg_constraint WHERE conrelid = $1::oid AND contype NOT IN ('p', 'u', 'f', 'n', 'c')`,
		relationOID).Scan(&unsafeConstraints); err != nil {
		return "target_safety_query_failed", err
	}
	if unsafeConstraints == 0 {
		if err := q.QueryRowContext(ctx, `SELECT count(*)
			FROM pg_depend d
			JOIN pg_constraint c ON d.classid = 'pg_constraint'::regclass AND d.objid = c.oid
			WHERE c.conrelid = $1::oid AND c.contype = 'c'
			  AND (
			    (d.refclassid = 'pg_proc'::regclass AND NOT EXISTS (
			      SELECT 1 FROM pg_proc p WHERE p.oid = d.refobjid AND p.pronamespace = 'pg_catalog'::regnamespace))
			    OR (d.refclassid = 'pg_operator'::regclass AND NOT EXISTS (
			      SELECT 1 FROM pg_operator o WHERE o.oid = d.refobjid AND o.oprnamespace = 'pg_catalog'::regnamespace))
			    OR (d.refclassid = 'pg_type'::regclass AND NOT EXISTS (
			      SELECT 1 FROM pg_type t WHERE t.oid = d.refobjid AND t.typnamespace = 'pg_catalog'::regnamespace))
			  )`,
			relationOID).Scan(&unsafeConstraints); err != nil {
			return "target_safety_query_failed", err
		}
	}
	if unsafeConstraints > 0 {
		return "target_constraint_unsupported", nil
	}
	return "", nil
}

func readTableFilenode(ctx context.Context, q *sql.Conn, relationOID uint32) (int64, error) {
	var filenode int64
	err := q.QueryRowContext(ctx, `SELECT pg_relation_filenode($1::oid)::bigint`, relationOID).Scan(&filenode)
	return filenode, err
}

type targetCatalog struct {
	Columns     []string
	Indexes     []string
	Constraints []string
	Triggers    []string
}

func (c targetCatalog) Equal(other targetCatalog) bool {
	return slices.Equal(c.Columns, other.Columns) &&
		slices.Equal(c.Indexes, other.Indexes) &&
		slices.Equal(c.Constraints, other.Constraints) &&
		slices.Equal(c.Triggers, other.Triggers)
}

func queryStrings(ctx context.Context, q *sql.Conn, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

func readTargetCatalog(ctx context.Context, q *sql.Conn, relationOID uint32) (targetCatalog, error) {
	var catalog targetCatalog
	var err error
	catalog.Columns, err = queryStrings(ctx, q, `SELECT
		a.attname || ':' || pg_catalog.format_type(a.atttypid, a.atttypmod) ||
		':' || CASE WHEN a.attnotnull THEN 'notnull' ELSE 'null' END ||
		':' || a.attgenerated::text || ':' || a.attidentity::text ||
		':' || COALESCE(pg_get_expr(ad.adbin, ad.adrelid), '')
		FROM pg_attribute a
		LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		WHERE a.attrelid = $1::oid AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, relationOID)
	if err != nil {
		return targetCatalog{}, err
	}
	catalog.Indexes, err = queryStrings(ctx, q, `SELECT
		pg_get_indexdef(indexrelid) || ':' || indisclustered::text || ':' || indisreplident::text
		FROM pg_index WHERE indrelid = $1::oid ORDER BY 1`, relationOID)
	if err != nil {
		return targetCatalog{}, err
	}
	catalog.Constraints, err = queryStrings(ctx, q, `SELECT
		conname || ':' || contype::text || ':' || convalidated::text || ':' || pg_get_constraintdef(oid, true)
		FROM pg_constraint WHERE conrelid = $1::oid ORDER BY conname`, relationOID)
	if err != nil {
		return targetCatalog{}, err
	}
	catalog.Triggers, err = queryStrings(ctx, q, `SELECT
		tgname || ':' || tgenabled::text || ':' || pg_get_triggerdef(oid)
		FROM pg_trigger WHERE tgrelid = $1::oid AND NOT tgisinternal ORDER BY tgname`, relationOID)
	if err != nil {
		return targetCatalog{}, err
	}
	return catalog, nil
}

func activeMaintenanceSessions(ctx context.Context, q *sql.Conn) (int, error) {
	var active int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
		WHERE application_name = '3x-ui-pg-repack' AND datname = pg_catalog.current_database() AND pid <> pg_catalog.pg_backend_pid()`).Scan(&active)
	return active, err
}

func sortedUnique(values []string) []string {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value != "" {
			set[value] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for value := range set {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
