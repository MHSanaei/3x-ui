//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package service

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryStageDirLock(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func unlockStageDir(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}
