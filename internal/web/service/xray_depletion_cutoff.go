package service

import (
	"bytes"
	"encoding/json"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Exact upstream core revisions whose real-core Shadowsocks TCP/UDP cutoff is verified.
var verifiedTargetedCutoffBuilds = map[string]struct{}{
	"linux/amd64:git:d19d06ffaeff5fba72efdbbae80f9f4f0311453b": {},
}

var processBuildIdentity = func(process *xray.Process) string {
	return process.BuildIdentity()
}

func processSupportsTargetedCutoff(process *xray.Process) bool {
	if process == nil || !process.IsRunning() || process.Retired() {
		return false
	}
	identity := processBuildIdentity(process)
	if identity == "" {
		return false
	}
	_, verified := verifiedTargetedCutoffBuilds[identity]
	return verified
}

func targetedCutoffAuthorityValid(process *xray.Process) bool {
	return processSupportsTargetedCutoff(process) &&
		process == currentXrayProcess() &&
		XrayCredentialEndpoint(process.GetAPIPort()) == process &&
		!isManuallyStopped.Load() &&
		!databaseRestoring() &&
		!xrayState.isOwnershipUnverified() &&
		!xrayState.hasUnreapedStop()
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
		Method  string `json:"method"`
		Network string `json:"network"`
	}
	if err := json.Unmarshal(inbound.Settings, &settings); err != nil {
		return false
	}
	if settings.Method != "aes-256-gcm" || settings.Network != "tcp,udp" {
		return false
	}
	stream := bytes.TrimSpace(inbound.StreamSettings)
	if len(stream) == 0 || bytes.Equal(stream, []byte("null")) {
		return true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(stream, &fields); err != nil {
		return false
	}
	for key, raw := range fields {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return false
		}
		switch key {
		case "network":
			if value != "" && value != "tcp" && value != "raw" {
				return false
			}
		case "security":
			if value != "" && value != "none" {
				return false
			}
		default:
			return false
		}
	}
	return true
}
