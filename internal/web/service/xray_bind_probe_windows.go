//go:build windows

package service

import "syscall"

// Winsock reports a refused bind by its own codes; syscall's E* constants are placeholders there.
const (
	bindAddrInUse    = syscall.Errno(10048)
	bindAddrNotAvail = syscall.Errno(10049)
	bindDenied       = syscall.WSAEACCES
)

func coreListenControl(_, _ string, _ syscall.RawConn) error { return nil }

func platformIPv6V6Only(fd uintptr) (int, error) {
	return syscall.GetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY)
}
