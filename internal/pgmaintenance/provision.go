package pgmaintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/joho/godotenv"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

const DefaultPanelEnvPath = "/etc/default/x-ui"

// OwnerModeRepackFunctions is the exact pg_repack owner-mode function allowlist.
var OwnerModeRepackFunctions = []string{
	"repack.version()",
	"repack.version_sql()",
	"repack.oid2text(oid)",
	"repack.get_index_columns(oid)",
	"repack.get_order_by(oid,oid)",
	"repack.create_log_table(oid)",
	"repack.create_table(oid,name)",
	"repack.create_index_type(oid,oid)",
	"repack.get_create_index_type(oid,name)",
	"repack.get_create_trigger(oid,oid)",
	"repack.get_enable_trigger(oid)",
	"repack.get_assign(oid,text)",
	"repack.get_compare_pkey(oid,text)",
	"repack.get_columns_for_create_as(oid)",
	"repack.get_drop_columns(oid,text)",
	"repack.get_storage_param(oid)",
	"repack.get_alter_col_storage(oid)",
	"repack.repack_indexdef(oid,oid,name,bool)",
	"repack.repack_trigger()",
	"repack.conflicted_triggers(oid)",
	"repack.disable_autovacuum(regclass)",
	"repack.repack_apply(cstring,cstring,cstring,cstring,cstring,integer)",
	"repack.repack_swap(oid)",
	"repack.repack_drop(oid,int)",
	"repack.get_table_and_inheritors(regclass)",
}

const DataDirectoryFunctionSQL = `CREATE FUNCTION pg_catalog.xui_maintenance_data_directory() RETURNS text
  LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
  RETURN pg_catalog.current_setting('data_directory')`

// SetupError carries a safe machine reason and actionable guidance without secrets.
type SetupError struct {
	Reason   string
	Guidance string
	Cause    error
}

func (e *SetupError) Error() string {
	if e == nil {
		return ""
	}
	if e.Guidance != "" {
		return fmt.Sprintf("%s: %s", e.Reason, e.Guidance)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s", e.Reason, SanitizeError(e.Cause))
	}
	return e.Reason
}

func (e *SetupError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ReadPanelDBEnv parses the panel systemd env file without shell evaluation.
func ReadPanelDBEnv(path string) (dbType, dsn string, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "sqlite", "", nil
		}
		return "", "", &SetupError{Reason: "panel_env_unreadable", Guidance: "cannot inspect " + path, Cause: err}
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o22 != 0 {
		return "", "", &SetupError{Reason: "panel_env_invalid", Guidance: path + " must be a regular file writable only by its owner"}
	}
	values, err := godotenv.Read(path)
	if err != nil {
		return "", "", &SetupError{Reason: "panel_env_parse_failed", Guidance: "could not parse " + path, Cause: err}
	}
	dbType = strings.ToLower(strings.TrimSpace(values["XUI_DB_TYPE"]))
	if dbType == "" {
		dbType = "sqlite"
	}
	dsn = strings.TrimSpace(values["XUI_DB_DSN"])
	if strings.ContainsAny(dbType, "\x00\r\n") || strings.ContainsAny(dsn, "\x00\r\n") {
		return "", "", &SetupError{Reason: "panel_env_invalid", Guidance: "database configuration contains control characters"}
	}
	return dbType, dsn, nil
}

// PreflightSession keeps the panel-role connection open so local admin checks
// can prove they connected to the exact same PostgreSQL server instance.
type PreflightSession struct {
	Config      *RunnerConfig
	PanelPID    int32
	ServerMajor int
	DatabaseOID uint32
	RelationOID uint32
	AppName     string
	Settings    Settings
	HasSettings bool
	db          *sql.DB
	conn        *sql.Conn
}

func (s *PreflightSession) Close() {
	if s == nil {
		return
	}
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
	}
}

// OpenPreflightSession validates host safety, DSN locality, restricted ownership,
// schema layout, and absence of active/unresolved maintenance before any change.
func OpenPreflightSession(ctx context.Context, dsn string) (*PreflightSession, error) {
	if runtime.GOOS != "linux" || isContainerHost() {
		return nil, &SetupError{
			Reason:   "unsupported_host",
			Guidance: "automatic PostgreSQL maintenance is supported only on non-container Linux Debian/Ubuntu hosts with systemd",
		}
	}
	if err := checkStateAndMarkersForSetup(); err != nil {
		return nil, err
	}
	cfg, err := ParseTrustedDSN(dsn)
	if err != nil {
		return nil, &SetupError{
			Reason:   "invalid_or_remote_dsn",
			Guidance: SanitizeError(err),
			Cause:    err,
		}
	}
	suffix, err := randomSuffix()
	if err != nil {
		return nil, err
	}
	appName := "3x-ui-pg-maint-preflight-" + suffix
	connCfg := cfg.ConnConfig.Copy()
	connCfg.RuntimeParams["application_name"] = appName
	db := stdlib.OpenDB(*connCfg)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	cleanup := func() { _ = db.Close() }

	if err := verifyRestrictedRoleDetailed(ctx, db); err != nil {
		cleanup()
		return nil, err
	}
	if err := verifyPanelEffectiveClientsSchema(ctx, cfg); err != nil {
		cleanup()
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		cleanup()
		return nil, &SetupError{Reason: "database_unavailable", Guidance: "cannot connect to local PostgreSQL using the panel DSN", Cause: err}
	}
	session := &PreflightSession{Config: cfg, AppName: appName, db: db, conn: conn}
	if err := session.inspect(ctx); err != nil {
		session.Close()
		return nil, err
	}
	return session, nil
}

