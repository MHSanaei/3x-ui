package sub

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/smproxy"
)

type SMProxyConfig struct {
	AutoDetect bool
	LinkEnable bool
	Headers    []smproxy.Header
}

// IsSMProxyClient identifies SMProxy's own UA, never an embedded mention in another app.
func IsSMProxyClient(ua string) bool { return strings.HasPrefix(strings.ToLower(ua), "smproxy/") }

func ApplySMProxyHeaders(c *gin.Context, cfg SMProxyConfig) {
	if c == nil || c.Request == nil || c.Writer == nil || !cfg.AutoDetect || !IsSMProxyClient(c.GetHeader("User-Agent")) {
		return
	}
	smproxy.Apply(c.Writer.Header(), cfg.Headers)
}
