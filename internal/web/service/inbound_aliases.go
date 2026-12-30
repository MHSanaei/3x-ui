package service

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// usersKey is the name each protocol's account list is stored under. The core also calls all of them
// "users", which no panel reader knows and an older core ignores.
var usersKey = map[model.Protocol]string{
	model.HTTP:        "accounts",
	model.Mixed:       "accounts",
	model.VLESS:       "clients",
	model.VMESS:       "clients",
	model.Trojan:      "clients",
	model.Shadowsocks: "clients",
	model.Hysteria:    "clients",
	model.MASQUE:      "clients",
}

// canonicalizeSettingsNames stores posted settings under the names every panel reader looks for.
func canonicalizeSettingsNames(inbound *model.Inbound) {
	if inbound.Protocol == model.Tunnel {
		canonicalizeTunnelTarget(inbound)
		return
	}
	canonicalizeSettingsUsers(inbound)
}

func canonicalizeTunnelTarget(inbound *model.Inbound) {
	var settings map[string]any
	if json.Unmarshal([]byte(inbound.Settings), &settings) != nil || !model.RenameTunnelKeys(settings) {
		return
	}
	if out, err := json.MarshalIndent(settings, "", "  "); err == nil {
		inbound.Settings = string(out)
	}
}

// canonicalizeSettingsUsers stores a posted "users" list under the panel's own name. As in the core,
// a list already there under that name wins.
func canonicalizeSettingsUsers(inbound *model.Inbound) {
	key, ok := usersKey[inbound.Protocol]
	if !ok || !strings.Contains(inbound.Settings, `"users"`) {
		return
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(inbound.Settings), &settings) != nil {
		return
	}
	users, ok := settings["users"]
	if !ok {
		return
	}
	delete(settings, "users")
	if isJSONNull(settings[key]) && !isJSONNull(users) {
		settings[key] = users
	}
	if out, err := json.MarshalIndent(settings, "", "  "); err == nil {
		inbound.Settings = string(out)
	}
}

func isJSONNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

// canonicalizeStreamNetworkKey rewrites a stream to the names every panel reader looks for: "network"
// for "method", tcp for raw, xhttp for splithttp, and so on. The core's own precedence decides.
func canonicalizeStreamNetworkKey(streamSettings string) string {
	return canonicalizeStream(streamSettings, useCanonicalTransportNames)
}

func useCanonicalTransportNames(stream map[string]any) bool {
	changed := false
	if method, _ := stream["method"].(string); method != "" {
		stream["network"] = method
		delete(stream, "method")
		changed = true
	}
	if network, _ := stream["network"].(string); network != "" {
		if canonical := common.CanonicalTransport(network); canonical != network {
			stream["network"] = canonical
			changed = true
		}
	}
	if raw, ok := stream["rawSettings"]; ok {
		if raw != nil {
			stream["tcpSettings"] = raw
		}
		delete(stream, "rawSettings")
		changed = true
	}
	if split, ok := stream["splithttpSettings"]; ok {
		if stream["xhttpSettings"] == nil && split != nil {
			stream["xhttpSettings"] = split
		}
		delete(stream, "splithttpSettings")
		changed = true
	}
	xhttp, _ := stream["xhttpSettings"].(map[string]any)
	extra, _ := xhttp["extra"].(map[string]any)
	for _, settings := range []map[string]any{xhttp, extra} {
		if download, ok := settings["downloadSettings"].(map[string]any); ok && useCanonicalTransportNames(download) {
			changed = true
		}
	}
	return changed
}
