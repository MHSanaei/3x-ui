//go:build unix

package pgmaintenance

import (
	"os"
	"syscall"
)

func fileOwnerUIDGID(info os.FileInfo) (int, int) {
	if os.Geteuid() != 0 {
		return -1, -1
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid)
	}
	return -1, -1
}