func checkStateAndMarkersForSetup() error {
	marker := InspectMarker(CompactionMarkerPath())
	switch marker.State {
	case MarkerAbsent:
	case MarkerActive:
		return &SetupError{
			Reason:   "maintenance_active",
			Guidance: "a PostgreSQL compaction is currently running; wait for it to finish before repeating setup",
			Cause:    ErrMaintenanceActive,
		}
	case MarkerStale, MarkerCorrupt:
		return &SetupError{
			Reason:   "recovery_required",
			Guidance: "unresolved maintenance marker exists; complete explicit host recovery before repeating setup",
			Cause:    ErrRecoveryRequired,
		}
	}
	state, err := ReadState(StatePath())
	if err == nil {
		if state.RecoveryRequired || state.Outcome == OutcomeRecoveryRequired {
			return &SetupError{
				Reason:   "recovery_required",
				Guidance: "maintenance state requires explicit recovery; resolve it before repeating setup",
				Cause:    ErrRecoveryRequired,
			}
		}
		if state.Outcome == OutcomeRunning {
			return &SetupError{
				Reason:   "maintenance_active",
				Guidance: "maintenance state reports an active or interrupted run; wait or run explicit recovery first",
				Cause:    ErrMaintenanceActive,
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return &SetupError{
			Reason:   "recovery_required",
			Guidance: "existing maintenance state file is unreadable or corrupt; explicit recovery is required",
			Cause:    ErrRecoveryRequired,
		}
	}
	return nil
}

func verifyPanelEffectiveClientsSchema(ctx context.Context, cfg *RunnerConfig) error {
	rawCfg, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		return &SetupError{Reason: "invalid_or_remote_dsn", Guidance: SanitizeError(err), Cause: err}
	}
	rawCfg.RuntimeParams["application_name"] = "3x-ui-pg-maint-schema"
	rawCfg.ConnectTimeout = 5 * time.Second
	conn, err := pgx.ConnectConfig(ctx, rawCfg)
	if err != nil {
		return &SetupError{Reason: "database_unavailable", Guidance: "cannot connect to local PostgreSQL using the panel DSN", Cause: err}
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	var schema string
	err = conn.QueryRow(ctx, `SELECT n.nspname
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = pg_catalog.to_regclass('clients')`).Scan(&schema)
	if errors.Is(err, pgx.ErrNoRows) {
		return &SetupError{
			Reason:   "target_table_missing",
			Guidance: "the panel clients table does not exist in the configured PostgreSQL database yet; initialize/start the panel on PostgreSQL first",
		}
	}
	if err != nil {
		return &SetupError{Reason: "target_table_query_failed", Guidance: "could not resolve panel clients table schema", Cause: err}
	}
	if schema != TargetSchema {
		return &SetupError{
			Reason:   "custom_clients_schema_unsupported",
			Guidance: fmt.Sprintf("panel clients table resolves to schema %q, but automatic maintenance supports only public.clients", schema),
		}
	}
	return nil
}

func verifyRestrictedRoleDetailed(ctx context.Context, db *sql.DB) error {
	var sameUser bool
	var flags string
	err := db.QueryRowContext(ctx, `SELECT
		current_user = session_user,
		COALESCE((SELECT string_agg(DISTINCT flag, ', ' ORDER BY flag) FROM (
			SELECT CASE
				WHEN rolsuper THEN 'SUPERUSER'
				WHEN rolcreaterole THEN 'CREATEROLE'
				WHEN rolcreatedb THEN 'CREATEDB'
				WHEN rolreplication THEN 'REPLICATION'
				WHEN rolbypassrls THEN 'BYPASSRLS'
				WHEN rolname IN ('pg_read_all_settings', 'pg_execute_server_program', 'pg_read_server_files', 'pg_write_server_files') THEN rolname
			END AS flag
			FROM pg_catalog.pg_roles
			WHERE pg_catalog.pg_has_role(session_user, oid, 'MEMBER')
		) s WHERE flag IS NOT NULL), '')`).Scan(&sameUser, &flags)
	if err != nil {
		return &SetupError{Reason: "role_verification_failed", Guidance: "could not verify PostgreSQL role privileges", Cause: err}
	}
	if err := verifyRestrictedRole(ctx, db); err != nil {
		detail := flags
		if !sameUser {
			detail = "session role mismatch"
		}
		if detail == "" {
			detail = "elevated privileges"
		}
		return &SetupError{
			Reason: "privileged_role_rejected",
			Guidance: fmt.Sprintf(
				"panel PostgreSQL role has disallowed privileges (%s); automatic maintenance requires a restricted non-superuser role owning public.clients. "+
					"Keep automatic maintenance disabled (the panel is unaffected), or migrate the panel to a dedicated restricted role first",
				detail,
			),
			Cause: err,
		}
	}
	return nil
}

func (s *PreflightSession) inspect(ctx context.Context) error {
	var serverVersionNum int
	var dbName, serverAddr string
	var serverPort int
	var inRecovery, readOnly bool
	if err := s.conn.QueryRowContext(ctx, `SELECT
		pg_catalog.pg_backend_pid(),
		current_setting('server_version_num')::int,
		current_database(),
		(SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database()),
		COALESCE(host(inet_server_addr()), ''),
		COALESCE(inet_server_port(), 0),
		pg_is_in_recovery(),
		current_setting('default_transaction_read_only') = 'on'`).Scan(
		&s.PanelPID, &serverVersionNum, &dbName, &s.DatabaseOID,
		&serverAddr, &serverPort, &inRecovery, &readOnly,
	); err != nil {
		return &SetupError{Reason: "database_identity_query_failed", Guidance: "could not inspect PostgreSQL server identity", Cause: err}
	}
	s.ServerMajor = serverVersionNum / 10000
	if s.ServerMajor < MinPostgresMajor || s.ServerMajor > MaxPostgresMajor {
		return &SetupError{
			Reason:   "unsupported_postgres_version",
			Guidance: fmt.Sprintf("PostgreSQL %d is unsupported; automatic maintenance supports local PostgreSQL %d-%d", s.ServerMajor, MinPostgresMajor, MaxPostgresMajor),
		}
	}
	if inRecovery || readOnly {
		return &SetupError{Reason: "postgres_read_only", Guidance: "PostgreSQL server is in recovery or read-only mode"}
	}
	if dbName != s.Config.Database {
		return &SetupError{Reason: "database_endpoint_mismatch", Guidance: "connected database does not match the configured panel DSN"}
	}
	if s.Config.IsUnixSocket() {
		if serverAddr != "" || serverPort != 0 {
			return &SetupError{Reason: "database_endpoint_mismatch", Guidance: "expected a local Unix socket PostgreSQL connection"}
		}
	} else {
		if serverAddr == "" || !isLocalPostgresHost(serverAddr) {
			return &SetupError{Reason: "local_endpoint_unverified", Guidance: "PostgreSQL endpoint is not a verified local loopback server"}
		}
		if serverPort == 0 || serverPort != s.Config.Port {
			return &SetupError{Reason: "database_endpoint_mismatch", Guidance: "connected PostgreSQL port does not match the configured panel DSN"}
		}
	}
	var relkind, relpersistence string
	var isPartition bool
	err := s.conn.QueryRowContext(ctx, `SELECT c.oid::bigint, c.relkind::text, c.relpersistence::text, c.relispartition
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'clients'`).Scan(
		&s.RelationOID, &relkind, &relpersistence, &isPartition,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return &SetupError{Reason: "target_table_missing", Guidance: "public.clients does not exist in the panel database"}
	}
	if err != nil {
		return &SetupError{Reason: "target_table_query_failed", Guidance: "could not inspect public.clients", Cause: err}
	}
	if relkind != "r" {
		return &SetupError{Reason: "target_not_ordinary_table", Guidance: "public.clients is not an ordinary table"}
	}
	if relpersistence != "p" || isPartition {
		return &SetupError{Reason: "unsupported_table_structure", Guidance: "public.clients must be a persistent non-partitioned table"}
	}
	var ownsClients bool
	if err := s.conn.QueryRowContext(ctx, `SELECT relowner = (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user)
		FROM pg_catalog.pg_class WHERE oid = $1`, s.RelationOID).Scan(&ownsClients); err != nil {
		return &SetupError{Reason: "target_privilege_query_failed", Guidance: "could not verify ownership of public.clients", Cause: err}
	}
	if !ownsClients {
		return &SetupError{
			Reason:   "target_privilege_missing",
			Guidance: "the configured panel PostgreSQL role does not own public.clients; grant ownership to a dedicated restricted panel role before setup",
		}
	}
	if reason, err := verifyRepackKey(ctx, s.conn, s.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "target_key_query_failed"
		}
		return &SetupError{Reason: reason, Guidance: "public.clients lacks a supported primary key or non-null unique btree index", Cause: err}
	}
	if reason, err := verifyTargetExecutionSafety(ctx, s.conn, s.RelationOID); err != nil || reason != "" {
		if reason == "" {
			reason = "target_safety_query_failed"
		}
		return &SetupError{Reason: reason, Guidance: "public.clients has unsupported rules, row-level security, columns, indexes, or constraints", Cause: err}
	}
	settings, err := readPanelSettings(ctx, s.conn)
	if err != nil {
		return &SetupError{Reason: "panel_settings_invalid", Guidance: "public.settings is missing or does not match the expected plain table shape", Cause: err}
	}
	s.Settings = settings
	s.HasSettings = true
	if pending, err := postgresRestorePending(ctx, s.conn); err != nil {
		return &SetupError{Reason: "restore_state_unverified", Guidance: "could not verify PostgreSQL restore state", Cause: err}
	} else if pending {
		return &SetupError{Reason: "restore_pending", Guidance: "a PostgreSQL restore is pending; finish recovery before running maintenance setup"}
	}
	if active, err := activeMaintenanceSessions(ctx, s.conn); err != nil {
		return &SetupError{Reason: "active_session_check_failed", Guidance: "could not check active pg_repack sessions", Cause: err}
	} else if active > 0 {
		return &SetupError{Reason: "maintenance_active", Guidance: "a pg_repack session is currently active on this database; wait for it to finish"}
	}
	return nil
}

// AdminRequest carries only non-secret identifiers from the root preflight
// process to the local postgres OS-user helper.
type AdminRequest struct {
	ExpectedTarget    string
	CheckCoordination bool
	CoordOwner        database.PostgresCoordinationOwner
	Port              int
	Database          string
	PanelRole         string
	PanelPID          int32
	PanelDBOID        uint32
	PanelRelOID       uint32
	PanelMajor        int
	PanelAppName      string
	IsUnixSocket      bool
	SocketHost        string
	ExplicitDataDir   string
	ToolVersion       string
}

type AdminInspectResult struct {
	SocketDir            string   `json:"socket_dir"`
	DataDir              string   `json:"data_dir"`
	SystemIdentifier     string   `json:"system_identifier"`
	ServerMajor          int      `json:"server_major"`
	PgstattupleInstalled bool     `json:"pgstattuple_installed"`
	PgstattupleSchema    string   `json:"pgstattuple_schema,omitempty"`
	PgstattupleAvailable bool     `json:"pgstattuple_available"`
	PgRepackInstalled    bool     `json:"pg_repack_installed"`
	PgRepackVersion      string   `json:"pg_repack_version,omitempty"`
	PgRepackAvailable    []string `json:"pg_repack_available,omitempty"`
	DataDirFuncValid     bool     `json:"data_dir_func_valid"`
	ACLPaths             []string `json:"acl_paths"`
}

// DiscoverLocalSocketDirs finds candidate Unix socket directories for port
// without assuming the first cluster in pg_lsclusters or default paths.
func DiscoverLocalSocketDirs(ctx context.Context, port int, isUnixSocket bool, socketHost, explicitDataDir string) []string {
	if isUnixSocket {
		if IsSocketHost(socketHost) {
			return []string{socketHost}
		}
		return nil
	}
	candidates := make([]string, 0, 8)
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		dir = filepath.Clean(dir)
		sock := filepath.Join(dir, fmt.Sprintf(".s.PGSQL.%d", port))
		if info, err := os.Stat(sock); err == nil && info.Mode()&os.ModeSocket != 0 {
			if !slices.Contains(candidates, dir) {
				candidates = append(candidates, dir)
			}
		}
	}
	if explicitDataDir != "" {
		if p, sockDir, ok := readPostmasterPID(explicitDataDir); ok && p == port {
			add(sockDir)
		}
	}
	for _, dir := range discoverClustersFromPgLsClusters(ctx, port) {
		add(dir)
	}
	add("/var/run/postgresql")
	add("/tmp")
	for _, dir := range discoverClustersFromProc(port) {
		add(dir)
	}
	return candidates
}

