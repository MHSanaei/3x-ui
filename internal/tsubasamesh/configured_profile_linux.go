//go:build linux

package tsubasamesh

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// trustedProfileAncestor accepts only root-owned non-writable directories.
// File descriptors keep ancestor traversal race-free and never follow symlinks.
func trustedProfileAncestor(fd int) bool {
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && st.Uid == 0 && st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Mode&0o022 == 0
}

func readTrustedConfiguredProfile(path string) ([]byte, error) {
	bad := errConfiguredProfile
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" || len(path) > 4096 ||
		strings.IndexByte(path, 0) >= 0 {
		return nil, bad
	}
	dir, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, bad
	}
	defer func() { _ = unix.Close(dir) }()
	if !trustedProfileAncestor(dir) {
		return nil, bad
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(dir, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, bad
		}
		if !trustedProfileAncestor(next) {
			_ = unix.Close(next)
			return nil, bad
		}
		_ = unix.Close(dir)
		dir = next
	}
	// NONBLOCK avoids hanging on a deliberately malformed FIFO.
	fd, err := unix.Openat(dir, parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, bad
	}
	f := os.NewFile(uintptr(fd), "mesh-profile")
	defer f.Close()
	var before, after unix.Stat_t
	if unix.Fstat(fd, &before) != nil || before.Uid != 0 || before.Mode&unix.S_IFMT != unix.S_IFREG ||
		(before.Mode&0o777 != 0o400 && before.Mode&0o777 != 0o600) ||
		before.Mode&0o7000 != 0 || before.Nlink != 1 || before.Size <= 0 || before.Size > maxConfiguredProfile {
		return nil, bad
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfiguredProfile+1))
	if err != nil || int64(len(raw)) != before.Size || unix.Fstat(fd, &after) != nil ||
		after.Dev != before.Dev || after.Ino != before.Ino || after.Uid != before.Uid || after.Mode != before.Mode ||
		after.Nlink != before.Nlink || after.Size != before.Size || after.Mtim != before.Mtim || after.Ctim != before.Ctim {
		return nil, bad
	}
	return raw, nil
}
