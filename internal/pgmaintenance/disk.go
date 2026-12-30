package pgmaintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var (
	diskSafetyReserveBytes int64 = 512 << 20
	diskWALMinimumBytes    int64 = 128 << 20
	repackWorkspaceFactor        = int64(2)
)

type diskGroup struct {
	avail          int64
	workspaceBytes int64
	walBytes       int64
}

// The DBA-owned function exposes only the running server's data directory to
// the restricted owner role. The filesystem check is local to the runner.
func verifyDataDirectory(ctx context.Context, q *sql.Conn, configured string) (string, error) {
	var active string
	if err := q.QueryRowContext(ctx, "SELECT pg_catalog.xui_maintenance_data_directory()").Scan(&active); err != nil {
		return "disk_location_unverified", err
	}
	if !filepath.IsAbs(active) || !filepath.IsAbs(configured) {
		return "disk_location_unverified", errors.New("PostgreSQL data directory must be absolute")
	}
	actual, err := os.Stat(active)
	if err != nil {
		return "disk_location_unverified", err
	}
	expected, err := os.Stat(configured)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "disk_cluster_reenrollment_required", err
		}
		return "disk_location_unverified", err
	}
	if !actual.IsDir() || !expected.IsDir() || !os.SameFile(actual, expected) {
		return "disk_cluster_reenrollment_required", errors.New("active PostgreSQL data directory differs from configuration")
	}
	return "", nil
}

func resolveRequiredFilesystemPaths(ctx context.Context, q *sql.Conn, dataDir string, relationOID uint32) (tablespacePaths []string, walPath string, reason string, err error) {
	tablespacePaths = []string{dataDir}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT COALESCE(NULLIF(pg_tablespace_location(ts.oid), ''), $2)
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
		return nil, "", "disk_location_unverified", err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, "", "disk_location_unverified", err
		}
		tablespacePaths = append(tablespacePaths, path)
	}
	if err := rows.Err(); err != nil {
		return nil, "", "disk_location_unverified", err
	}
	var defaultTablespacePath string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(pg_tablespace_location(d.dattablespace), ''), $1)
		FROM pg_database d WHERE d.datname = current_database()`, dataDir).Scan(&defaultTablespacePath); err != nil {
		return nil, "", "disk_location_unverified", err
	}
	tablespacePaths = append(tablespacePaths, defaultTablespacePath)

	var tempTablespaces string
	if err := q.QueryRowContext(ctx, "SELECT current_setting('temp_tablespaces')").Scan(&tempTablespaces); err != nil {
		return nil, "", "disk_location_unverified", err
	}
	if strings.TrimSpace(tempTablespaces) != "" {
		// Reject ambiguous or partially resolvable lists before checking space.
		names := strings.Split(tempTablespaces, ",")
		for i, name := range names {
			names[i] = strings.TrimSpace(name)
			if names[i] == "" || strings.ContainsAny(names[i], "\"\\") {
				return nil, "", "disk_location_unverified", nil
			}
		}
		names = sortedUnique(names)
		tempRows, err := q.QueryContext(ctx, `SELECT COALESCE(NULLIF(pg_tablespace_location(oid), ''), $2)
			FROM pg_tablespace
			WHERE spcname = ANY($1::text[])`, names, dataDir)
		if err != nil {
			return nil, "", "disk_location_unverified", err
		}
		defer tempRows.Close()
		var count int
		for tempRows.Next() {
			var path string
			if err := tempRows.Scan(&path); err != nil {
				return nil, "", "disk_location_unverified", err
			}
			count++
			tablespacePaths = append(tablespacePaths, path)
		}
		if err := tempRows.Err(); err != nil {
			return nil, "", "disk_location_unverified", err
		}
		if count != len(names) {
			return nil, "", "disk_location_unverified", nil
		}
	}
	tablespacePaths = sortedUnique(tablespacePaths)
	if len(tablespacePaths) == 0 {
		return nil, "", "disk_location_unverified", nil
	}
	return tablespacePaths, filepath.Join(dataDir, "pg_wal"), "", nil
}

// verifySandboxFilesystemAccess proves the runner sandbox can stat and query space
// on data_directory, tablespaces, and pg_wal without reading table bloat.
func verifySandboxFilesystemAccess(ctx context.Context, q *sql.Conn, dataDir string, relationOID uint32) (string, error) {
	tablespacePaths, walPath, reason, err := resolveRequiredFilesystemPaths(ctx, q, dataDir, relationOID)
	if err != nil || reason != "" {
		return reason, err
	}
	for _, p := range append(tablespacePaths, walPath) {
		if !filepath.IsAbs(p) {
			return "disk_location_unverified", nil
		}
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			return "disk_location_unverified", err
		}
		if _, _, err := statPathSpace(p); err != nil {
			return "disk_location_unverified", err
		}
	}
	return "", nil
}

func checkDiskHeadroom(ctx context.Context, q *sql.Conn, dataDir string, relationOID uint32, relationBytes int64) (string, error) {
	tablespacePaths, walPath, reason, err := resolveRequiredFilesystemPaths(ctx, q, dataDir, relationOID)
	if err != nil || reason != "" {
		return reason, err
	}
	if relationBytes <= 0 || relationBytes > (1<<62)/repackWorkspaceFactor {
		return "disk_location_unverified", nil
	}
	groups := map[string]*diskGroup{}
	for _, path := range tablespacePaths {
		if !filepath.IsAbs(path) {
			return "disk_location_unverified", nil
		}
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			return "disk_location_unverified", err
		}
		dev, avail, err := statPathSpace(path)
		if err != nil {
			return "disk_location_unverified", err
		}
		group := groups[dev]
		if group == nil {
			group = &diskGroup{avail: avail}
			groups[dev] = group
		}
		required := repackWorkspaceFactor * relationBytes
		if required > group.workspaceBytes {
			group.workspaceBytes = required
		}
	}
	if info, err := os.Stat(walPath); err != nil || !info.IsDir() {
		return "disk_location_unverified", err
	}
	walDev, walAvail, err := statPathSpace(walPath)
	if err != nil {
		return "disk_location_unverified", err
	}
	walGroup := groups[walDev]
	if walGroup == nil {
		walGroup = &diskGroup{avail: walAvail}
		groups[walDev] = walGroup
	}
	walRequired := max(relationBytes, diskWALMinimumBytes)
	if walRequired > walGroup.walBytes {
		walGroup.walBytes = walRequired
	}
	for _, group := range groups {
		required := group.workspaceBytes + group.walBytes + diskSafetyReserveBytes
		if group.avail < required {
			return "insufficient_disk_headroom", fmt.Errorf("available=%d required=%d", group.avail, required)
		}
	}
	return "", nil
}