func readPostmasterPID(dataDir string) (port int, socketDir string, ok bool) {
	data, err := os.ReadFile(filepath.Join(dataDir, "postmaster.pid"))
	if err != nil {
		return 0, "", false
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) < 5 {
		return 0, "", false
	}
	p, err := strconv.Atoi(strings.TrimSpace(lines[3]))
	if err != nil || p <= 0 || p > 65535 {
		return 0, "", false
	}
	sockDir := strings.TrimSpace(lines[4])
	return p, sockDir, true
}

func discoverClustersFromPgLsClusters(ctx context.Context, port int) []string {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, "pg_lsclusters", "--no-header").Output()
	if err != nil {
		return nil
	}
	var dirs []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		p, err := strconv.Atoi(fields[2])
		if err != nil || p != port {
			continue
		}
		if pidPort, sockDir, ok := readPostmasterPID(fields[5]); ok && pidPort == port && sockDir != "" {
			dirs = append(dirs, sockDir)
		}
	}
	return dirs
}

func discoverClustersFromProc(port int) []string {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != "postgres" {
			continue
		}
		cwd, err := os.Readlink(filepath.Join("/proc", entry.Name(), "cwd"))
		if err != nil || !filepath.IsAbs(cwd) {
			continue
		}
		if pidPort, sockDir, ok := readPostmasterPID(cwd); ok && pidPort == port && sockDir != "" {
			dirs = append(dirs, sockDir)
		}
	}
	return dirs
}

func adminUnixSocketDSN(socketDir string, port int, dbName string) string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.User("postgres"),
		Path:   "/" + dbName,
	}
	q := url.Values{}
	q.Set("host", socketDir)
	q.Set("port", strconv.Itoa(port))
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return u.String()
}

