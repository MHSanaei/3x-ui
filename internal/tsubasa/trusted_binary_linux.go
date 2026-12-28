//go:build linux

package tsubasa

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// ResolveTrustedBinary checks the explicit administrator-configured executable
// and its ancestors before executing anything. A panel running as root must
// not run a file or a path replaceable by an unprivileged local account.
func ResolveTrustedBinary(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("Tsubasa binary requires an absolute administrator-configured path")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errors.New("Tsubasa binary does not resolve")
	}
	for current := resolved; ; current = filepath.Dir(current) {
		st, e := os.Stat(current)
		if e != nil {
			return "", errors.New("cannot inspect Tsubasa binary path")
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || sys.Uid != uint32(os.Geteuid()) && sys.Uid != 0 || st.Mode().Perm()&0o022 != 0 {
			return "", errors.New("Tsubasa binary path must be owned by root or the panel user and not writable by group/others")
		}
		if current == resolved {
			if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
				return "", errors.New("Tsubasa binary must be executable")
			}
		} else if !st.IsDir() {
			return "", errors.New("invalid Tsubasa binary ancestor")
		}
		if current == "/" {
			break
		}
	}
	// Check the lexical path's parents too so an attacker cannot replace the
	// symlink through a writable original directory. We execute the resolved path.
	for current := filepath.Dir(filepath.Clean(path)); ; current = filepath.Dir(current) {
		st, e := os.Stat(current)
		if e != nil || !st.IsDir() {
			return "", errors.New("cannot inspect Tsubasa binary parent")
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || sys.Uid != uint32(os.Geteuid()) && sys.Uid != 0 || st.Mode().Perm()&0o022 != 0 {
			return "", errors.New("Tsubasa binary parent is not administrator-controlled")
		}
		if current == "/" {
			break
		}
	}
	return resolved, nil
}
