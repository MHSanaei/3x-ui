package service

import (
	"encoding/json"
	"net/netip"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/version"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// inboundShadowsocksMethod extracts settings.method for Shadowsocks inbounds so
// the client UI can generate a valid PSK (base64 of the method's key length)
// for Shadowsocks 2022 ciphers. Returns "" for non-Shadowsocks inbounds.
func inboundShadowsocksMethod(protocol, settings string) string {
	if protocol != string(model.Shadowsocks) || settings == "" {
		return ""
	}
	if method, _, ok := scanTopLevelStringFields(settings, "method", ""); ok {
		return method
	}
	var s struct {
		Method string `json:"method"`
	}
	if err := json.Unmarshal([]byte(settings), &s); err != nil {
		return ""
	}
	return s.Method
}

// inboundCanEnableTlsFlow mirrors the frontend's canEnableTlsFlow: xray-core runs Vision over
// TLS/REALITY on raw TCP, or inside VLESS encryption on any transport but XDRIVE (#7182).
func inboundCanEnableTlsFlow(protocol, streamSettings, settings string) bool {
	return inboundCanEnableTlsFlowIdx(protocol, streamSettings, settings, nil)
}

func inboundCanEnableTlsFlowIdx(protocol, streamSettings, settings string, idx *fastSettingsIndex) bool {
	if protocol != string(model.VLESS) {
		return false
	}
	var stream struct {
		Network  string `json:"network"`
		Security string `json:"security"`
	}
	_ = json.Unmarshal([]byte(streamSettings), &stream)
	if stream.Network == "xdrive" {
		return false
	}
	if common.IsTCPTransport(stream.Network) && (stream.Security == "tls" || stream.Security == "reality") {
		return true
	}
	if idx != nil {
		return idx.hasVlessEnc
	}
	return vlessEncryptionEnabled(settings)
}

// nodeEligibleProtocols mirrors the frontend's NODE_ELIGIBLE_PROTOCOLS. A sidecar
// protocol's row is local on the node it is pushed to, so that panel runs it.
var nodeEligibleProtocols = map[model.Protocol]bool{
	model.VLESS:       true,
	model.VMESS:       true,
	model.Trojan:      true,
	model.Shadowsocks: true,
	model.Hysteria:    true,
	model.WireGuard:   true,
	model.MTProto:     true,
	model.AmneziaWG:   true,
	model.TUIC:        true,
	model.MASQUE:      true,
}

// nodeProtocolFirstRelease is the panel release that introduced each protocol
// newer than node support itself; an older node would hand it to Xray as-is.
var nodeProtocolFirstRelease = map[model.Protocol]string{
	model.MTProto:   "v3.5.0",
	model.AmneziaWG: "v3.7.0",
	model.TUIC:      "v3.8.0",
	model.MASQUE:    "v3.9.1",
}

// checkNodeCanHostProtocol refuses assigning protocol to nodeID unless the
// protocol may live on a node and that node's panel is new enough to run it.
func checkNodeCanHostProtocol(db *gorm.DB, nodeID int, protocol model.Protocol) error {
	if !nodeEligibleProtocols[protocol] {
		return common.NewErrorf("%s inbounds cannot be assigned to a node", protocol)
	}
	firstRelease, ok := nodeProtocolFirstRelease[protocol]
	if !ok {
		return nil
	}
	return checkNodePanel(db, nodeID, firstRelease, func(cmp int) bool { return cmp >= 0 },
		string(protocol)+" inbounds need "+firstRelease+" or newer")
}

// checkNodePanel refuses a node whose panel does not fit, given how its version compares with release.
func checkNodePanel(db *gorm.DB, nodeID int, release string, fits func(cmp int) bool, need string) error {
	var node model.Node
	if err := db.Select("id", "name", "panel_version").First(&node, nodeID).Error; err != nil {
		return err
	}
	if strings.TrimSpace(node.PanelVersion) == "" {
		return common.NewErrorf("node %q has not reported its panel version yet; %s", node.Name, need)
	}
	// A dev build reports "dev+<sha>": it tracks main, which carries everything.
	if cmp, ok := version.Compare(node.PanelVersion, release); ok && !fits(cmp) {
		return common.NewErrorf("node %q runs panel %s; %s", node.Name, node.PanelVersion, need)
	}
	return nil
}

// vlessEncryptionEnabled reports whether a VLESS inbound has VLESS-level
// encryption (vlessenc / ML-KEM) configured. When enabled these fields hold a
// generated dotted string (e.g. "mlkem768x25519plus.native.0rtt.<key>"); "none"
// or empty means off. The value is never the literal "vlessenc" — that is the
// name of the `xray vlessenc` CLI subcommand, not a stored value.
//
// Both fields are checked: decryption is the authoritative server-side value
// xray-core reads, while encryption is stored by the panel for link generation.
// The ML-KEM/X25519 buttons set both, but accepting either keeps the gate
// working for inbounds configured via the API or raw JSON.
func vlessEncryptionEnabled(settings string) bool {
	if settings == "" {
		return false
	}
	if enc, dec, ok := scanTopLevelStringFields(settings, "encryption", "decryption"); ok {
		return vlessEncValueSet(enc) || vlessEncValueSet(dec)
	}
	var s struct {
		Encryption string `json:"encryption"`
		Decryption string `json:"decryption"`
	}
	if err := json.Unmarshal([]byte(settings), &s); err != nil {
		return false
	}
	return vlessEncValueSet(s.Encryption) || vlessEncValueSet(s.Decryption)
}

// vlessEncValueSet reports whether a VLESS encryption/decryption field holds a
// real (generated) value rather than the "none"/empty sentinel.
func vlessEncValueSet(v string) bool {
	return v != "" && v != "none"
}

// inboundCanHostFallbacks gates the settings.fallbacks injection.
// Xray only honors fallbacks on VLESS and Trojan inbounds carried over
// TCP transport with TLS or Reality security. This is intentionally stricter
// than inboundCanEnableTlsFlow (which also accepts any vlessenc stream): fallbacks
// are a raw-TCP-only feature.
func inboundCanHostFallbacksWithDecryption(protocol model.Protocol, streamSettings string, vlessDecryption bool) bool {
	if protocol != model.VLESS && protocol != model.Trojan {
		return false
	}
	if protocol == model.VLESS && vlessDecryption {
		return false
	}
	return streamSupportsFallbacks(streamSettings)
}

func inboundCanHostFallbacks(ib *model.Inbound) bool {
	if ib == nil {
		return false
	}
	return inboundCanHostFallbacksWithDecryption(ib.Protocol, ib.StreamSettings, ib.Protocol == model.VLESS && vlessDecryptionEnabled(ib.Settings))
}

// streamSupportsFallbacks reports whether the stream is raw TCP carried over
// TLS or REALITY — the only transport Xray honors inbound fallbacks on (and the
// classic requirement for XTLS Vision before vlessenc).
func streamSupportsFallbacks(streamSettings string) bool {
	if streamSettings == "" {
		return false
	}
	var stream struct {
		Network  string `json:"network"`
		Security string `json:"security"`
	}
	if err := json.Unmarshal([]byte(streamSettings), &stream); err != nil {
		return false
	}
	if stream.Network != "tcp" {
		return false
	}
	return stream.Security == "tls" || stream.Security == "reality"
}

// validateVlessTestseed rejects invalid VLESS Vision testseed values at save
// before they can reach Xray-core's XtlsPadding (#7693).
func validateVlessTestseed(protocol, settings string) error {
	if !strings.EqualFold(protocol, string(model.VLESS)) || settings == "" {
		return nil
	}
	return xray.ValidateVLESSInboundTestseed([]byte(settings))
}

// validateTunSettings refuses at save the values xray-core refuses when it starts (#7288, #7460), which
// stops every inbound with it.
func validateTunSettings(protocol, settings string) error {
	if protocol != "tun" {
		return nil
	}
	var tunSettings struct {
		GUID                   string   `json:"guid"`
		Gateway                []string `json:"gateway"`
		DNS                    []string `json:"dns"`
		AutoSystemRoutingTable []string `json:"autoSystemRoutingTable"`
		AutoSystemWfpBlockLeak []string `json:"autoSystemWfpBlockLeak"`
	}
	if json.Unmarshal([]byte(settings), &tunSettings) != nil {
		return nil
	}
	if err := xray.ValidateTunWfpBlockLeak(tunSettings.AutoSystemWfpBlockLeak); err != nil {
		return common.NewError("TUN autoSystemWfpBlockLeak: ", err)
	}
	if err := xray.ValidateTunGUID(tunSettings.GUID); err != nil {
		return common.NewError("TUN guid: ", err)
	}
	isPrefix := func(value string) bool { _, err := netip.ParsePrefix(value); return err == nil }
	isAddr := func(value string) bool { _, err := netip.ParseAddr(value); return err == nil }
	for _, list := range []struct {
		name, want string
		values     []string
		valid      func(string) bool
	}{
		{"gateway", "an address with a prefix length", tunSettings.Gateway, isPrefix},
		{"dns", "an IP address", tunSettings.DNS, isAddr},
		{"autoSystemRoutingTable", "an address with a prefix length", tunSettings.AutoSystemRoutingTable, isPrefix},
	} {
		for _, value := range list.values {
			if !list.valid(value) {
				return common.NewErrorf("TUN %s: %q is not %s", list.name, value, list.want)
			}
		}
	}
	return nil
}

// validateClientConfigAllowedIPs checks the export-only [Peer] AllowedIPs that
// WireGuard/AmneziaWG .conf downloads, QRs and vpn:// links carry (#7343, #7072).
func validateClientConfigAllowedIPs(protocol model.Protocol, settings string) error {
	if protocol != model.WireGuard && protocol != model.AmneziaWG {
		return nil
	}
	var parsed struct {
		ClientAllowedIPs string `json:"clientAllowedIPs"`
		Server           *struct {
			ClientAllowedIPs string `json:"clientAllowedIPs"`
		} `json:"server"`
	}
	if json.Unmarshal([]byte(settings), &parsed) != nil {
		return nil
	}
	value := parsed.ClientAllowedIPs
	if protocol == model.AmneziaWG {
		value = ""
		if parsed.Server != nil {
			value = parsed.Server.ClientAllowedIPs
		}
	}
	if strings.TrimSpace(value) == "" {
		return nil
	}
	// TrimSpace below would also strip a trailing newline that then splits the line.
	if err := amneziawg.ValidateConfigValue("clientAllowedIPs", value); err != nil {
		return err
	}
	for entry := range strings.SplitSeq(value, ",") {
		if _, ok := parseWireguardAllowedIP(entry); !ok {
			return common.NewErrorf("clientAllowedIPs: invalid entry %q", strings.TrimSpace(entry))
		}
	}
	return nil
}