func openVerifiedAdminConn(ctx context.Context, req AdminRequest) (*sql.DB, *sql.Conn, string, string, error) {
	candidates := DiscoverLocalSocketDirs(ctx, req.Port, req.IsUnixSocket, req.SocketHost, req.ExplicitDataDir)
	if len(candidates) == 0 {
		return nil, nil, "", "", &SetupError{
			Reason:   "local_cluster_not_found",
			Guidance: fmt.Sprintf("no local PostgreSQL Unix socket was found for port %d; verify PostgreSQL is running locally on this host", req.Port),
		}
	}
	type match struct {
		db        *sql.DB
		conn      *sql.Conn
		socketDir string
		dsn       string
	}
	var matches []match
	for _, dir := range candidates {
		dsn := adminUnixSocketDSN(dir, req.Port, req.Database)
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			continue
		}
		cfg.RuntimeParams["application_name"] = "3x-ui-pg-maint-admin"
		cfg.RuntimeParams["search_path"] = "pg_catalog, pg_temp"
		cfg.ConnectTimeout = 5 * time.Second
		db := stdlib.OpenDB(*cfg)
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		conn, err := db.Conn(ctx)
		if err != nil {
			_ = db.Close()
			continue
		}
		var matched bool
		err = conn.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_stat_activity
			WHERE pid = $1 AND datid = $2 AND usename = $3 AND application_name = $4
		)`, req.PanelPID, req.PanelDBOID, req.PanelRole, req.PanelAppName).Scan(&matched)
		if err != nil || !matched {
			_ = conn.Close()
			_ = db.Close()
			continue
		}
		matches = append(matches, match{db: db, conn: conn, socketDir: dir, dsn: dsn})
	}
	if len(matches) == 0 {
		return nil, nil, "", "", &SetupError{
			Reason:   "local_cluster_mismatch",
			Guidance: "the panel DSN did not match any local PostgreSQL cluster accessible to the local postgres administrator (remote, tunneled, or containerized servers are unsupported)",
		}
	}
	if len(matches) > 1 {
		for _, m := range matches {
			_ = m.conn.Close()
			_ = m.db.Close()
		}
		return nil, nil, "", "", &SetupError{
			Reason:   "ambiguous_local_cluster",
			Guidance: "multiple local PostgreSQL sockets matched the panel session; aborting to avoid provisioning the wrong cluster",
		}
	}
	return matches[0].db, matches[0].conn, matches[0].socketDir, matches[0].dsn, nil
}

// InspectLocalClusterAsAdmin runs read-only verification as the local postgres
// administrator without altering packages, extensions, or permissions.
func InspectLocalClusterAsAdmin(ctx context.Context, req AdminRequest) (AdminInspectResult, error) {
	db, conn, socketDir, adminDSN, err := openVerifiedAdminConn(ctx, req)
	if err != nil {
		return AdminInspectResult{}, err
	}
	defer db.Close()
	defer conn.Close()
	if req.CoordOwner.PID > 0 {
		if err := database.VerifyExclusivePostgresCoordination(ctx, conn, req.CoordOwner); err != nil {
			return AdminInspectResult{}, &SetupError{Reason: "coordination_lost", Guidance: "PostgreSQL coordination lock is not held by the supervising setup session", Cause: err}
		}
	} else if req.CheckCoordination {
		lockCtx, cancel := context.WithTimeout(ctx, database.MaintenanceWait)
		defer cancel()
		coord, err := database.AcquirePostgresCoordination(lockCtx, adminDSN, true)
		if err != nil {
			return AdminInspectResult{}, &SetupError{Reason: "database_operation_active", Guidance: "cannot verify setup while PostgreSQL maintenance, backup or restore is active", Cause: err}
		}
		defer coord.Close()
	}
	return inspectAdminClusterConn(ctx, conn, socketDir, req)
}

func inspectAdminClusterConn(ctx context.Context, conn *sql.Conn, socketDir string, req AdminRequest) (AdminInspectResult, error) {
	res := AdminInspectResult{SocketDir: socketDir}
	var isSuper bool
	var versionNum int
	var dbName string
	var dbOID uint32
	if err := conn.QueryRowContext(ctx, `SELECT
		(SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user),
		current_setting('server_version_num')::int,
		current_setting('data_directory'),
		(SELECT system_identifier::text FROM pg_catalog.pg_control_system()),
		current_database(),
		(SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())`).Scan(
		&isSuper, &versionNum, &res.DataDir, &res.SystemIdentifier, &dbName, &dbOID,
	); err != nil {
		return res, &SetupError{Reason: "admin_identity_query_failed", Guidance: "could not inspect local PostgreSQL cluster identity", Cause: err}
	}
	if !isSuper {
		return res, &SetupError{Reason: "admin_not_superuser", Guidance: "local postgres administrator session is not a PostgreSQL superuser"}
	}
	res.ServerMajor = versionNum / 10000
	if res.ServerMajor != req.PanelMajor || res.ServerMajor < MinPostgresMajor || res.ServerMajor > MaxPostgresMajor {
		return res, &SetupError{Reason: "unsupported_postgres_version", Guidance: fmt.Sprintf("cluster major %d does not match supported panel cluster %d", res.ServerMajor, req.PanelMajor)}
	}
	if dbName != req.Database || dbOID != req.PanelDBOID {
		return res, &SetupError{Reason: "database_identity_mismatch", Guidance: "verified admin database identity does not match panel session"}
	}
	if !filepath.IsAbs(res.DataDir) {
		return res, &SetupError{Reason: "invalid_data_directory", Guidance: "PostgreSQL data_directory is not an absolute path"}
	}
	if req.ExplicitDataDir != "" {
		a, errA := os.Stat(res.DataDir)
		b, errB := os.Stat(req.ExplicitDataDir)
		if errA != nil || errB != nil || !os.SameFile(a, b) {
			return res, &SetupError{Reason: "data_directory_mismatch", Guidance: "configured XUI_PG_MAINTENANCE_DATA_DIR does not match the active cluster's data_directory"}
		}
	}
	if err := verifyPgControlDataSystemID(ctx, res.ServerMajor, res.DataDir, res.SystemIdentifier); err != nil {
		return res, err
	}
	var relOID uint32
	var ownerName string
	if err := conn.QueryRowContext(ctx, `SELECT c.oid::bigint, pg_catalog.pg_get_userbyid(c.relowner)
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'clients'`).Scan(&relOID, &ownerName); err != nil {
		return res, &SetupError{Reason: "target_table_query_failed", Guidance: "could not verify public.clients on local cluster", Cause: err}
	}
	if relOID != req.PanelRelOID || ownerName != req.PanelRole {
		return res, &SetupError{Reason: "target_identity_mismatch", Guidance: "public.clients OID or owner does not match the panel session"}
	}
	if pending, err := postgresRestorePending(ctx, conn); err != nil {
		return res, &SetupError{Reason: "restore_state_unverified", Guidance: "could not check pending restore state", Cause: err}
	} else if pending {
		return res, &SetupError{Reason: "restore_pending", Guidance: "a PostgreSQL restore is pending"}
	}
	if active, err := activeMaintenanceSessions(ctx, conn); err != nil {
		return res, &SetupError{Reason: "active_session_check_failed", Guidance: "could not check active pg_repack sessions", Cause: err}
	} else if active > 0 {
		return res, &SetupError{Reason: "maintenance_active", Guidance: "a pg_repack session is currently active"}
	}
	if err := inspectPgstattupleAdmin(ctx, conn, req.PanelRole, &res); err != nil {
		return res, err
	}
	if err := inspectPgRepackAdmin(ctx, conn, req.PanelRole, req.PanelRelOID, req.ToolVersion, &res); err != nil {
		return res, err
	}
	validFn, err := inspectDataDirFuncAdmin(ctx, conn, req.PanelRole)
	if err != nil {
		return res, err
	}
	res.DataDirFuncValid = validFn
	paths, err := collectVerifiedFilesystemPaths(ctx, conn, res.DataDir, req.PanelRelOID)
	if err != nil {
		return res, err
	}
	res.ACLPaths = paths
	return res, nil
}

func verifyPgControlDataSystemID(ctx context.Context, pgMajor int, dataDir, expectedSystemID string) error {
	control := fmt.Sprintf("/usr/lib/postgresql/%d/bin/pg_controldata", pgMajor)
	if _, err := os.Stat(control); err != nil {
		if found, lookErr := exec.LookPath("pg_controldata"); lookErr == nil {
			control = found
		} else {
			return &SetupError{Reason: "pg_controldata_missing", Guidance: fmt.Sprintf("install matching PostgreSQL %d server tools (pg_controldata not found)", pgMajor)}
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, control, dataDir)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return &SetupError{Reason: "pg_controldata_failed", Guidance: "could not inspect PostgreSQL data directory with pg_controldata", Cause: err}
	}
	var foundID string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "Database system identifier:") {
			foundID = strings.TrimSpace(strings.TrimPrefix(line, "Database system identifier:"))
			break
		}
	}
	if foundID == "" || foundID != expectedSystemID {
		return &SetupError{Reason: "data_directory_system_id_mismatch", Guidance: "local PostgreSQL data directory system identifier does not match the running server"}
	}
	return nil
}

func inspectPgstattupleAdmin(ctx context.Context, conn *sql.Conn, panelRole string, res *AdminInspectResult) error {
	var schema string
	var ownerSuper, roleInheritsOwner, hasFn bool
	err := conn.QueryRowContext(ctx, `SELECT
		n.nspname,
		r.rolsuper,
		pg_catalog.pg_has_role($1, e.extowner, 'MEMBER'),
		EXISTS (
			SELECT 1 FROM pg_catalog.pg_proc p
			JOIN pg_catalog.pg_depend d ON d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass
				AND d.objid = p.oid AND d.refclassid = 'pg_catalog.pg_extension'::pg_catalog.regclass
				AND d.refobjid = e.oid AND d.deptype = 'e'
			WHERE p.pronamespace = n.oid AND p.proname = 'pgstattuple_approx'
				AND p.prokind = 'f' AND p.pronargs = 1
				AND p.proargtypes[0] = 'pg_catalog.regclass'::pg_catalog.regtype
		)
	FROM pg_catalog.pg_extension e
	JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
	JOIN pg_catalog.pg_roles r ON r.oid = e.extowner
	WHERE e.extname = 'pgstattuple'`, panelRole).Scan(&schema, &ownerSuper, &roleInheritsOwner, &hasFn)
	if err == nil {
		if !ownerSuper || roleInheritsOwner || !hasFn {
			return &SetupError{
				Reason:   "unexpected_pgstattuple_extension",
				Guidance: "existing pgstattuple extension has unexpected ownership or missing extension-owned pgstattuple_approx(regclass); refusing to modify it",
			}
		}
		res.PgstattupleInstalled = true
		res.PgstattupleSchema = schema
		res.PgstattupleAvailable = true
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return &SetupError{Reason: "pgstattuple_query_failed", Guidance: "could not inspect pgstattuple extension", Cause: err}
	}
	var rogueFn bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public' AND p.proname = 'pgstattuple_approx'
			AND p.pronargs = 1 AND p.proargtypes[0] = 'pg_catalog.regclass'::pg_catalog.regtype
	)`).Scan(&rogueFn); err != nil {
		return &SetupError{Reason: "pgstattuple_query_failed", Guidance: "could not inspect existing pgstattuple_approx objects", Cause: err}
	}
	if rogueFn {
		return &SetupError{
			Reason:   "unexpected_pgstattuple_function",
			Guidance: "an unexpected non-extension public.pgstattuple_approx(regclass) function exists; refusing to overwrite it",
		}
	}
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_available_extensions WHERE name = 'pgstattuple')`).Scan(&res.PgstattupleAvailable); err != nil {
		return &SetupError{Reason: "pgstattuple_query_failed", Guidance: "could not query available PostgreSQL extensions", Cause: err}
	}
	return nil
}

func inspectPgRepackAdmin(ctx context.Context, conn *sql.Conn, panelRole string, relOID uint32, toolVersion string, res *AdminInspectResult) error {
	avail, err := queryStrings(ctx, conn, `SELECT version FROM pg_catalog.pg_available_extension_versions WHERE name = 'pg_repack' ORDER BY version`)
	if err != nil {
		return &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not query available pg_repack extension versions", Cause: err}
	}
	res.PgRepackAvailable = avail

	var extVer, schema string
	var ownerMatchesSchema, ownerSuper, roleInheritsOwner bool
	err = conn.QueryRowContext(ctx, `SELECT
		e.extversion, n.nspname, n.nspowner = e.extowner, r.rolsuper,
		pg_catalog.pg_has_role($1, e.extowner, 'MEMBER')
	FROM pg_catalog.pg_extension e
	JOIN pg_catalog.pg_depend d ON d.refclassid = 'pg_catalog.pg_extension'::pg_catalog.regclass
		AND d.refobjid = e.oid AND d.deptype = 'e'
		AND d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass
	JOIN pg_catalog.pg_proc p ON p.oid = d.objid AND p.proname = 'repack_swap'
	JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
	JOIN pg_catalog.pg_roles r ON r.oid = e.extowner
	WHERE e.extname = 'pg_repack'
	LIMIT 1`, panelRole).Scan(&extVer, &schema, &ownerMatchesSchema, &ownerSuper, &roleInheritsOwner)
	if err == nil {
		if schema != "repack" || !ownerMatchesSchema || !ownerSuper || roleInheritsOwner {
			return &SetupError{
				Reason:   "unexpected_pg_repack_extension",
				Guidance: "existing pg_repack extension has unexpected schema or ownership; refusing to replace it",
			}
		}
		if compareVersions(extVer, MinPgRepackVersion) < 0 {
			return &SetupError{
				Reason:   "pg_repack_version_unsupported",
				Guidance: fmt.Sprintf("installed pg_repack extension %s is below minimum %s", extVer, MinPgRepackVersion),
			}
		}
		if toolVersion != "" && extVer != toolVersion {
			return &SetupError{
				Reason:   "pg_repack_version_mismatch",
				Guidance: fmt.Sprintf("installed pg_repack extension %s does not match client %s", extVer, toolVersion),
			}
		}
		if _, err := collectVerifiedRepackFunctions(ctx, conn, panelRole); err != nil {
			return err
		}
		if reason, err := detectRepackResidue(ctx, conn, schema, relOID); err != nil || reason != "" {
			if reason == "" {
				reason = "residue_query_failed"
			}
			return &SetupError{Reason: reason, Guidance: "pre-existing pg_repack work objects or triggers were detected; inspect and clean up explicitly first", Cause: err}
		}
		res.PgRepackInstalled = true
		res.PgRepackVersion = extVer
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not inspect pg_repack extension", Cause: err}
	}
	var extRowExists, repackSchemaExists bool
	if err := conn.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM pg_catalog.pg_extension WHERE extname = 'pg_repack'),
		EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = 'repack')`).Scan(&extRowExists, &repackSchemaExists); err != nil {
		return &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not inspect repack schema", Cause: err}
	}
	if extRowExists || repackSchemaExists {
		return &SetupError{
			Reason:   "unexpected_repack_schema",
			Guidance: "an unexpected repack schema or incomplete pg_repack extension already exists; refusing to replace it",
		}
	}
	return nil
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type repackExtFunction struct {
	OID         uint32
	QuotedIdent string
	Allowlisted bool
}

