package service

import (
	"context"
	"strconv"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type SubscriptionRenderSettings struct {
	HostSortMode                string
	Datepicker                  string
	ShowIdentityOnAllLinks      bool
	InfoNodeEnabled             bool
	ExpiredTemplate             string
	TrafficDepletedTemplate     string
	PlaceholderEnabled          bool
	PlaceholderExpiredTemplate  string
	PlaceholderDepletedTemplate string
	PlaceholderDisabledTemplate string
	CalendarExpireInclusive     bool
	CalendarExpireLocation      *time.Location
	// PublicHost is subDomain, else webDomain: the address links fall back to.
	PublicHost string
}

// GetSubscriptionRenderSettings loads the presentation settings for one preparation.
// Fall back to single-key reads on query failure to preserve partial results.
func (s *SettingService) GetSubscriptionRenderSettings() SubscriptionRenderSettings {
	settings, _ := s.getSubscriptionRenderSettings(context.Background(), false, false)
	return settings
}

// GetSubscriptionRenderSettingsWithContext is GetSubscriptionRenderSettings with a
// request-local read so cancellation propagates instead of falling back to defaults.
func (s *SettingService) GetSubscriptionRenderSettingsWithContext(ctx context.Context) (SubscriptionRenderSettings, error) {
	return s.getSubscriptionRenderSettings(ctx, true, false)
}

// GetSubscriptionRenderSettingsForDownload fails closed instead of guessing a public
// host when the batched settings read fails.
func (s *SettingService) GetSubscriptionRenderSettingsForDownload(ctx context.Context) (SubscriptionRenderSettings, error) {
	return s.getSubscriptionRenderSettings(ctx, true, true)
}

func (s *SettingService) getSubscriptionRenderSettings(ctx context.Context, useContext, strict bool) (SubscriptionRenderSettings, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if useContext {
		if err := ctx.Err(); err != nil {
			return SubscriptionRenderSettings{}, err
		}
	}
	keys := []string{
		"subHostSortMode", "datepicker", "subShowIdentityOnAllLinks", "subInfoNodeEnable",
		"subExpiredTemplate", "subTrafficDepletedTemplate", "subCalendarExpireInclusive", "timeLocation",
		"subPlaceholderEnable", "subPlaceholderExpiredTemplate", "subPlaceholderDepletedTemplate",
		"subPlaceholderDisabledTemplate",
		"subDomain", "webDomain",
	}
	get := s.getString
	var rows []model.Setting
	query := database.GetDB()
	if useContext {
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
	} else if useContext {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return SubscriptionRenderSettings{}, ctxErr
		}
		if strict {
			return SubscriptionRenderSettings{}, err
		}
		get = func(key string) (string, error) {
			return s.getStringWithContext(ctx, key)
		}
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
	settings.PlaceholderEnabled = getBool("subPlaceholderEnable")
	settings.PlaceholderExpiredTemplate, _ = get("subPlaceholderExpiredTemplate")
	settings.PlaceholderDepletedTemplate, _ = get("subPlaceholderDepletedTemplate")
	settings.PlaceholderDisabledTemplate, _ = get("subPlaceholderDisabledTemplate")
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
	if useContext {
		if err := ctx.Err(); err != nil {
			return SubscriptionRenderSettings{}, err
		}
	}
	return settings, nil
}
