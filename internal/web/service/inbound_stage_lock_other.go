//go:build !windows && !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package service

import "os"

func tryStageDirLock(*os.File) (bool, error) {
	return false, ErrInboundStageInvalid
}

func unlockStageDir(*os.File) error {
	return nil
}