func collectVerifiedRepackFunctions(ctx context.Context, q sqlQuerier, panelRole string) ([]repackExtFunction, error) {
	rows, err := q.QueryContext(ctx, `SELECT
		p.oid::bigint,
		n.nspname,
		p.prokind::text,
		p.proowner = e.extowner,
		r.rolsuper,
		pg_catalog.pg_has_role($1, p.proowner, 'MEMBER'),
		pg_catalog.format('%I.%I(%s)', n.nspname, p.proname, pg_catalog.pg_get_function_identity_arguments(p.oid))
	FROM pg_catalog.pg_extension e
	JOIN pg_catalog.pg_depend d ON d.refclassid = 'pg_catalog.pg_extension'::pg_catalog.regclass
		AND d.refobjid = e.oid
		AND d.deptype = 'e'
		AND d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass
	JOIN pg_catalog.pg_proc p ON p.oid = d.objid
	JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
	JOIN pg_catalog.pg_roles r ON r.oid = p.proowner
	WHERE e.extname = 'pg_repack'
	ORDER BY 7`, panelRole)
	if err != nil {
		return nil, &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not enumerate pg_repack extension functions", Cause: err}
	}
	defer rows.Close()

	var funcs []repackExtFunction
	byOID := make(map[uint32]int, len(OwnerModeRepackFunctions)+4)
	for rows.Next() {
		var oid int64
		var schema, prokind, quotedIdent string
		var ownerMatchesExt, ownerSuper, roleInheritsOwner bool
		if err := rows.Scan(&oid, &schema, &prokind, &ownerMatchesExt, &ownerSuper, &roleInheritsOwner, &quotedIdent); err != nil {
			return nil, &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not scan pg_repack extension functions", Cause: err}
		}
		if oid <= 0 || schema != "repack" || prokind != "f" || !ownerMatchesExt || !ownerSuper || roleInheritsOwner || quotedIdent == "" {
			return nil, &SetupError{
				Reason:   "unexpected_pg_repack_extension",
				Guidance: "existing pg_repack extension has unexpected function schema, kind, or ownership; refusing to modify it",
			}
		}
		byOID[uint32(oid)] = len(funcs)
		funcs = append(funcs, repackExtFunction{OID: uint32(oid), QuotedIdent: quotedIdent})
	}
	if err := rows.Err(); err != nil {
		return nil, &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not iterate pg_repack extension functions", Cause: err}
	}
	if len(funcs) == 0 {
		return nil, &SetupError{Reason: "pg_repack_extension_incomplete", Guidance: "pg_repack extension defines no functions"}
	}

	for _, sig := range OwnerModeRepackFunctions {
		var oid int64
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(pg_catalog.to_regprocedure($1)::oid, 0::oid)::bigint`, sig).Scan(&oid); err != nil {
			return nil, &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not verify pg_repack function " + sig, Cause: err}
		}
		idx, ok := byOID[uint32(oid)]
		if oid <= 0 || !ok {
			return nil, &SetupError{
				Reason:   "pg_repack_extension_incomplete",
				Guidance: "expected extension-owned pg_repack function " + sig + " is missing or replaced",
			}
		}
		funcs[idx].Allowlisted = true
	}

	var views int
	err = q.QueryRowContext(ctx, `SELECT count(*)
		FROM pg_catalog.pg_extension e
		JOIN pg_catalog.pg_roles r ON r.oid = e.extowner
		JOIN pg_catalog.pg_depend d ON d.refobjid = e.oid AND d.deptype = 'e'
		JOIN pg_catalog.pg_class c ON c.oid = d.objid AND c.relowner = e.extowner
		WHERE e.extname = 'pg_repack' AND r.rolsuper
		  AND NOT pg_catalog.pg_has_role($1, e.extowner, 'MEMBER')
		  AND d.refclassid = 'pg_catalog.pg_extension'::regclass
		  AND d.classid = 'pg_catalog.pg_class'::regclass AND c.relkind = 'v'
		  AND c.relnamespace = 'repack'::regnamespace AND c.relname IN ('tables','primary_keys')`, panelRole).Scan(&views)
	if err != nil || views != 2 {
		return nil, &SetupError{Reason: "unexpected_repack_views", Guidance: "could not verify ownership and extension membership of the repack views", Cause: err}
	}

	var publicSchemaPriv bool
	var otherSchemaRoles string
	err = q.QueryRowContext(ctx, `SELECT
		pg_catalog.has_schema_privilege('public', n.oid, 'USAGE') OR pg_catalog.has_schema_privilege('public', n.oid, 'CREATE'),
		COALESCE((
			SELECT string_agg(DISTINCT r.rolname, ', ' ORDER BY r.rolname)
			FROM pg_catalog.aclexplode(n.nspacl) AS a
			JOIN pg_catalog.pg_roles r ON r.oid = a.grantee
			WHERE a.grantee <> 0 AND NOT r.rolsuper AND r.rolname <> $1
			  AND a.privilege_type IN ('USAGE', 'CREATE')
		), '')
	FROM pg_catalog.pg_namespace n
	WHERE n.nspname = 'repack'`, panelRole).Scan(&publicSchemaPriv, &otherSchemaRoles)
	if err != nil {
		return nil, &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not inspect repack schema privileges", Cause: err}
	}
	if publicSchemaPriv {
		return nil, &SetupError{
			Reason:   "unsafe_repack_schema_acl",
			Guidance: "schema repack grants USAGE or CREATE to PUBLIC; run REVOKE ALL ON SCHEMA repack FROM PUBLIC before setup",
		}
	}
	if otherSchemaRoles != "" {
		return nil, &SetupError{
			Reason:   "incompatible_repack_deployment",
			Guidance: fmt.Sprintf("schema repack already grants privileges to other non-superuser role(s) (%s); refusing to alter a shared pg_repack deployment", otherSchemaRoles),
		}
	}

	for _, fn := range funcs {
		var unsafeGrantees string
		if !fn.Allowlisted {
			err = q.QueryRowContext(ctx, `SELECT COALESCE((
				SELECT string_agg(DISTINCT r.rolname, ', ' ORDER BY r.rolname)
				FROM pg_catalog.pg_proc p
				CROSS JOIN LATERAL pg_catalog.aclexplode(p.proacl) AS a
				JOIN pg_catalog.pg_roles r ON r.oid = a.grantee
				WHERE p.oid = $1::oid AND a.grantee <> 0 AND NOT r.rolsuper AND a.privilege_type = 'EXECUTE'
			), '')`, fn.OID).Scan(&unsafeGrantees)
			if err != nil {
				return nil, &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not inspect privileges on " + fn.QuotedIdent, Cause: err}
			}
			if unsafeGrantees != "" {
				return nil, &SetupError{
					Reason:   "unsafe_repack_function_acl",
					Guidance: fmt.Sprintf("non-allowlisted pg_repack function %s has explicit EXECUTE grant(s) to non-superuser role(s) (%s); revoke those grants (REVOKE EXECUTE ON FUNCTION %s FROM ...) before setup", fn.QuotedIdent, unsafeGrantees, fn.QuotedIdent),
				}
			}
			continue
		}
		err = q.QueryRowContext(ctx, `SELECT COALESCE((
			SELECT string_agg(DISTINCT r.rolname, ', ' ORDER BY r.rolname)
			FROM pg_catalog.pg_proc p
			CROSS JOIN LATERAL pg_catalog.aclexplode(p.proacl) AS a
			JOIN pg_catalog.pg_roles r ON r.oid = a.grantee
			WHERE p.oid = $1::oid AND a.grantee <> 0 AND NOT r.rolsuper AND r.rolname <> $2 AND a.privilege_type = 'EXECUTE'
		), '')`, fn.OID, panelRole).Scan(&unsafeGrantees)
		if err != nil {
			return nil, &SetupError{Reason: "pg_repack_extension_query_failed", Guidance: "could not inspect privileges on " + fn.QuotedIdent, Cause: err}
		}
		if unsafeGrantees != "" {
			return nil, &SetupError{
				Reason:   "incompatible_repack_deployment",
				Guidance: fmt.Sprintf("pg_repack function %s has explicit EXECUTE grant(s) to other non-superuser role(s) (%s); refusing to alter a shared pg_repack deployment", fn.QuotedIdent, unsafeGrantees),
			}
		}
	}

	return funcs, nil
}

var multiSpaceRe = regexp.MustCompile(`\s+`)

func inspectDataDirFuncAdmin(ctx context.Context, conn *sql.Conn, panelRole string) (bool, error) {
	var count int
	if err := conn.QueryRowContext(ctx, `SELECT count(*)
		FROM pg_catalog.pg_proc
		WHERE pronamespace = 'pg_catalog'::pg_catalog.regnamespace
		  AND proname = 'xui_maintenance_data_directory'`).Scan(&count); err != nil {
		return false, &SetupError{Reason: "data_dir_function_query_failed", Guidance: "could not inspect pg_catalog.xui_maintenance_data_directory", Cause: err}
	}
	if count == 0 {
		return false, nil
	}
	if count > 1 {
		return false, &SetupError{
			Reason:   "unexpected_data_directory_function",
			Guidance: "multiple pg_catalog.xui_maintenance_data_directory overloads exist; refusing to replace them",
		}
	}
	var nargs int
	var retType, prokind, provolatile, langName, rawConfig, funcDef string
	var prosecdef, ownerSuper, roleInheritsOwner bool
	err := conn.QueryRowContext(ctx, `SELECT
		p.pronargs,
		pg_catalog.format_type(p.prorettype, NULL),
		p.prokind::text,
		p.prosecdef,
		p.provolatile::text,
		l.lanname,
		r.rolsuper,
		pg_catalog.pg_has_role($1, p.proowner, 'MEMBER'),
		COALESCE(array_to_string(p.proconfig, E'\n'), ''),
		pg_catalog.pg_get_functiondef(p.oid)
	FROM pg_catalog.pg_proc p
	JOIN pg_catalog.pg_language l ON l.oid = p.prolang
	JOIN pg_catalog.pg_roles r ON r.oid = p.proowner
	WHERE p.pronamespace = 'pg_catalog'::pg_catalog.regnamespace
	  AND p.proname = 'xui_maintenance_data_directory'`, panelRole).Scan(
		&nargs, &retType, &prokind, &prosecdef, &provolatile,
		&langName, &ownerSuper, &roleInheritsOwner, &rawConfig, &funcDef,
	)
	if err != nil {
		return false, &SetupError{Reason: "data_dir_function_query_failed", Guidance: "could not inspect pg_catalog.xui_maintenance_data_directory definition", Cause: err}
	}
	var proconfig []string
	if rawConfig != "" {
		proconfig = strings.Split(rawConfig, "\n")
	}
	if nargs != 0 || retType != "text" || prokind != "f" || !prosecdef || provolatile != "s" ||
		langName != "sql" || !ownerSuper || roleInheritsOwner ||
		!validDataDirectoryProConfig(proconfig) || !ValidDataDirectoryFunctionDef(funcDef) {
		return false, &SetupError{
			Reason:   "unexpected_data_directory_function",
			Guidance: "existing pg_catalog.xui_maintenance_data_directory() does not match the expected safe definition; refusing to replace it",
		}
	}
	return true, nil
}

func validDataDirectoryProConfig(proconfig []string) bool {
	if len(proconfig) != 1 {
		return false
	}
	k, v, ok := strings.Cut(proconfig[0], "=")
	if !ok || strings.TrimSpace(k) != "search_path" {
		return false
	}
	parts := strings.Split(v, ",")
	if len(parts) != 2 {
		return false
	}
	a := strings.Trim(strings.TrimSpace(parts[0]), `"`)
	b := strings.Trim(strings.TrimSpace(parts[1]), `"`)
	return a == "pg_catalog" && b == "pg_temp"
}

// ValidDataDirectoryFunctionDef verifies that pg_get_functiondef returns only
// current_setting('data_directory') with no extra statements.
func ValidDataDirectoryFunctionDef(def string) bool {
	norm := strings.TrimSpace(multiSpaceRe.ReplaceAllString(def, " "))
	lower := strings.ToLower(norm)
	var body string
	switch {
	case strings.Contains(lower, " return "):
		idx := strings.LastIndex(lower, " return ")
		body = strings.TrimSpace(lower[idx+len(" return "):])
	case strings.Contains(lower, " as $function$"):
		start := strings.Index(lower, " as $function$") + len(" as $function$")
		end := strings.LastIndex(lower, "$function$")
		if end <= start {
			return false
		}
		body = strings.TrimSpace(lower[start:end])
	case strings.Contains(lower, " as $$"):
		start := strings.Index(lower, " as $$") + len(" as $$")
		end := strings.LastIndex(lower, "$$")
		if end <= start {
			return false
		}
		body = strings.TrimSpace(lower[start:end])
	default:
		return false
	}
	body = strings.TrimSpace(strings.TrimSuffix(body, ";"))
	if strings.Contains(body, ";") {
		return false
	}
	body = strings.TrimPrefix(body, "select ")
	body = strings.TrimSpace(body)
	switch body {
	case "current_setting('data_directory'::text)",
		"current_setting('data_directory')",
		"pg_catalog.current_setting('data_directory'::text)",
		"pg_catalog.current_setting('data_directory')":
		return true
	default:
		return false
	}
}

func collectVerifiedFilesystemPaths(ctx context.Context, conn *sql.Conn, dataDir string, relationOID uint32) ([]string, error) {
	paths := []string{dataDir}
	rows, err := conn.QueryContext(ctx, `SELECT DISTINCT COALESCE(NULLIF(pg_tablespace_location(ts.oid), ''), $2)
		FROM (
			SELECT c.reltablespace AS spc FROM pg_class c WHERE c.oid = $1::oid
			UNION
			SELECT c.reltablespace FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid WHERE i.indrelid = $1::oid
			UNION
			SELECT c.reltablespace FROM pg_class c JOIN pg_class t ON t.reltoastrelid = c.oid WHERE t.oid = $1::oid
			UNION
			SELECT c.reltablespace FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid
			JOIN pg_class t ON t.reltoastrelid = i.indrelid WHERE t.oid = $1::oid
		) rel
		CROSS JOIN LATERAL (
			SELECT CASE WHEN rel.spc = 0 THEN (SELECT dattablespace FROM pg_database WHERE datname = current_database()) ELSE rel.spc END AS oid
		) resolved
		JOIN pg_tablespace ts ON ts.oid = resolved.oid`, relationOID, dataDir)
	if err != nil {
		return nil, &SetupError{Reason: "tablespace_query_failed", Guidance: "could not resolve PostgreSQL tablespace locations", Cause: err}
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, &SetupError{Reason: "tablespace_query_failed", Guidance: "could not read tablespace path", Cause: err}
		}
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		return nil, &SetupError{Reason: "tablespace_query_failed", Guidance: "could not enumerate tablespace paths", Cause: err}
	}
	var defaultTS string
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(pg_tablespace_location(d.dattablespace), ''), $1)
		FROM pg_database d WHERE d.datname = current_database()`, dataDir).Scan(&defaultTS); err != nil {
		return nil, &SetupError{Reason: "tablespace_query_failed", Guidance: "could not inspect default database tablespace", Cause: err}
	}
	paths = append(paths, defaultTS)

	var tempTS string
	if err := conn.QueryRowContext(ctx, "SELECT current_setting('temp_tablespaces')").Scan(&tempTS); err != nil {
		return nil, &SetupError{Reason: "tablespace_query_failed", Guidance: "could not inspect temp_tablespaces", Cause: err}
	}
	if strings.TrimSpace(tempTS) != "" {
		names := strings.Split(tempTS, ",")
		for i, name := range names {
			names[i] = strings.TrimSpace(name)
			if names[i] == "" || strings.ContainsAny(names[i], "\"\\") {
				return nil, &SetupError{Reason: "temp_tablespaces_unverified", Guidance: "temp_tablespaces contains ambiguous entries"}
			}
		}
		names = sortedUnique(names)
		tempRows, err := conn.QueryContext(ctx, `SELECT COALESCE(NULLIF(pg_tablespace_location(oid), ''), $2)
			FROM pg_tablespace WHERE spcname = ANY($1::text[])`, names, dataDir)
		if err != nil {
			return nil, &SetupError{Reason: "temp_tablespaces_unverified", Guidance: "could not resolve temp_tablespaces", Cause: err}
		}
		defer tempRows.Close()
		count := 0
		for tempRows.Next() {
			var p string
			if err := tempRows.Scan(&p); err != nil {
				return nil, &SetupError{Reason: "temp_tablespaces_unverified", Guidance: "could not scan temp_tablespaces", Cause: err}
			}
			count++
			paths = append(paths, p)
		}
		if err := tempRows.Err(); err != nil || count != len(names) {
			return nil, &SetupError{Reason: "temp_tablespaces_unverified", Guidance: "one or more temp_tablespaces could not be verified"}
		}
	}
	paths = append(paths, filepath.Join(dataDir, "pg_wal"))
	resolved := make([]string, 0, len(paths))
	for _, p := range sortedUnique(paths) {
		if !filepath.IsAbs(p) {
			return nil, &SetupError{Reason: "invalid_filesystem_path", Guidance: "PostgreSQL reported a non-absolute filesystem path"}
		}
		realPath, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, &SetupError{Reason: "filesystem_path_unavailable", Guidance: "could not resolve PostgreSQL path " + p, Cause: err}
		}
		info, err := os.Stat(realPath)
		if err != nil || !info.IsDir() {
			return nil, &SetupError{Reason: "filesystem_path_unavailable", Guidance: "PostgreSQL path is not a directory: " + p}
		}
		resolved = append(resolved, realPath)
	}
	return sortedUnique(resolved), nil
}

// ProvisionDatabaseAsAdmin creates missing extensions/function and applies ONLY
// the restricted owner-mode grants while holding PostgreSQL coordination locks.
func ProvisionDatabaseAsAdmin(ctx context.Context, req AdminRequest) (AdminInspectResult, error) {
	if req.ToolVersion == "" || compareVersions(req.ToolVersion, MinPgRepackVersion) < 0 {
		return AdminInspectResult{}, &SetupError{
			Reason:   "pg_repack_version_unsupported",
			Guidance: fmt.Sprintf("pg_repack client version %q is missing or below minimum %s", req.ToolVersion, MinPgRepackVersion),
		}
	}
	db, conn, socketDir, adminDSN, err := openVerifiedAdminConn(ctx, req)
	if err != nil {
		return AdminInspectResult{}, err
	}
	defer db.Close()
	defer conn.Close()

	var coord *database.PostgresCoordination
	if req.CoordOwner.PID > 0 {
		if err := database.VerifyExclusivePostgresCoordination(ctx, conn, req.CoordOwner); err != nil {
			return AdminInspectResult{}, &SetupError{Reason: "coordination_lost", Guidance: "PostgreSQL coordination lock is not held by the supervising setup session", Cause: err}
		}
	} else {
		coordCtx, cancelCoord := context.WithTimeout(ctx, database.MaintenanceWait)
		coord, err = database.AcquirePostgresCoordination(coordCtx, adminDSN, true)
		cancelCoord()
		if err != nil {
			if errors.Is(err, database.ErrPostgresRestorePending) {
				return AdminInspectResult{}, &SetupError{Reason: "restore_pending", Guidance: "a PostgreSQL restore is pending", Cause: err}
			}
			return AdminInspectResult{}, &SetupError{
				Reason:   "database_operation_active",
				Guidance: "another PostgreSQL backup, restore, migration, or compaction is active; retry after it completes",
				Cause:    err,
			}
		}
		defer func() { _ = coord.Close() }()
	}
	checkCoord := func(q sqlQuerier) error {
		if req.CoordOwner.PID > 0 {
			return database.VerifyExclusivePostgresCoordination(ctx, q, req.CoordOwner)
		}
		return coord.Check(ctx)
	}

	res, err := inspectAdminClusterConn(ctx, conn, socketDir, req)
	if err != nil {
		return res, err
	}
	if expected := req.ExpectedTarget; expected != "" && expected != SetupTargetKey(res.SystemIdentifier, req.PanelDBOID, req.PanelRelOID) {
		return res, errors.New("PostgreSQL target changed since setup preflight")
	}

	if !res.PgstattupleInstalled && !res.PgstattupleAvailable {
		return res, &SetupError{
			Reason:   "pgstattuple_package_missing",
			Guidance: fmt.Sprintf("pgstattuple extension is not available on PostgreSQL %d", res.ServerMajor),
		}
	}
	if !res.PgRepackInstalled && !slices.Contains(res.PgRepackAvailable, req.ToolVersion) {
		return res, &SetupError{
			Reason:   "pg_repack_version_mismatch",
			Guidance: fmt.Sprintf("pg_repack extension version %s matching the client is not available on PostgreSQL %d (available: %s)", req.ToolVersion, res.ServerMajor, strings.Join(res.PgRepackAvailable, ", ")),
		}
	}
	if err := checkCoord(conn); err != nil {
		return res, &SetupError{Reason: "coordination_lost", Guidance: "PostgreSQL coordination lock was lost before provisioning", Cause: err}
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return res, &SetupError{Reason: "provision_tx_failed", Guidance: "could not begin PostgreSQL provisioning transaction", Cause: err}
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout', '5s', true), set_config('statement_timeout', '30s', true)`); err != nil {
		return res, &SetupError{Reason: "provision_tx_failed", Guidance: "could not configure transaction timeouts", Cause: err}
	}
	if !res.PgstattupleInstalled {
		if _, err := tx.ExecContext(ctx, `CREATE EXTENSION pgstattuple SCHEMA public`); err != nil {
			return res, &SetupError{Reason: "pgstattuple_create_failed", Guidance: "could not install pgstattuple extension", Cause: err}
		}
		res.PgstattupleInstalled = true
		res.PgstattupleSchema = "public"
	}
	if !res.PgRepackInstalled {
		// Extension version was matched against pg_available_extension_versions above.
		createRepack := fmt.Sprintf("CREATE EXTENSION pg_repack VERSION %s", quoteSQLLiteral(req.ToolVersion))
		if _, err := tx.ExecContext(ctx, createRepack); err != nil {
			return res, &SetupError{Reason: "pg_repack_create_failed", Guidance: "could not install pg_repack extension version " + req.ToolVersion, Cause: err}
		}
		res.PgRepackInstalled = true
		res.PgRepackVersion = req.ToolVersion
	}
	if !res.DataDirFuncValid {
		if _, err := tx.ExecContext(ctx, DataDirectoryFunctionSQL); err != nil {
			return res, &SetupError{Reason: "data_dir_function_create_failed", Guidance: "could not create pg_catalog.xui_maintenance_data_directory()", Cause: err}
		}
		res.DataDirFuncValid = true
	}
	if err := applyRestrictedOwnerGrantsTx(ctx, tx, req.PanelRole, res.PgstattupleSchema); err != nil {
		return res, err
	}
	if err := checkCoord(tx); err != nil {
		return res, &SetupError{Reason: "coordination_lost", Guidance: "PostgreSQL coordination lock was lost during provisioning", Cause: err}
	}
	if err := tx.Commit(); err != nil {
		return res, &SetupError{Reason: "provision_commit_failed", Guidance: "could not commit PostgreSQL maintenance grants", Cause: err}
	}
	return inspectAdminClusterConn(ctx, conn, socketDir, req)
}

