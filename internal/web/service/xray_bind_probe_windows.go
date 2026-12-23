//go:build windows

package service

import "syscall"

func coreListenControl(_, _ string, _ syscall.RawConn) error { return nil }

func platformIPv6V6Only(fd uintptr) (int, error) {
	return syscall.GetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY)
}
