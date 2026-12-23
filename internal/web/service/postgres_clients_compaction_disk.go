package service

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

func checkPostgresFilesystemFree(paths []string, required int64, statfs func(string) (int64, error)) (int64, string, error) {
	if len(paths) == 0 || statfs == nil {
		return 0, "", errPostgresDiskUnverified
	}
	var minFree int64
	insufficient := false
	insufficientPath := ""
	seen := make(map[string]struct{}, len(paths))
	checked := 0
	for _, raw := range paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			return 0, "", errPostgresDiskUnverified
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return 0, "", errors.Join(errPostgresDiskUnverified, err)
		}
		if _, ok := seen[resolved]; ok {
			continue
		}
		seen[resolved] = struct{}{}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			return 0, "", errPostgresDiskUnverified
		}
		free, err := statfs(resolved)
		if err != nil || free < 0 {
			return 0, "", errors.Join(errPostgresDiskUnverified, err)
		}
		checked++
		if checked == 1 || free < minFree {
			minFree = free
		}
		if free < required && !insufficient {
			insufficient = true
			insufficientPath = resolved
		}
	}
	if checked == 0 {
		return 0, "", errPostgresDiskUnverified
	}
	if insufficient {
		return minFree, insufficientPath, errPostgresDiskInsufficient
	}
	return minFree, "", nil
}

func verifyPostgresDataDirectory(dataDir string, serverMajor int, relationPath string) error {
	if !filepath.IsAbs(dataDir) {
		return errPostgresDataDir
	}
	info, err := os.Stat(dataDir)
	if err != nil || !info.IsDir() {
		return errors.Join(errPostgresDataDir, err)
	}
	version, err := os.ReadFile(filepath.Join(dataDir, "PG_VERSION"))
	if err != nil || strings.TrimSpace(string(version)) != strconv.Itoa(serverMajor) {
		return errors.Join(errPostgresDataDir, err)
	}
	relationPath = strings.TrimSpace(relationPath)
	if relationPath == "" || filepath.IsAbs(relationPath) {
		return errPostgresDataDir
	}
	if _, err := os.Stat(filepath.Join(dataDir, filepath.FromSlash(relationPath))); err != nil {
		return errors.Join(errPostgresDataDir, err)
	}
	return nil
}

func postgresClientsTablespaceLocations(ctx context.Context, db *sql.DB, oid int64) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT COALESCE(pg_tablespace_location(t.oid), '')
		FROM (
			SELECT CASE WHEN c.reltablespace = 0 THEN d.dattablespace ELSE c.reltablespace END AS spc
			FROM pg_class c JOIN pg_database d ON d.datname = current_database()
			WHERE c.oid = $1::oid
			UNION
			SELECT CASE WHEN idx.reltablespace = 0 THEN d.dattablespace ELSE idx.reltablespace END
			FROM pg_index i
			JOIN pg_class idx ON idx.oid = i.indexrelid
			JOIN pg_database d ON d.datname = current_database()
			WHERE i.indrelid = $1::oid
		) AS spaces
		JOIN pg_tablespace t ON t.oid = spaces.spc`, oid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var locations []string
	for rows.Next() {
		var location string
		if err := rows.Scan(&location); err != nil {
			return nil, err
		}
		if location = strings.TrimSpace(location); location != "" {
			locations = append(locations, location)
		}
	}
	return locations, rows.Err()
}

func postgresClientsRelationPath(ctx context.Context, db *sql.DB, oid int64) (string, error) {
	var path string
	err := db.QueryRowContext(ctx, "SELECT pg_relation_filepath(c.oid) FROM pg_class c WHERE c.oid = $1::oid", oid).Scan(&path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(path), nil
}

func (c *postgresClientsCompactor) checkDiskHeadroom(ctx context.Context, db *sql.DB, lockConn *pgx.Conn, oid, required int64, serverMajor int) error {
	relationPath, err := postgresClientsRelationPath(ctx, db, oid)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.Join(errPostgresDiskUnverified, err)
	}
	var dataDir string
	if err := db.QueryRowContext(ctx, "SELECT current_setting('data_directory')").Scan(&dataDir); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	} else {
		dataDir = strings.TrimSpace(dataDir)
	}
	if dataDir == "" {
		var backendPID int
		if err := lockConn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&backendPID); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.Join(errPostgresDiskUnverified, err)
		}
		dataDir, err = c.localDataDir(backendPID)
		if err != nil {
			return errors.Join(errPostgresDiskUnverified, err)
		}
	}
	if err := verifyPostgresDataDirectory(dataDir, serverMajor, relationPath); err != nil {
		return errors.Join(errPostgresDiskUnverified, err)
	}
	locations, err := postgresClientsTablespaceLocations(ctx, db, oid)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.Join(errPostgresDiskUnverified, err)
	}
	paths := []string{dataDir, filepath.Join(dataDir, "pg_wal")}
	paths = append(paths, locations...)
	_, _, err = checkPostgresFilesystemFree(paths, required, c.statfs)
	return err
}
