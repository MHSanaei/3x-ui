//go:build !(linux || darwin || freebsd)

package service

import "syscall"

func coreListenControl(_, _ string, _ syscall.RawConn) error { return nil }
