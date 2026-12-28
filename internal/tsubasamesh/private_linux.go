//go:build linux

package tsubasamesh

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func meshOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || stat.Uid == uint32(os.Geteuid()))
}

// A mesh directory contains private identity state and a powerful upstream
// control socket. No symlink, shared/writable ancestor, or nonprivate final
// directory can enter this read-only adapter.
func validateMeshStateDir(dir string) error {
	bad := errors.New("untrusted Tsubasa mesh state directory")
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return bad
	}
	for current := dir; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || !info.IsDir() || !meshOwner(info) || info.Mode().Perm()&0o022 != 0 ||
			current == dir && info.Mode().Perm() != 0o700 {
			return bad
		}
		if current == "/" {
			return nil
		}
	}
}

func validateMeshSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 || !meshOwner(info) {
		return errors.New("untrusted Tsubasa mesh control socket")
	}
	return nil
}
