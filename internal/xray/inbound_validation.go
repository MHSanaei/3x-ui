package xray

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/common"

	xnet "github.com/xtls/xray-core/common/net"
)

var geoRulePrefixes = []string{"geosite:", "geoip:", "ext:", "ext-domain:", "ext-site:", "ext-ip:"}

// inboundCheckInput drops from an inbound what the build would read from disk: TLS credentials have their
// own check, geo databases are downloaded on first use, and a node's Lua scripts are on the node.
func inboundCheckInput(inbound []byte, hosted bool) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(inbound))
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	for key, value := range decoded {
		switch strings.ToLower(key) {
		case "streamsettings", "sniffing":
			decoded[key] = withoutHostFiles(value, hosted)
		case "settings":
			if err := refuseNullEntries(value); err != nil {
				return nil, err
			}
		}
	}
	return json.Marshal(decoded)
}

// refuseNullEntries keeps a null user or peer from the loader: it builds them in goroutines of its own,
// where the nil dereference takes the whole panel down past any recover.
func refuseNullEntries(settings any) error {
	object, _ := settings.(map[string]any)
	for key, value := range object {
		if list, ok := value.([]any); ok && slices.Contains(list, any(nil)) {
			return common.NewErrorf("%q lists null", key)
		}
	}
	return nil
}

func withoutHostFiles(node any, hosted bool) any {
	switch node := node.(type) {
	case map[string]any:
		for key, value := range node {
			if strings.EqualFold(key, "certificates") || !hosted && strings.EqualFold(key, "script") {
				delete(node, key)
				continue
			}
			node[key] = withoutHostFiles(value, hosted)
		}
		return node
	case []any:
		kept := make([]any, 0, len(node))
		for _, value := range node {
			if rule, ok := value.(string); ok && isGeoRule(rule) {
				continue
			}
			kept = append(kept, withoutHostFiles(value, hosted))
		}
		return kept
	default:
		return node
	}
}

func isGeoRule(rule string) bool {
	rule = strings.TrimLeft(rule, "!")
	return slices.ContainsFunc(geoRulePrefixes, func(prefix string) bool { return strings.HasPrefix(rule, prefix) })
}

// CheckSocksInboundIP refuses a SOCKS inbound's settings.ip that is not an IP address: the core binds it
// for each UDP associate and panics on anything else, a blank value included.
func CheckSocksInboundIP(ip string) error {
	if xnet.ParseAddress(ip).Family().IsIP() {
		return nil
	}
	return common.NewErrorf("SOCKS inbound \"ip\" %q is not an IP address", ip)
}

// DropUnusableSocksIP removes the settings.ip that CheckSocksInboundIP refuses. The core then answers
// with the address the client connected to.
func DropUnusableSocksIP(settings []byte) ([]byte, bool) {
	var parsed map[string]json.RawMessage
	if json.Unmarshal(settings, &parsed) != nil {
		return settings, false
	}
	changed := false
	for key, raw := range parsed {
		var ip string
		if strings.EqualFold(key, "ip") && json.Unmarshal(raw, &ip) == nil && CheckSocksInboundIP(ip) != nil {
			delete(parsed, key)
			changed = true
		}
	}
	if !changed {
		return settings, false
	}
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return out, true
}