func applyRestrictedOwnerGrantsTx(ctx context.Context, tx *sql.Tx, panelRole, pgstattupleSchema string) error {
	funcs, err := collectVerifiedRepackFunctions(ctx, tx, panelRole)
	if err != nil {
		return err
	}
	allRepackIdents := make([]string, 0, len(funcs))
	allowlistedIdents := make([]string, 0, len(OwnerModeRepackFunctions))
	for _, fn := range funcs {
		allRepackIdents = append(allRepackIdents, fn.QuotedIdent)
		if fn.Allowlisted {
			allowlistedIdents = append(allowlistedIdents, fn.QuotedIdent)
		}
	}
	quotedRole := pgx.Identifier{panelRole}.Sanitize()
	if pgstattupleSchema == "" {
		pgstattupleSchema = "public"
	}
	quotedStatSchema := pgx.Identifier{pgstattupleSchema}.Sanitize()
	statements := []string{
		"REVOKE ALL ON FUNCTION pg_catalog.xui_maintenance_data_directory() FROM PUBLIC",
		"GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system(), pg_catalog.xui_maintenance_data_directory() TO " + quotedRole,
	}
	if pgstattupleSchema != "public" {
		statements = append(statements, "GRANT USAGE ON SCHEMA "+quotedStatSchema+" TO "+quotedRole)
	}
	statements = append(statements,
		"GRANT EXECUTE ON FUNCTION "+quotedStatSchema+".pgstattuple_approx(regclass) TO "+quotedRole,
		"REVOKE EXECUTE ON FUNCTION "+strings.Join(allRepackIdents, ", ")+" FROM PUBLIC",
		"GRANT USAGE, CREATE ON SCHEMA repack TO "+quotedRole,
		"GRANT SELECT ON repack.tables, repack.primary_keys TO "+quotedRole,
		"GRANT EXECUTE ON FUNCTION "+strings.Join(allowlistedIdents, ", ")+" TO "+quotedRole,
	)
	for _, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return &SetupError{Reason: "grant_failed", Guidance: "could not apply restricted owner-mode maintenance grants", Cause: err}
		}
	}
	return verifyEffectiveOwnerGrantsTx(ctx, tx, panelRole, funcs)
}

