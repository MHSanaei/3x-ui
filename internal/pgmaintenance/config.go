package pgmaintenance

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	DSNEnv      = "XUI_PG_MAINTENANCE_DSN"
	PGRepackEnv = "XUI_PG_MAINTENANCE_PGREPACK"
	StateDirEnv = "XUI_PG_MAINTENANCE_STATE_DIR"
	DataDirEnv  = "XUI_PG_MAINTENANCE_DATA_DIR"
)

// RunnerConfig is the protected host-administrator configuration for the runner.
type RunnerConfig struct {
	DSN          string
	Host         string
	Port         int
	Database     string
	User         string
	Password     string
	SSLMode      string
	PGRepackPath string
	DataDir      string
	ConnConfig   *pgx.ConnConfig
}

func CheckInheritedPGEnv() error {
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" {
			continue
		}
		if strings.HasPrefix(key, "PG") {
			return fmt.Errorf("inherited PostgreSQL environment variable %s is not allowed", key)
		}
	}
	return nil
}

func LoadRunnerConfig() (*RunnerConfig, error) {
	if err := CheckInheritedPGEnv(); err != nil {
		return nil, err
	}
	dsn := strings.TrimSpace(os.Getenv(DSNEnv))
	if dsn == "" {
		return nil, errors.New("PostgreSQL maintenance DSN is not configured")
	}
	cfg, err := ParseTrustedDSN(dsn)
	if err != nil {
		return nil, err
	}
	tool := strings.TrimSpace(os.Getenv(PGRepackEnv))
	if tool == "" {
		found, err := exec.LookPath("pg_repack")
		if err != nil {
			return nil, errors.New("pg_repack executable not found")
		}
		tool = found
	}
	if !filepath.IsAbs(tool) {
		return nil, errors.New("pg_repack executable path must be absolute")
	}
	resolved, err := filepath.EvalSymlinks(tool)
	if err != nil {
		return nil, fmt.Errorf("pg_repack executable: %w", err)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return nil, fmt.Errorf("pg_repack executable: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return nil, errors.New("pg_repack path must be a real executable file")
	}
	cfg.PGRepackPath = resolved
	cfg.DataDir = os.Getenv(DataDirEnv)
	if !filepath.IsAbs(cfg.DataDir) {
		return nil, errors.New("the host administrator must configure an absolute PostgreSQL data directory")
	}
	return cfg, nil
}

func ParseTrustedDSN(dsn string) (*RunnerConfig, error) {
	if strings.ContainsAny(dsn, "\x00\r\n") {
		return nil, errors.New("PostgreSQL DSN contains control characters")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse PostgreSQL DSN: %w", err)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return nil, errors.New("PostgreSQL DSN must use the postgres:// scheme")
	}
	if u.Opaque != "" {
		return nil, errors.New("PostgreSQL DSN must use URL syntax")
	}
	if u.User == nil {
		return nil, errors.New("PostgreSQL DSN must name a role")
	}
	user := u.User.Username()
	if strings.TrimSpace(user) == "" {
		return nil, errors.New("PostgreSQL DSN role is empty")
	}
	password, _ := u.User.Password()
	if strings.ContainsAny(user, "\x00\r\n") || strings.ContainsAny(password, "\x00\r\n") {
		return nil, errors.New("PostgreSQL DSN credentials contain control characters")
	}
	dbname, err := url.PathUnescape(strings.TrimPrefix(u.EscapedPath(), "/"))
	if err != nil || dbname == "" || strings.Contains(dbname, "/") || strings.ContainsAny(dbname, "\x00\r\n") {
		return nil, errors.New("PostgreSQL DSN must name exactly one database")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("PostgreSQL DSN query is invalid")
	}
	host := ""
	port := 5432
	if u.Host != "" {
		host = u.Hostname()
		if host == "" || !isLocalPostgresHost(host) {
			return nil, errors.New("PostgreSQL DSN must target the local PostgreSQL endpoint")
		}
		if strings.Contains(host, "%") {
			return nil, errors.New("PostgreSQL DSN host must not carry a zone")
		}
		if portText := u.Port(); portText != "" {
			port, err = parsePort(portText)
			if err != nil {
				return nil, err
			}
		}
		if query.Has("host") || query.Has("port") {
			return nil, errors.New("PostgreSQL DSN must not mix a TCP host with socket parameters")
		}
	} else {
		hostValues, ok := query["host"]
		if !ok || len(hostValues) != 1 || hostValues[0] == "" {
			return nil, errors.New("PostgreSQL DSN must name an explicit local host or Unix socket directory")
		}
		host = hostValues[0]
		if !strings.HasPrefix(host, "/") || strings.ContainsAny(host, "\x00\r\n") {
			return nil, errors.New("PostgreSQL Unix socket path must be absolute")
		}
		host = path.Clean(host)
		if portValues, ok := query["port"]; ok {
			if len(portValues) != 1 {
				return nil, errors.New("PostgreSQL DSN port is invalid")
			}
			port, err = parsePort(portValues[0])
			if err != nil {
				return nil, err
			}
		}
	}
	sslMode := "disable"
	for key, values := range query {
		switch key {
		case "sslmode":
			if len(values) != 1 || !validSSLMode(values[0]) {
				return nil, errors.New("PostgreSQL DSN sslmode is invalid")
			}
			sslMode = values[0]
		case "host", "port":
			if values == nil {
				return nil, fmt.Errorf("PostgreSQL DSN query parameter %q is invalid", key)
			}
		default:
			return nil, fmt.Errorf("PostgreSQL DSN query parameter %q is not allowed", key)
		}
	}
	if IsSocketHost(host) && sslMode != "disable" {
		return nil, errors.New("PostgreSQL Unix socket connections require sslmode=disable")
	}
	if err := CheckInheritedPGEnv(); err != nil {
		return nil, err
	}
	pgcfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("configure PostgreSQL connection: %w", err)
	}
	if pgcfg.Host != host || int(pgcfg.Port) != port || pgcfg.Database != dbname || pgcfg.User != user {
		return nil, errors.New("PostgreSQL DSN parsed inconsistently")
	}
	pgcfg.RuntimeParams["application_name"] = "3x-ui-pg-maintenance"
	pgcfg.RuntimeParams["search_path"] = "pg_catalog, pg_temp"
	pgcfg.ConnectTimeout = 5 * time.Second
	return &RunnerConfig{
		DSN: dsn, Host: host, Port: port, Database: dbname, User: user, Password: password,
		SSLMode: sslMode, ConnConfig: pgcfg,
	}, nil
}

