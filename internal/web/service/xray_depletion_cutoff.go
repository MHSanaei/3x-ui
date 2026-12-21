package service

import (
	"bytes"
	"encoding/json"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Exact SHA-256 digests of official released Xray executables whose real-core
// Shadowsocks TCP/UDP cutoff is verified. Empty until an official release qualifies.
var verifiedTargetedCutoffDigests = map[string]struct{}{}

var processExecutableIdentity = func(process *xray.Process) string {
	return process.ExecutableIdentity()
}

func processSupportsTargetedCutoff(process *xray.Process) bool {
	if len(verifiedTargetedCutoffDigests) == 0 || process == nil || !process.IsRunning() || process.Retired() {
		return false
	}
	identity := processExecutableIdentity(process)
	if identity == "" {
		return false
	}
	_, verified := verifiedTargetedCutoffDigests[identity]
	return verified
}

// targetedCutoffAuthorityValidLocked revalidates cutoff proof while holding the lifecycle lock.
func targetedCutoffAuthorityValidLocked(process *xray.Process, config *xray.Config) bool {
	return config != nil &&
		processSupportsTargetedCutoff(process) &&
		process == currentXrayProcess() &&
		process.GetConfig() == config &&
		XrayCredentialEndpoint(process.GetAPIPort()) == process &&
		!isManuallyStopped.Load() &&
		!databaseRestoring() &&
		!xrayState.isOwnershipUnverified() &&
		!xrayState.hasUnreapedChild() &&
		!xrayState.hotStateUnconfirmed() &&
		xrayState.pendingRecovery() == nil
}

func runningInboundSupportsTargetedCutoff(cfg *xray.Config, tag string) bool {
	if cfg == nil || tag == "" {
		return false
	}
	for i := range cfg.InboundConfigs {
		inbound := &cfg.InboundConfigs[i]
		if inbound.Tag == tag {
			return inboundConfigSupportsTargetedCutoff(inbound)
		}
	}
	return false
}

func inboundConfigSupportsTargetedCutoff(inbound *xray.InboundConfig) bool {
	if inbound == nil || inbound.Protocol != string(model.Shadowsocks) {
		return false
	}
	var settings struct {
		Method   string `json:"method"`
		Network  string `json:"network"`
		Password string `json:"password"`
		Clients  []struct {
			Method string `json:"method"`
		} `json:"clients"`
	}
	if err := json.Unmarshal(inbound.Settings, &settings); err != nil {
		return false
	}
	if settings.Method != "aes-256-gcm" || settings.Network != "tcp,udp" ||
		settings.Password != "" || len(settings.Clients) == 0 {
		return false
	}
	for i := range settings.Clients {
		if m := settings.Clients[i].Method; m != "" && m != "aes-256-gcm" {
			return false
		}
	}
	return plainTCPStreamSettings(inbound.StreamSettings)
}

func plainTCPStreamSettings(rawStream []byte) bool {
	stream := bytes.TrimSpace(rawStream)
	if len(stream) == 0 || bytes.Equal(stream, []byte("null")) {
		return true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(stream, &fields); err != nil {
		return false
	}
	var network string
	var hasTCP, hasRaw bool
	var transportRaw json.RawMessage
	for key, raw := range fields {
		switch key {
		case "network":
			if err := json.Unmarshal(raw, &network); err != nil {
				return false
			}
			if network != "" && network != "tcp" && network != "raw" {
				return false
			}
		case "security":
			var security string
			if err := json.Unmarshal(raw, &security); err != nil {
				return false
			}
			if security != "" && security != "none" {
				return false
			}
		case "tcpSettings":
			hasTCP = true
			transportRaw = raw
		case "rawSettings":
			hasRaw = true
			transportRaw = raw
		default:
			return false
		}
	}
	if hasTCP && hasRaw {
		return false
	}
	if (hasTCP && network == "raw") || (hasRaw && network == "tcp") {
		return false
	}
	if hasTCP || hasRaw {
		return noopRawTCPSettings(transportRaw)
	}
	return true
}

func noopRawTCPSettings(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	var opts map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &opts); err != nil {
		return false
	}
	for key, val := range opts {
		switch key {
		case "acceptProxyProtocol":
			var accept bool
			if err := json.Unmarshal(val, &accept); err != nil || accept {
				return false
			}
		case "header":
			if !noopTCPHeader(val) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func noopTCPHeader(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &header); err != nil {
		return false
	}
	for key, val := range header {
		if key != "type" {
			return false
		}
		var headerType string
		if err := json.Unmarshal(val, &headerType); err != nil {
			return false
		}
		if headerType != "" && headerType != "none" {
			return false
		}
	}
	return true
}