func verifyEffectiveOwnerGrantsTx(ctx context.Context, tx *sql.Tx, panelRole string, funcs []repackExtFunction) error {
	var dataDirRole, dataDirPublic bool
	if err := tx.QueryRowContext(ctx, `SELECT
		pg_catalog.has_function_privilege($1, 'pg_catalog.xui_maintenance_data_directory()'::pg_catalog.regprocedure, 'EXECUTE'),
		pg_catalog.has_function_privilege('public', 'pg_catalog.xui_maintenance_data_directory()'::pg_catalog.regprocedure, 'EXECUTE')`,
		panelRole,
	).Scan(&dataDirRole, &dataDirPublic); err != nil {
		return &SetupError{Reason: "grant_verify_failed", Guidance: "could not verify data-directory helper privileges", Cause: err}
	}
	if !dataDirRole || dataDirPublic {
		return &SetupError{
			Reason:   "unsafe_data_directory_acl",
			Guidance: "pg_catalog.xui_maintenance_data_directory() effective privileges do not match least-privilege policy",
		}
	}
	for _, fn := range funcs {
		var roleExec, publicExec bool
		if err := tx.QueryRowContext(ctx, `SELECT
			pg_catalog.has_function_privilege($1, $2::oid, 'EXECUTE'),
			pg_catalog.has_function_privilege('public', $2::oid, 'EXECUTE')`,
			panelRole, fn.OID,
		).Scan(&roleExec, &publicExec); err != nil {
			return &SetupError{Reason: "grant_verify_failed", Guidance: "could not verify effective privileges on " + fn.QuotedIdent, Cause: err}
		}
		if publicExec || roleExec != fn.Allowlisted {
			return &SetupError{
				Reason:   "unsafe_repack_function_acl",
				Guidance: fmt.Sprintf("effective EXECUTE privileges on %s do not match restricted owner-mode allowlist (role=%t public=%t allowlisted=%t); revoke extra role grants before setup", fn.QuotedIdent, roleExec, publicExec, fn.Allowlisted),
			}
		}
	}
	return nil
}

