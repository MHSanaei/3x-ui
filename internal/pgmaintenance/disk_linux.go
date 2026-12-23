//go:build linux

package pgmaintenance

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func statPathSpace(path string) (string, int64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return "", 0, err
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return "", 0, err
	}
	//nolint:unconvert // Statfs_t.Bsize has architecture-dependent integer types.
	avail := int64(fs.Bavail) * int64(fs.Bsize)
	return fmt.Sprintf("%d", st.Dev), avail, nil
}
