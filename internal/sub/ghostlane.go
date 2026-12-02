package sub

import (
	"regexp"

	"github.com/gin-gonic/gin"
)

// Ghostlane identifies itself as Ghostlane/<version> (olcbox).
var ghostlaneUserAgentRegex = regexp.MustCompile(`(?i)^ghostlane/`)

// IsGhostlaneClient checks if the client user-agent identifies as Ghostlane.
func IsGhostlaneClient(userAgent string) bool {
	return ghostlaneUserAgentRegex.MatchString(userAgent)
}

// ApplyGhostlaneHeaders sends Ghostlane the Happ headers it reads by the same
// names: the new and fallback URLs, the info block and the expiry notice. The
// rest of the Happ tab configures Happ itself and stays Happ-only.
func ApplyGhostlaneHeaders(c *gin.Context, cfg HappConfig, isGhostlane bool) {
	ApplyHappHeaders(c, HappConfig{
		AutoDetect:          cfg.AutoDetect,
		NewUrl:              cfg.NewUrl,
		FallbackUrl:         cfg.FallbackUrl,
		SubInfoColor:        cfg.SubInfoColor,
		SubInfoText:         cfg.SubInfoText,
		SubInfoButtonText:   cfg.SubInfoButtonText,
		SubInfoButtonLink:   cfg.SubInfoButtonLink,
		SubExpire:           cfg.SubExpire,
		SubExpireButtonLink: cfg.SubExpireButtonLink,
		NotificationExpire:  cfg.NotificationExpire,
	}, isGhostlane)
}
