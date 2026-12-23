package pgmaintenance

import (
	"context"
	"database/sql"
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

func checkDiskHeadroom(ctx context.Context, q *sql.Conn, relationOID uint32, relationBytes int64) (string, error) {
	var dataDir string
	if err := q.QueryRowContext(ctx, "SELECT current_setting('data_directory')").Scan(&dataDir); err != nil {
		return "disk_location_unverified", err
	}
	if !filepath.IsAbs(dataDir) {
		return "disk_location_unverified", nil
	}
	tablespacePaths := []string{dataDir}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT COALESCE(NULLIF(pg_tablespace_location(ts.oid), ''), $2)
		FROM (
			SELECT c.reltablespace AS spc FROM pg_class c WHERE c.oid = $1::oid
			UNION
			SELECT c.reltablespace FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid WHERE i.indrelid = $1::oid
			UNION
			SELECT c.reltablespace FROM pg_class c JOIN pg_class t ON t.reltoastrelid = c.oid WHERE t.oid = $1::oid
		) rel
		CROSS JOIN LATERAL (
			SELECT CASE WHEN rel.spc = 0 THEN (SELECT dattablespace FROM pg_database WHERE datname = current_database()) ELSE rel.spc END AS oid
		) resolved
		JOIN pg_tablespace ts ON ts.oid = resolved.oid`, relationOID, dataDir)
	if err != nil {
		return "disk_location_unverified", err
	}
	defer rows.Close()
	tablespacePaths = tablespacePaths[:0]
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return "disk_location_unverified", err
		}
		tablespacePaths = append(tablespacePaths, path)
	}
	if err := rows.Err(); err != nil {
		return "disk_location_unverified", err
	}
	var defaultTablespacePath string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(pg_tablespace_location(d.dattablespace), ''), $1)
		FROM pg_database d WHERE d.datname = current_database()`, dataDir).Scan(&defaultTablespacePath); err != nil {
		return "disk_location_unverified", err
	}
	tablespacePaths = append(tablespacePaths, defaultTablespacePath)

	var tempTablespaces string
	if err := q.QueryRowContext(ctx, "SELECT current_setting('temp_tablespaces')").Scan(&tempTablespaces); err != nil {
		return "disk_location_unverified", err
	}
	if strings.TrimSpace(tempTablespaces) == "" {
		tablespacePaths = append(tablespacePaths, dataDir)
	} else {
		tempRows, err := q.QueryContext(ctx, `SELECT COALESCE(NULLIF(pg_tablespace_location(oid), ''), $2)
			FROM pg_tablespace
			WHERE spcname = ANY(string_to_array($1, ','))`, strings.ReplaceAll(tempTablespaces, " ", ""), dataDir)
		if err != nil {
			return "disk_location_unverified", err
		}
		defer tempRows.Close()
		var count int
		for tempRows.Next() {
			var path string
			if err := tempRows.Scan(&path); err != nil {
				return "disk_location_unverified", err
			}
			count++
			tablespacePaths = append(tablespacePaths, path)
		}
		if err := tempRows.Err(); err != nil {
			return "disk_location_unverified", err
		}
		if count == 0 {
			return "disk_location_unverified", nil
		}
	}
	tablespacePaths = sortedUnique(tablespacePaths)
	if len(tablespacePaths) == 0 {
		return "disk_location_unverified", nil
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
	walPath := filepath.Join(dataDir, "pg_wal")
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
