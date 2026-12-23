//go:build linux

package service

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func postgresFilesystemFree(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 {
		return 0, errors.New("invalid filesystem block size")
	}
	blockSize := uint64(stat.Bsize)
	if stat.Bavail > uint64(math.MaxInt64)/blockSize {
		return math.MaxInt64, nil
	}
	return int64(stat.Bavail * blockSize), nil
}

func readLocalPostgresDataDirectory(pid int) (string, error) {
	if pid <= 0 {
		return "", errPostgresDataDir
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || !bytes.Contains(cmdline, []byte("postgres")) {
		return "", errors.Join(errPostgresDataDir, err)
	}
	dataDir, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
	if err != nil || !filepath.IsAbs(dataDir) {
		return "", errors.Join(errPostgresDataDir, err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "PG_VERSION")); err != nil {
		return "", errors.Join(errPostgresDataDir, err)
	}
	return strings.TrimSpace(dataDir), nil
}
