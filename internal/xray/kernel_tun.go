package xray

import (
	"encoding/json"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

// ForceUserspaceWireGuardTun sets noKernelTun on every WireGuard outbound and returns the tags
// it changed. Values stay raw so the template's other keys reach the core byte for byte.
func ForceUserspaceWireGuardTun(raw json_util.RawMessage) (json_util.RawMessage, []string) {
	var outbounds []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &outbounds); err != nil {
		return raw, nil
	}
	var moved []string
	for _, ob := range outbounds {
		var protocol string
		if json.Unmarshal(ob["protocol"], &protocol) != nil || !strings.EqualFold(protocol, "wireguard") {
			continue
		}
		var settings map[string]json.RawMessage
		if json.Unmarshal(ob["settings"], &settings) != nil || settings == nil {
			continue
		}
		wasUserspace := string(settings["noKernelTun"]) == "true"
		settings["noKernelTun"] = json.RawMessage("true")
		rewritten, err := json.Marshal(settings)
		if err != nil {
			continue
		}
		ob["settings"] = rewritten
		if !wasUserspace {
			var tag string
			_ = json.Unmarshal(ob["tag"], &tag)
			moved = append(moved, tag)
		}
	}
	rewritten, err := json.Marshal(outbounds)
	if err != nil {
		return raw, nil
	}
	return rewritten, moved
}

// KernelCapableWireGuardOutbound reports an outbound the core may put on a kernel TUN.
// Omitted, false, non-boolean and malformed noKernelTun values stay kernel-capable.
func KernelCapableWireGuardOutbound(raw []byte) bool {
	var outbound struct {
		Protocol string                     `json:"protocol"`
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if json.Unmarshal(raw, &outbound) != nil || !strings.EqualFold(outbound.Protocol, "wireguard") {
		return false
	}
	value, exists := outbound.Settings["noKernelTun"]
	if !exists {
		return true
	}
	var userspace bool
	if json.Unmarshal(value, &userspace) == nil {
		return !userspace
	}
	var text string
	if json.Unmarshal(value, &text) == nil && strings.EqualFold(strings.TrimSpace(text), "true") {
		return false
	}
	return true
}
