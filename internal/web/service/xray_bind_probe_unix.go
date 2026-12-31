//go:build linux || darwin || freebsd

package service

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// What a refused bind reports here; Windows has its own codes.
const (
	bindAddrInUse    = syscall.EADDRINUSE
	bindAddrNotAvail = syscall.EADDRNOTAVAIL
	bindDenied       = syscall.EACCES
)

// coreListenControl sets what the core sets on every listener: without SO_REUSEPORT a
// probe would refuse a port the core can share with another SO_REUSEPORT holder.
func coreListenControl(_, _ string, conn syscall.RawConn) error {
	var sockErr error
	if err := conn.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	}); err != nil {
		return err
	}
	return sockErr
}

// FreeBSD's pinned core never applies IPV6_V6ONLY to inbound sockets, so these probes fail closed.
func platformIPv6V6Only(fd uintptr) (int, error) {
	return unix.GetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY)
}
