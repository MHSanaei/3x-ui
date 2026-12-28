//go:build !linux

package tsubasa

import (
	"errors"
	"net"
)

func checkIPv6Prerequisites(cfg Config, _ []net.Addr) error {
	if cfg.TunnelAddressV6 != "" {
		return errors.New("Tsubasa dual-stack requires a Linux server")
	}
	return nil
}