func quoteSQLLiteral(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// ReadPgRepackBinaryVersion validates an explicit pg_repack executable path and returns its version.
func ReadPgRepackBinaryVersion(ctx context.Context, toolPath string) (string, error) {
	if !filepath.IsAbs(toolPath) {
		return "", &SetupError{Reason: "pg_repack_tool_unavailable", Guidance: "pg_repack path must be absolute"}
	}
	resolved, err := filepath.EvalSymlinks(toolPath)
	if err != nil {
		return "", &SetupError{Reason: "pg_repack_tool_unavailable", Guidance: "pg_repack executable is missing", Cause: err}
	}
	info, err := os.Lstat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return "", &SetupError{Reason: "pg_repack_tool_unavailable", Guidance: "pg_repack path is not a regular executable file"}
	}
	ver, err := readPgToolVersion(ctx, &RunnerConfig{PGRepackPath: resolved, Host: "127.0.0.1", Port: 5432, Database: "postgres", User: "postgres", SSLMode: "disable"})
	if err != nil {
		return "", &SetupError{Reason: "pg_repack_tool_unavailable", Guidance: SanitizeError(err), Cause: err}
	}
	if compareVersions(ver, MinPgRepackVersion) < 0 {
		return ver, &SetupError{
			Reason:   "pg_repack_version_unsupported",
			Guidance: fmt.Sprintf("pg_repack client %s is below supported minimum %s", ver, MinPgRepackVersion),
		}
	}
	return ver, nil
}

// AcquireExistingHostLockForSetup locks an already-provisioned host lock file
// without creating a new lock inode prior to official enrollment.
func AcquireExistingHostLockForSetup(ctx context.Context, cfg *RunnerConfig) (*os.File, error) {
	if cfg == nil {
		return nil, errors.New("runner configuration is required")
	}
	lockPath := hostLockPath(cfg.Host, cfg.Port, cfg.Database)
	if _, err := os.Lstat(lockPath); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return acquireHostLock(ctx, lockPath, true)
}
