package service

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const externalTrafficInformIntervalKey = "externalTrafficInformInterval"

type ExternalTrafficInformConfig struct {
	URI      string
	Interval time.Duration
}

// GetExternalTrafficInformConfig reads one committed settings snapshot without network I/O.
func (s *SettingService) GetExternalTrafficInformConfig(ctx context.Context) (ExternalTrafficInformConfig, error) {
	keys := []string{"externalTrafficInformEnable", "externalTrafficInformURI", externalTrafficInformIntervalKey}
	var rows []model.Setting
	if err := database.GetDB().WithContext(ctx).Where("key IN ?", keys).Find(&rows).Error; err != nil {
		return ExternalTrafficInformConfig{}, err
	}
	settings := make(map[string]string, len(rows))
	for _, row := range rows {
		settings[row.Key] = row.Value
	}
	enabled, err := strconv.ParseBool(effectiveSettingValue("externalTrafficInformEnable", settings["externalTrafficInformEnable"]))
	if err != nil {
		return ExternalTrafficInformConfig{}, errors.New("invalid external traffic inform enable flag")
	}
	if !enabled {
		return ExternalTrafficInformConfig{}, nil
	}
	seconds, err := strconv.Atoi(effectiveSettingValue(externalTrafficInformIntervalKey, settings[externalTrafficInformIntervalKey]))
	if err != nil || !validExternalTrafficInformInterval(seconds) {
		return ExternalTrafficInformConfig{}, errors.New("invalid external traffic inform interval")
	}
	uri, err := SanitizeHTTPURL(settings["externalTrafficInformURI"])
	if err != nil || uri == "" {
		return ExternalTrafficInformConfig{}, errors.New("missing or invalid external traffic inform URI")
	}
	return ExternalTrafficInformConfig{URI: uri, Interval: time.Duration(seconds) * time.Second}, nil
}

func validExternalTrafficInformInterval(seconds int) bool {
	return seconds >= 5 && seconds <= 3600
}
