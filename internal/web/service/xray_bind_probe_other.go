//go:build !(linux || darwin || freebsd || windows)

package service

import (
	"errors"
	"syscall"
)

func coreListenControl(_, _ string, _ syscall.RawConn) error { return nil }

// Platforms without this probe fail closed for configs that depend on sockopt.v6only.
func platformIPv6V6Only(uintptr) (int, error) {
	return 0, errors.New("IPV6_V6ONLY cannot be inspected on this OS")
}
