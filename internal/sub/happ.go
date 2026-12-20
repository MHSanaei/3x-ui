package sub

import (
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

var happUserAgentRegex = regexp.MustCompile(`(?i)\bhapp\b`)

// HappConfig holds all Happ client customization parameters.
type HappConfig struct {
	AutoDetect          bool
	ProviderId          string
	NewDomain           string
	NewUrl              string
	FallbackUrl         string
	SubInfoColor        string
	SubInfoText         string
	SubInfoButtonText   string
	SubInfoButtonLink   string
	SubExpire           bool
	SubExpireButtonLink string
	NotificationExpire  bool
	NoLimit             bool
	AlwaysHwid          bool
	TunMode             string
	TunType             string
	ExcludeRoutes       string
	ExcludeApns         bool
	ColorProfile        string
	PingType            string
	AutoConnect         bool
	AutoConnectType     string
	PerAppMode          string
	PerAppList          string
	LocalProxyAuth      string
}

// IsHappClient checks if the client user-agent identifies as Happ.
func IsHappClient(userAgent string) bool {
	return happUserAgentRegex.MatchString(userAgent)
}

func sanitizeHeaderValue(v string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(v), "\r", ""), "\n", "")
}

// warnInvalidHappMigrationConfig logs once per controller load when a stored Happ
// migration setting is invalid, naming only the setting key and error category.
func warnInvalidHappMigrationConfig(cfg HappConfig) {
	if !cfg.AutoDetect {
		return
	}
	if strings.TrimSpace(cfg.NewDomain) != "" {
		if _, err := common.NormalizeHappNewDomain(cfg.NewDomain); err != nil {
			logger.Warningf("sub: ignoring invalid Happ migration setting subHappNewDomain (reason=invalid_domain); New-Domain header will be omitted until updated in Settings -> Subscription -> Happ")
		}
	}
	for _, field := range []struct {
		key    string
		header string
		value  string
	}{
		{"subHappNewUrl", "New-Url", cfg.NewUrl},
		{"subHappFallbackUrl", "Fallback-Url", cfg.FallbackUrl},
	} {
		if strings.TrimSpace(field.value) == "" {
			continue
		}
		if _, err := common.ValidateHappMigrationURLTemplate(field.value); err != nil {
			logger.Warningf("sub: ignoring invalid Happ migration setting %s (reason=%s); %s header will be omitted until updated in Settings -> Subscription -> Happ", field.key, common.HappMigrationURLReason(err), field.header)
		}
	}
}

// ApplyHappHeaders sets standard and advanced Happ subscription headers.
func ApplyHappHeaders(c *gin.Context, cfg HappConfig, isHapp bool) {
	if c == nil || c.Writer == nil || !cfg.AutoDetect || !isHapp {
		return
	}
	if cfg.ProviderId != "" {
		c.Writer.Header().Set("ProviderID", strings.TrimSpace(cfg.ProviderId))
	}
	emittedNewURL := false
	if newUrl, err := common.ValidateHappMigrationURL(cfg.NewUrl); err == nil && newUrl != "" {
		c.Writer.Header().Set("New-Url", newUrl)
		emittedNewURL = true
	}
	// Happ docs do not define precedence when both New-Url and New-Domain appear together;
	// omit New-Domain whenever a full replacement New-Url is emitted.
	if !emittedNewURL {
		if newDomain, err := common.NormalizeHappNewDomain(cfg.NewDomain); err == nil && newDomain != "" {
			c.Writer.Header().Set("New-Domain", newDomain)
		}
	}
	if fallbackUrl, err := common.ValidateHappMigrationURL(cfg.FallbackUrl); err == nil && fallbackUrl != "" {
		c.Writer.Header().Set("Fallback-Url", fallbackUrl)
	}
	if text := sanitizeHeaderValue(cfg.SubInfoText); text != "" {
		color := strings.TrimSpace(cfg.SubInfoColor)
		switch strings.ToLower(color) {
		case "primary", "info":
			color = "blue"
		case "success":
			color = "green"
		case "warning", "danger":
			color = "red"
		case "":
			color = "blue"
		}
		c.Writer.Header().Set("Sub-Info-Color", color)
		c.Writer.Header().Set("Sub-Info-Text", text)
		if btnText := sanitizeHeaderValue(cfg.SubInfoButtonText); btnText != "" {
			c.Writer.Header().Set("Sub-Info-Button-Text", btnText)
		}
		if btnLink := sanitizeHeaderValue(cfg.SubInfoButtonLink); btnLink != "" {
			c.Writer.Header().Set("Sub-Info-Button-Link", btnLink)
		}
	}
	if cfg.SubExpire {
		c.Writer.Header().Set("Sub-Expire", "1")
		if link := strings.TrimSpace(cfg.SubExpireButtonLink); link != "" {
			c.Writer.Header().Set("Sub-Expire-Button-Link", link)
		}
	}
	if cfg.NotificationExpire {
		c.Writer.Header().Set("Notification-Subs-Expire", "1")
	}
	if cfg.NoLimit {
		c.Writer.Header().Set("No-Limit-Enabled", "1")
	}
	if cfg.AlwaysHwid {
		c.Writer.Header().Set("Subscription-Always-Hwid-Enable", "1")
	}
	if cfg.TunMode != "" {
		c.Writer.Header().Set("Tun-Mode", cfg.TunMode)
	}
	if cfg.TunType != "" {
		c.Writer.Header().Set("Tun-Type", cfg.TunType)
	}
	if routes := strings.TrimSpace(cfg.ExcludeRoutes); routes != "" {
		c.Writer.Header().Set("Exclude-Routes", routes)
	}
	if cfg.ExcludeApns {
		c.Writer.Header().Set("Exclude-Apns-Enable", "true")
	}
	if profile := sanitizeHeaderValue(cfg.ColorProfile); profile != "" {
		c.Writer.Header().Set("Color-Profile", profile)
	}
	if ping := strings.TrimSpace(cfg.PingType); ping != "" {
		if strings.EqualFold(ping, "http") {
			ping = "proxy"
		}
		c.Writer.Header().Set("Ping-Type", ping)
	}
	if cfg.AutoConnect {
		c.Writer.Header().Set("Subscription-Autoconnect", "1")
		autoType := strings.TrimSpace(cfg.AutoConnectType)
		switch strings.ToLower(autoType) {
		case "fastest":
			autoType = "lowestdelay"
		case "last":
			autoType = "lastused"
		}
		if autoType != "" {
			c.Writer.Header().Set("Subscription-Autoconnect-Type", autoType)
		}
	}
	// Happ's local SOCKS/HTTP inbounds default to no auth, so any app on the device can use them
	// to reach the tunnel and learn the server address; these are standard headers (no ProviderID).
	if mode := strings.TrimSpace(cfg.LocalProxyAuth); mode != "" {
		c.Writer.Header().Set("Socks-Auth-Mode", mode)
		c.Writer.Header().Set("Http-Auth-Mode", mode)
	}
	if mode := strings.TrimSpace(cfg.PerAppMode); mode != "" && mode != "off" {
		switch strings.ToLower(mode) {
		case "include":
			mode = "on"
		case "exclude":
			mode = "bypass"
		}
		c.Writer.Header().Set("Per-App-Proxy-Mode", mode)
		if list := strings.TrimSpace(cfg.PerAppList); list != "" {
			c.Writer.Header().Set("Per-App-Proxy-List", list)
		}
	}
}
