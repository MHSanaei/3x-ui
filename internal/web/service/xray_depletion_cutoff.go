package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Exact SHA-256 digests of official released Xray executables whose real-core
// Shadowsocks TCP/UDP cutoff is verified. Empty until an official release qualifies.
var verifiedTargetedCutoffDigests = map[string]struct{}{}

var processExecutableIdentity = func(process *xray.Process) string {
	return process.ExecutableIdentity()
}

var processXrayVersion = func(process *xray.Process) string {
	return process.GetXrayVersion()
}

const installedCutoffDigestFile = "xray-cutoff.sha256"

var readRecordedCutoffDigest = readInstalledCutoffDigest

func installedCutoffDigestPath() string {
	return filepath.Join(config.GetBinFolderPath(), installedCutoffDigestFile)
}

func readInstalledCutoffDigest() string {
	raw, err := os.ReadFile(installedCutoffDigestPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// recordInstalledCutoffDigest proves which binary the cutoff source patch produced.
func recordInstalledCutoffDigest(patched bool, target string) error {
	path := installedCutoffDigestPath()
	if !patched {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	digest, err := fileSHA256(target)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(digest+"\n"), 0o644)
}

// Xray 26.12.22 added account-context cancellation to RemoveUser across multi-user proxies.
func xrayVersionSupportsBroadTargetedCutoff(version string) bool {
	version = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(version), "v"))
	if cut := strings.IndexAny(version, "-+ "); cut >= 0 {
		version = version[:cut]
	}
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return false
	}
	nums := make([]int, len(parts))
	for i, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		nums[i] = value
	}
	major, minor, patch := nums[0], nums[1], 0
	if len(nums) > 2 {
		patch = nums[2]
	}
	if major != 26 {
		return major > 26
	}
	if minor != 12 {
		return minor > 12
	}
	return patch >= 22
}

func processHasBroadTargetedCutoff(process *xray.Process) bool {
	if process == nil || !process.IsRunning() || process.Retired() {
		return false
	}
	if !xrayVersionSupportsBroadTargetedCutoff(processXrayVersion(process)) {
		return false
	}
	recorded := strings.TrimSpace(readRecordedCutoffDigest())
	if recorded == "" {
		return false
	}
	return processExecutableIdentity(process) == "sha256:"+recorded
}

func processSupportsTargetedCutoff(process *xray.Process) bool {
	if process == nil || !process.IsRunning() || process.Retired() {
		return false
	}
	if processHasBroadTargetedCutoff(process) {
		return true
	}
	if len(verifiedTargetedCutoffDigests) == 0 {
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
	return runningInboundSupportsTargetedCutoffForCore(cfg, tag, false)
}

func runningInboundSupportsTargetedCutoffForCore(cfg *xray.Config, tag string, broad bool) bool {
	if cfg == nil || tag == "" {
		return false
	}
	for i := range cfg.InboundConfigs {
		inbound := &cfg.InboundConfigs[i]
		if inbound.Tag == tag {
			if broad {
				return inboundConfigSupportsBroadTargetedCutoff(inbound)
			}
			return inboundConfigSupportsTargetedCutoff(inbound)
		}
	}
	return false
}

func inboundConfigSupportsBroadTargetedCutoff(inbound *xray.InboundConfig) bool {
	if inbound == nil {
		return false
	}
	switch model.Protocol(inbound.Protocol) {
	case model.VMESS, model.VLESS, model.Trojan, model.Shadowsocks, model.WireGuard, model.Hysteria, model.MASQUE:
		return true
	default:
		return false
	}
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
