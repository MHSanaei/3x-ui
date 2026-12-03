package database

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
)

func postgresRestoreMarker() string {
	return filepath.Join(config.GetDBFolderPath(), "postgres-restore.pending")
}

// PostgresRestorePending indicates that this installation must repair restored
// data before opening the panel. The marker is outside the imported database.
func PostgresRestorePending() (bool, error) {
	_, err := os.Stat(postgresRestoreMarker())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// MarkPostgresRestorePending persists the admission barrier before importing.
func MarkPostgresRestorePending() error {
	path := postgresRestoreMarker()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	marker, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(marker.Sync(), marker.Close(), syncRestoreDirectory(path))
}

// ClearPostgresRestorePending is called only after successful data repair or
// after reopening the unchanged database from a rolled-back import.
func ClearPostgresRestorePending() error {
	path := postgresRestoreMarker()
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncRestoreDirectory(path)
}

func syncRestoreDirectory(path string) error {
	if runtime.GOOS == "windows" {
		// Windows does not expose directory fsync through os.File.Sync.
		return nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
