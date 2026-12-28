//go:build !linux

package tsubasa

import "errors"

func checkTransportPrerequisites(cfg Config) error {
	first, last, err := ListenPortRange(cfg.Port, cfg.Server)
	if err != nil {
		return err
	}
	if cfg.Server.transport() != "udp" || first != last || cfg.Carry != nil && cfg.Carry.Enabled {
		return errors.New("Tsubasa advanced listening configuration requires a Linux server")
	}
	return nil
}

func checkStartedTransport(cfg Config, _ int) error {
	return checkTransportPrerequisites(cfg)
}
