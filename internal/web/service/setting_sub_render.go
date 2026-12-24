package service

import (
	"context"
	"strconv"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type SubscriptionRenderSettings struct {
	HostSortMode            string
	Datepicker              string
	ShowIdentityOnAllLinks  bool
	InfoNodeEnabled         bool
	ExpiredTemplate         string
	TrafficDepletedTemplate string
	CalendarExpireInclusive bool
	CalendarExpireLocation  *time.Location
	// PublicHost is subDomain, else webDomain: the address links fall back to.
	PublicHost string
}

// GetSubscriptionRenderSettings loads the presentation settings for one preparation.
// Fall back to single-key reads on query failure to preserve partial results.
func (s *SettingService) GetSubscriptionRenderSettings() SubscriptionRenderSettings {
	settings, _ := s.getSubscriptionRenderSettings(context.Background())
	return settings
}

// GetSubscriptionRenderSettingsWithContext is GetSubscriptionRenderSettings with a
// request-local read so cancellation propagates instead of falling back to defaults.
func (s *SettingService) GetSubscriptionRenderSettingsWithContext(ctx context.Context) (SubscriptionRenderSettings, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SubscriptionRenderSettings{}, err
	}
	return s.getSubscriptionRenderSettings(ctx)
}

func (s *SettingService) getSubscriptionRenderSettings(ctx context.Context) (SubscriptionRenderSettings, error) {
	keys := []string{
		"subHostSortMode", "datepicker", "subShowIdentityOnAllLinks", "subInfoNodeEnable",
		"subExpiredTemplate", "subTrafficDepletedTemplate", "subCalendarExpireInclusive", "timeLocation",
		"subDomain", "webDomain",
	}
	get := s.getString
	var rows []model.Setting
	query := database.GetDB()
	if ctx != nil {
		query = query.WithContext(ctx)
	}
	if err := query.Select("key", "value").Where("key IN ?", keys).Order("id").Find(&rows).Error; err == nil {
		values := make(map[string]string, len(keys))
		for _, row := range rows {
			// The single-key getters use First, so keep the lowest id for duplicate keys.
			if _, exists := values[row.Key]; !exists {
				values[row.Key] = row.Value
			}
		}
		get = func(key string) (string, error) {
			if value, exists := values[key]; exists {
				return value, nil
			}
			return defaultValueMap[key], nil
		}
	} else if ctx != nil && ctx.Err() != nil {
		return SubscriptionRenderSettings{}, ctx.Err()
	}

	getBool := func(key string) bool {
		value, err := get(key)
		if err != nil {
			return false
		}
		enabled, _ := strconv.ParseBool(effectiveSettingValue(key, value))
		return enabled
	}
	var settings SubscriptionRenderSettings
	settings.HostSortMode, _ = get("subHostSortMode")
	settings.Datepicker, _ = get("datepicker")
	settings.ShowIdentityOnAllLinks = getBool("subShowIdentityOnAllLinks")
	settings.InfoNodeEnabled = getBool("subInfoNodeEnable")
	settings.ExpiredTemplate, _ = get("subExpiredTemplate")
	settings.TrafficDepletedTemplate, _ = get("subTrafficDepletedTemplate")
	settings.CalendarExpireInclusive = getBool("subCalendarExpireInclusive")
	if settings.CalendarExpireInclusive {
		if value, err := get("timeLocation"); err == nil {
			settings.CalendarExpireLocation = loadSettingTimeLocation(value)
		}
	}
	settings.PublicHost, _ = get("subDomain")
	if settings.PublicHost == "" {
		settings.PublicHost, _ = get("webDomain")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return SubscriptionRenderSettings{}, err
		}
	}
	return settings, nil
}
