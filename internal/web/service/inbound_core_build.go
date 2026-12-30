package service

import (
	"encoding/json"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/streamcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// validateInboundCoreBuild refuses at save what the core refuses at startup, where one inbound holds back
// every later config change. A row already refused for the same reason stays editable.
func validateInboundCoreBuild(inbound, stored *model.Inbound) error {
	err := inboundCoreBuildError(inbound)
	if err == nil {
		return nil
	}
	if stored != nil {
		if before := inboundCoreBuildError(stored); before != nil && before.Error() == err.Error() {
			logger.Warningf("Inbound %q: saved, but Xray-core still refuses it: %v", stored.Tag, err)
			return nil
		}
	}
	return wirecodec.WithInboundConfigRejection(common.NewErrorf("Xray-core refuses this inbound: %v", err), wirecodec.InboundValidationFailed)
}

func inboundCoreBuildError(inbound *model.Inbound) error {
	// Settings of "null" are refused by the client parser, with a clearer reason.
	if servedOutsideXray(inbound.Protocol) || strings.TrimSpace(inbound.Settings) == "null" {
		return nil
	}
	if inbound.Protocol == model.Mixed {
		if err := mixedSettingsError(inbound.Settings); err != nil {
			return err
		}
	}
	probe := *inbound
	probe.Tag = ""
	probe.Settings = settingsForCoreBuild(inbound.Protocol, inbound.Settings)
	probe.StreamSettings = canonicalizeStream(inbound.StreamSettings, func(stream map[string]any) bool {
		return dropEmptyRandPackets(stream["finalmask"]) > 0
	})
	raw, err := json.Marshal(probe.GenXrayInboundConfig())
	if err != nil {
		return err
	}
	bits := inboundTransports(inbound.Protocol, inbound.StreamSettings, inbound.Settings)
	return xray.ValidateInboundStart(raw, inbound.NodeID == nil, xray.InboundSockets{
		TCP: bits&transportTCP != 0, UDP: bits&transportUDP != 0,
		UDPTransport: streamListener(inbound.StreamSettings) == transportUDP,
	})
}

// templateInboundCoreBuildError judges a template inbound as GetXrayConfig emits it.
func templateInboundCoreBuildError(inbound xray.InboundConfig) error {
	inbound.StreamSettings = json_util.RawMessage(canonicalizeStream(string(inbound.StreamSettings), streamcompat.ReplaceRefusedValues))
	raw, err := json.Marshal(inbound)
	if err != nil {
		return err
	}
	return xray.ValidateInboundConfig(raw, true)
}

// settingsForCoreBuild leaves the client list out: clients have their own validators, and building
// thousands of accounts on every save would only repeat them.
func settingsForCoreBuild(protocol model.Protocol, settings string) string {
	var parsed map[string]json.RawMessage
	if json.Unmarshal([]byte(settings), &parsed) != nil || parsed == nil {
		return settings
	}
	switch protocol {
	case model.HTTP, model.Mixed, model.Tunnel, "tun":
		return settings
	case model.WireGuard:
		// Without clients the core gets the stored peers as they are.
		if _, managed := parsed["clients"]; !managed {
			return settings
		}
		parsed["clients"] = json.RawMessage(`[]`)
	case model.Shadowsocks:
		// The core reads a pre-2022 cipher from the clients, so one has to be there to judge it.
		if xray.Shadowsocks2022KeyBytes(inboundShadowsocksMethod(string(protocol), settings)) == 0 {
			parsed["clients"] = json.RawMessage(`[{"email":"check","password":"check"}]`)
			break
		}
		fallthrough
	default:
		parsed["clients"] = json.RawMessage(`[]`)
	}
	out, err := json.Marshal(parsed)
	if err != nil {
		return settings
	}
	return string(out)
}

func mixedSettingsError(settings string) error {
	var parsed struct {
		IP *string `json:"ip"`
	}
	if json.Unmarshal([]byte(settings), &parsed) != nil {
		return nil
	}
	// A blank one is dropped on save, see dropUnusableMixedIP.
	if parsed.IP != nil && strings.TrimSpace(*parsed.IP) != "" {
		if err := xray.CheckSocksInboundIP(*parsed.IP); err != nil {
			return err
		}
	}
	if mixedServesAnyone(settings) {
		return common.NewError(`auth "password" needs at least one account: without one Xray-core serves HTTP proxy requests to anyone`)
	}
	return nil
}

// mixedServesAnyone reports a Mixed inbound that asks for a password but lists no account: SOCKS then
// lets nobody in, while the HTTP side of the same port skips the check.
func mixedServesAnyone(settings string) bool {
	var parsed struct {
		Auth     string            `json:"auth"`
		Accounts []json.RawMessage `json:"accounts"`
	}
	return json.Unmarshal([]byte(settings), &parsed) == nil && parsed.Auth == "password" && len(parsed.Accounts) == 0
}

func dropUnusableMixedIP(inbound *model.Inbound) {
	if inbound.Protocol != model.Mixed {
		return
	}
	if healed, ok := xray.DropUnusableSocksIP([]byte(inbound.Settings)); ok {
		inbound.Settings = string(healed)
	}
}
