// Package outboundcompat rewrites outbounds stored or written for older cores into the
// shape the pinned xray-core loads.
package outboundcompat

import "strings"

var nestedServerKeys = map[string]string{
	"vmess": "vnext", "vless": "vnext",
	"trojan": "servers", "shadowsocks": "servers", "socks": "servers", "http": "servers",
}

// FlattenServer lifts settings.vnext[0]/servers[0] and its first user into settings:
// xray-core 26.12.22 (#7505, #7599) refuses the nested key, even null, and stops.
func FlattenServer(outbound map[string]any) bool {
	protocol, _ := outbound["protocol"].(string)
	nestedKey, known := nestedServerKeys[strings.ToLower(protocol)]
	if !known {
		return false
	}
	settings, _ := outbound["settings"].(map[string]any)
	found := false
	for key, value := range settings {
		// The core's JSON decoder matches keys case-insensitively.
		if !strings.EqualFold(key, nestedKey) {
			continue
		}
		delete(settings, key)
		found = true
		// An older core read the nested list only when no flat address was set.
		if address, _ := settings["address"].(string); address == "" {
			liftFirstServer(settings, value)
		}
	}
	return found
}

func liftFirstServer(settings map[string]any, nested any) {
	server := firstObject(nested)
	for key, value := range server {
		if !strings.EqualFold(key, "users") {
			settings[key] = value
			continue
		}
		for userKey, userValue := range firstObject(value) {
			settings[userKey] = userValue
		}
	}
}

func firstObject(list any) map[string]any {
	entries, _ := list.([]any)
	if len(entries) == 0 {
		return nil
	}
	first, _ := entries[0].(map[string]any)
	return first
}
