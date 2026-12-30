package model

// RenameTunnelKeys stores a Tunnel's target under the names the form edits, keeping the core's
// precedence: an old name that is set beats the new one.
func RenameTunnelKeys(settings map[string]any) bool {
	changed := false
	for old, renamed := range map[string]string{"address": "rewriteAddress", "port": "rewritePort", "network": "allowedNetwork"} {
		value, ok := settings[old]
		if !ok {
			continue
		}
		if value != nil && value != float64(0) {
			settings[renamed] = value
		}
		delete(settings, old)
		changed = true
	}
	return changed
}
