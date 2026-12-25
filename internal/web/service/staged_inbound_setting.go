package service

import "github.com/mhsanaei/3x-ui/v3/internal/database"

const nodeStagedInboundEnableKey = "nodeStagedInboundEnable"

// StagedInboundEnabled is an explicit local opt-in. Read errors fail closed.
// getBool uses the existing settings cache and its normal invalidation rules.
func (s *SettingService) StagedInboundEnabled() bool {
	if database.GetDB() == nil {
		return false
	}
	enabled, err := s.getBool(nodeStagedInboundEnableKey)
	return err == nil && enabled
}
