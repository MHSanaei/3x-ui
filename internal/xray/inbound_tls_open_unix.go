//go:build unix

package xray

import (
	"os"

	"golang.org/x/sys/unix"
)

func openInboundTLSFile(path string) (*os.File, error) {
	// Follow renewal symlinks. A raced replacement with a pipe must not block open.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}