func parsePort(text string) (int, error) {
	port, err := strconv.Atoi(text)
	if err != nil || port <= 0 || port > 65535 {
		return 0, errors.New("PostgreSQL DSN port is invalid")
	}
	return port, nil
}

func isLocalPostgresHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validSSLMode(mode string) bool {
	switch mode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
		return true
	default:
		return false
	}
}

// PGEnv returns a controlled child environment with no inherited PG* variables.
func (c *RunnerConfig) PGEnv() []string {
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG=C",
		"LC_ALL=C",
		"PGAPPNAME=3x-ui-pg-repack",
		"PGHOST=" + c.Host,
		"PGPORT=" + strconv.Itoa(c.Port),
		"PGDATABASE=" + c.Database,
		"PGUSER=" + c.User,
		"PGSSLMODE=" + c.SSLMode,
		"PGCONNECT_TIMEOUT=5",
		"PGOPTIONS=-c search_path=pg_catalog,pg_temp",
		"PGPASSFILE=/dev/null",
		"PGSERVICEFILE=/dev/null",
	}
	if c.Password != "" {
		env = append(env, "PGPASSWORD="+c.Password)
	}
	return env
}

func sameHost(configured, enrolled string) bool {
	if IsSocketHost(configured) || IsSocketHost(enrolled) {
		return configured == enrolled
	}
	return strings.EqualFold(configured, enrolled)
}

func (c *RunnerConfig) IsUnixSocket() bool { return IsSocketHost(c.Host) }

func (c *RunnerConfig) SameEndpoint(e Enrollment) bool {
	return c.Database == e.Database && sameHost(c.Host, e.Host) && c.Port == e.Port
}
