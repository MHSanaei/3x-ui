package sub

import (
	"regexp"

	"github.com/gin-gonic/gin"
)

// Ghostlane identifies itself as Ghostlane/<version> (olcbox).
var ghostlaneUserAgentRegex = regexp.MustCompile(`(?i)^ghostlane/`)

// ghostlaneOffHeaders are the controls Ghostlane keeps until told otherwise: a
// missing header leaves the last value in place, so a cleared one is sent as 0.
// Ghostlane 1.0.514 and earlier read no off value for the fallback URL: to them
// a 0 is a missing header, and they keep the last fallback.
var ghostlaneOffHeaders = []string{"Fallback-Url", "Sub-Info-Text", "Sub-Expire", "Notification-Subs-Expire"}

// IsGhostlaneClient checks if the client user-agent identifies as Ghostlane.
func IsGhostlaneClient(userAgent string) bool {
	return ghostlaneUserAgentRegex.MatchString(userAgent)
}

// ApplyGhostlaneHeaders sends Ghostlane the Happ headers it reads: the new and fallback
// URLs, the info block and the expiry notice. The rest of the Happ tab stays Happ-only.
func ApplyGhostlaneHeaders(c *gin.Context, cfg HappConfig, isGhostlane bool) {
	if c == nil || c.Writer == nil || !cfg.Ghostlane || !isGhostlane {
		return
	}
	ApplyHappHeaders(c, HappConfig{
		AutoDetect:          true,
		NewUrl:              cfg.NewUrl,
		FallbackUrl:         cfg.FallbackUrl,
		SubInfoColor:        cfg.SubInfoColor,
		SubInfoText:         cfg.SubInfoText,
		SubInfoButtonText:   cfg.SubInfoButtonText,
		SubInfoButtonLink:   cfg.SubInfoButtonLink,
		SubExpire:           cfg.SubExpire,
		SubExpireButtonLink: cfg.SubExpireButtonLink,
		NotificationExpire:  cfg.NotificationExpire,
	}, true)
	header := c.Writer.Header()
	for _, name := range ghostlaneOffHeaders {
		if header.Get(name) == "" {
			header.Set(name, "0")
		}
	}
}
