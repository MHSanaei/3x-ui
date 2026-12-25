package outbound

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

// ErrTransferCoreExited means the temporary core stopped during a transfer.
var ErrTransferCoreExited = errors.New("transfer probe core exited")

// The default blackhole must still catch unmatched client traffic. Give only
// Xray's internal resolver a private route, separate from every test-in-*.
func transferDNS(raw json_util.RawMessage, outbounds []any) (json_util.RawMessage, string) {
	var dns map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &dns) != nil {
		return raw, ""
	}
	servers, _ := dns["servers"].([]any)
	if len(servers) == 0 {
		return raw, ""
	}
	tag := "transfer-dns"
	for n := 1; outboundsContainTag(outbounds, tag); n++ {
		tag = "transfer-dns-" + strconv.Itoa(n)
	}
	// Per-server tags override the top-level DNS tag, including names that
	// could accidentally send a resolver query through the proxy it resolves.
	for _, server := range servers {
		obj, _ := server.(map[string]any)
		for key := range obj {
			if strings.EqualFold(key, "tag") {
				delete(obj, key)
			}
		}
	}
	dns["tag"] = tag
	encoded, _ := json.Marshal(dns)
	return encoded, tag
}
