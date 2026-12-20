package service

import (
	"strconv"
	"time"
)

const (
	restartOnDepletedKey = "restartXrayOnClientDepleted"
	nodeFetchTimeoutKey  = "nodeTrafficFetchTimeout"
)

// GetRestartXrayOnClientDepleted inherits the old switch until explicitly configured.
func (s *SettingService) GetRestartXrayOnClientDepleted() (bool, error) {
	value, err := s.getString(restartOnDepletedKey)
	if err != nil {
		return false, err
	}
	if value == "" {
		return s.GetRestartXrayOnClientDisable()
	}
	return strconv.ParseBool(value)
}

func (s *SettingService) GetNodeTrafficFetchTimeout() (time.Duration, error) {
	seconds, err := s.getInt(nodeFetchTimeoutKey)
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds) * time.Second, nil
}
