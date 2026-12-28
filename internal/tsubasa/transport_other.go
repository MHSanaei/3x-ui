//go:build !linux

package tsubasa

import "errors"

func checkTransportPrerequisites(cfg Config) error {
	if cfg.Server.transport() != "udp" {
		return errors.New("Tsubasa FakeTCP requires a Linux server")
	}
	return nil
}

func checkStartedTransport(cfg Config, _ int) error {
	return checkTransportPrerequisites(cfg)
}
