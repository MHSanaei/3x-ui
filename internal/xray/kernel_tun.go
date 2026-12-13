package xray

import (
	"encoding/json"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

type wireGuardTunMode uint8

const (
	notWireGuard wireGuardTunMode = iota
	wireGuardUserspace
	wireGuardKernel
	wireGuardInvalid
)

type outboundJSON struct {
	Tag      string           `json:"tag"`
	Protocol string           `json:"protocol"`
	Settings *json.RawMessage `json:"settings"`
}

func (o outboundJSON) wireGuardMode() wireGuardTunMode {
	if !strings.EqualFold(o.Protocol, "wireguard") {
		return notWireGuard
	}
	var settings struct {
		NoKernelTun bool `json:"noKernelTun"`
	}
	if o.Settings != nil && json.Unmarshal(*o.Settings, &settings) != nil {
		return wireGuardInvalid
	}
	if settings.NoKernelTun {
		return wireGuardUserspace
	}
	return wireGuardKernel
}

func (mode wireGuardTunMode) requiresCold() bool {
	return mode == wireGuardKernel || mode == wireGuardInvalid
}

// ForceUserspaceWireGuardTun converts kernel-capable settings before preflight or fallback.
// Invalid settings remain intact for the core to reject.
func ForceUserspaceWireGuardTun(raw json_util.RawMessage) (json_util.RawMessage, []string) {
	var outbounds []json.RawMessage
	if err := json.Unmarshal(raw, &outbounds); err != nil {
		return raw, nil
	}
	var moved []string
	for i, entry := range outbounds {
		var outbound outboundJSON
		if json.Unmarshal(entry, &outbound) != nil || outbound.wireGuardMode() != wireGuardKernel || outbound.Settings == nil {
			continue
		}
		var settings, fields map[string]json.RawMessage
		if json.Unmarshal(*outbound.Settings, &settings) != nil || settings == nil || json.Unmarshal(entry, &fields) != nil {
			continue
		}
		for key := range settings {
			if strings.EqualFold(key, "noKernelTun") {
				delete(settings, key)
			}
		}
		settings["noKernelTun"] = json.RawMessage("true")
		for key := range fields {
			if strings.EqualFold(key, "settings") {
				delete(fields, key)
			}
		}
		var err error
		fields["settings"], err = json.Marshal(settings)
		if err != nil {
			continue
		}
		rewritten, err := json.Marshal(fields)
		if err != nil {
			continue
		}
		outbounds[i] = rewritten
		moved = append(moved, outbound.Tag)
	}
	if len(moved) == 0 {
		return raw, nil
	}
	rewritten, err := json.Marshal(outbounds)
	if err != nil {
		return raw, nil
	}
	return rewritten, moved
}
