package xray

import (
	"strings"

	"github.com/xtls/xray-core/proxy/vless"
)

// VLESSFlow is the flow the core runs a stored one as. It knows one, whose "-udp443" variant concerns the
// client alone, and refuses its whole config over any other, for which this returns none.
func VLESSFlow(stored string) string {
	if strings.TrimSuffix(stored, "-udp443") == vless.XRV {
		return vless.XRV
	}
	return ""
}
