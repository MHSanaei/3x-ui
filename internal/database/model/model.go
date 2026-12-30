// Package model defines the database models and data structures used by the 3x-ui panel.
package model

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Protocol represents the protocol type for Xray inbounds.
type Protocol string

// Protocol constants for different Xray inbound protocols.
// Hysteria v2 is not a distinct protocol — it is plain "hysteria"
// with streamSettings.version = 2. The share-link URI scheme
// "hysteria2://" is independent of this and is still emitted by the
// link generator when the stream version is 2.
const (
	VMESS       Protocol = "vmess"
	VLESS       Protocol = "vless"
	Tunnel      Protocol = "tunnel"
	HTTP        Protocol = "http"
	Trojan      Protocol = "trojan"
	Shadowsocks Protocol = "shadowsocks"
	Mixed       Protocol = "mixed"
	WireGuard   Protocol = "wireguard"
	Hysteria    Protocol = "hysteria"
	MTProto     Protocol = "mtproto"
	AmneziaWG   Protocol = "amneziawg"
	TUIC        Protocol = "tuic"
	MASQUE      Protocol = "masque"
)

// HasClientPassword reports that the protocol tells its clients apart by a password.
func (p Protocol) HasClientPassword() bool {
	switch p {
	case Trojan, Shadowsocks, TUIC, MASQUE:
		return true
	}
	return false
}

// User represents a user account in the 3x-ui panel.
type User struct {
	Id         int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	LoginEpoch int64  `json:"-" gorm:"default:0"`
}

// Inbound represents an Xray inbound configuration with traffic statistics and settings.
type Inbound struct {
	SnapshotRevision string `json:"-" gorm:"->;not null;default:''"`
	Id               int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement" example:"1"`                                                                                                     // Unique identifier
	UserId           int    `json:"-" gorm:"index:idx_inbounds_user_id"`                                                                                                                          // Associated user ID
	Up               int64  `json:"up" form:"up"`                                                                                                                                                 // Upload traffic in bytes
	Down             int64  `json:"down" form:"down"`                                                                                                                                             // Download traffic in bytes
	Total            int64  `json:"total" form:"total"`                                                                                                                                           // Total traffic limit in bytes
	Remark           string `json:"remark" form:"remark" example:"VLESS-443"`                                                                                                                     // Human-readable remark
	SubSortIndex     int    `json:"subSortIndex" form:"subSortIndex" gorm:"default:1" validate:"omitempty" example:"1"`                                                                           // Sort order of this inbound's links in subscription output only (lower first; negatives allowed; 0/omitted → 1; ties by id)
	ExcludeFromSub   bool   `json:"excludeFromSub" form:"excludeFromSub" gorm:"column:exclude_from_sub;default:false" example:"false"`                                                            // Whether to omit this inbound from subscription output while keeping it operational
	Enable           bool   `json:"enable" form:"enable" gorm:"index:idx_enable_traffic_reset,priority:1" example:"true"`                                                                         // Whether the inbound is enabled
	ExpiryTime       int64  `json:"expiryTime" form:"expiryTime"`                                                                                                                                 // Expiration timestamp
	TrafficReset     string `json:"trafficReset" form:"trafficReset" gorm:"default:never;index:idx_enable_traffic_reset,priority:2" validate:"omitempty,oneof=never hourly daily weekly monthly"` // Traffic reset schedule
	TrafficResetDay  int    `json:"trafficResetDay" form:"trafficResetDay" gorm:"default:1" validate:"omitempty,gte=1,lte=31" example:"1"`                                                        // Day of month for monthly traffic resets
	// TrafficResetZone is the time zone of the panel that manages this inbound; empty is this panel's own.
	TrafficResetZone     string               `json:"trafficResetZone,omitempty" form:"trafficResetZone" gorm:"not null;default:''" validate:"omitempty,max=64" example:"Europe/Berlin"`
	LastTrafficResetTime int64                `json:"lastTrafficResetTime" form:"lastTrafficResetTime" gorm:"default:0"`        // Last traffic reset timestamp
	ClientStats          []xray.ClientTraffic `gorm:"foreignKey:InboundId;references:Id" json:"clientStats" form:"clientStats"` // Client traffic statistics

	// Older snapshots omit this field.
	PreserveClientTraffic *bool `json:"preserveClientTraffic,omitempty" form:"preserveClientTraffic" gorm:"not null;default:false"` // Keep client usage during scheduled inbound resets

	// Xray configuration fields
	Listen            string   `json:"listen" form:"listen"`
	Port              int      `json:"port" form:"port" validate:"gte=0,lte=65535" example:"443"`
	Protocol          Protocol `json:"protocol" form:"protocol" validate:"required,oneof=vmess vless trojan shadowsocks wireguard hysteria http mixed tunnel tun mtproto amneziawg tuic masque" example:"vless"`
	Settings          string   `json:"settings" form:"settings"`
	StreamSettings    string   `json:"streamSettings" form:"streamSettings"`
	Tag               string   `json:"tag" form:"tag" gorm:"unique" example:"in-443-tcp"`
	Sniffing          string   `json:"sniffing" form:"sniffing"`
	NodeID            *int     `json:"nodeId,omitempty" form:"nodeId" gorm:"index"`
	ShareAddrStrategy string   `json:"shareAddrStrategy" form:"shareAddrStrategy" gorm:"column:share_addr_strategy;default:node" validate:"omitempty,oneof=node listen custom"`
	ShareAddr         string   `json:"shareAddr" form:"shareAddr" gorm:"column:share_addr"`

	// Last confirmed wire payload SHA-256 on this inbound's node (#7762); empty means unknown.
	NodeDeliveredFp string `json:"-" form:"-" gorm:"->;column:node_delivered_fp;not null;default:''"`

	// CounterEpoch counts how often Up and Down started again from zero; 0 is a node that does not tell.
	CounterEpoch int64 `json:"-" form:"-" gorm:"not null;default:1"`
	// What the node's own counters held when they were last added here. Epoch 0 is none yet, when the
	// panel's count is the node's, and NodeCountersUnknown another server's.
	NodeCounterUp    int64 `json:"-" form:"-" gorm:"not null;default:0"`
	NodeCounterDown  int64 `json:"-" form:"-" gorm:"not null;default:0"`
	NodeCounterEpoch int64 `json:"-" form:"-" gorm:"not null;default:0"`

	// Transport only: a scoped push keeps the node's clients it neither lists nor names as removed.
	RosterScoped   bool     `json:"-" form:"rosterScoped" gorm:"-"`
	RemovedClients []string `json:"-" form:"removedClients" gorm:"-"`
	// Transport only: for each removed client the created_at its panel knew, 0 for unknown, and how many
	// milliseconds before the push it was removed. The node keeps one that was made since.
	RemovedStamps []int64 `json:"-" form:"removedStamps" gorm:"-"`
	RemovedAgo    []int64 `json:"-" form:"removedAgo" gorm:"-"`
	// RemovedAt is by this panel's clock, which the node's need not agree with, so a push sends RemovedAgo.
	RemovedAt []int64 `json:"-" form:"-" gorm:"-"`
	// Transport only: a push that names its changes leaves the node's own version of all else in place.
	NamesChanges   bool     `json:"-" form:"namesChanges" gorm:"-"`
	ChangedFields  []string `json:"-" form:"changedFields" gorm:"-"`
	ChangedClients []string `json:"-" form:"changedClients" gorm:"-"`
	// Transport only: the clients a push only adds to this inbound. The node runs them on another one already and
	// keeps the quota, deadline and other shared values it has for them.
	JoinedClients []string `json:"-" form:"joinedClients" gorm:"-"`
	// Transport only: the switches made by hand on the node that this panel knows of, one stamp per email.
	SwitchEmails []string `json:"-" form:"switchEmails" gorm:"-"`
	SwitchStamps []int64  `json:"-" form:"switchStamps" gorm:"-"`
	// NodeBase is what a push is compared with to name its changes; without one it claims everything.
	NodeBase *NodeInboundBase `json:"-" form:"-" gorm:"-"`
	// LacksFlags marks a report of a build without ExcludeFromSub and DisableFlow, which says nothing of them.
	LacksFlags bool `json:"-" form:"-" gorm:"-"`
	// Highest removal row a push carries, which its delivery acknowledges.
	RosterRemovalMark int64 `json:"-" form:"-" gorm:"-"`
	// The id its node gave it, kept for the push that deletes the copy once the row and its record are gone.
	RemoteId int `json:"-" form:"-" gorm:"-"`

	DisableFlow bool `json:"disableFlow" form:"disableFlow" gorm:"column:disable_flow;default:false" example:"false"`

	// OriginNodeGuid is the panelGuid of the node that physically hosts this
	// inbound, propagated up across hops (#4983). Empty for an inbound that
	// lives on this panel's own xray; set to the originating node's GUID when
	// the inbound was synced from a node (kept as-is across further hops). Lets
	// the master attribute a deeply nested inbound to the real node instead of
	// the intermediate one it was fetched through.
	OriginNodeGuid string `json:"originNodeGuid,omitempty" form:"originNodeGuid" gorm:"column:origin_node_guid;index"`

	// FallbackParent is populated by the API layer when this inbound is
	// attached as a fallback child of a VLESS/Trojan TCP-TLS master.
	// The frontend uses it to rewrite client-share links so they advertise
	// the master's externally reachable endpoint instead of the child's
	// loopback listen. Not persisted.
	FallbackParent *FallbackParentInfo `json:"fallbackParent,omitempty" gorm:"-"`
}

// FallbackParentInfo carries everything the frontend needs to rewrite a
// child inbound's client link: where to connect (the master's address
// and port) and which path matched on the master's fallbacks array.
// The frontend already has the master inbound in its dbInbounds list,
// so we only ship identifiers + the match path here.
type FallbackParentInfo struct {
	MasterId int    `json:"masterId"`
	Path     string `json:"path,omitempty"`
}

// OutboundTraffics tracks traffic statistics for Xray outbound connections.
type OutboundTraffics struct {
	Id    int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Tag   string `json:"tag" form:"tag" gorm:"unique"`
	Up    int64  `json:"up" form:"up" gorm:"default:0"`
	Down  int64  `json:"down" form:"down" gorm:"default:0"`
	Total int64  `json:"total" form:"total" gorm:"default:0"`
}

// InboundClientIps stores IP addresses associated with inbound clients for access control.
type InboundClientIps struct {
	Id          int    `json:"id" gorm:"primaryKey;autoIncrement"`
	ClientEmail string `json:"clientEmail" form:"clientEmail" gorm:"unique"`
	Ips         string `json:"ips" form:"ips"`
}

// MarshalJSON emits the Ips column as a real JSON array instead of an escaped
// JSON-text string. Empty or unparseable storage renders as null so API
// consumers don't have to special-case the legacy double-encoded shape.
func (ic InboundClientIps) MarshalJSON() ([]byte, error) {
	type alias InboundClientIps
	return json.Marshal(struct {
		alias
		Ips json.RawMessage `json:"ips"`
	}{
		alias: alias(ic),
		Ips:   jsonStringFieldToRaw(ic.Ips),
	})
}

// UnmarshalJSON accepts ips as either a JSON array (modern shape) or a
// JSON-encoded string (legacy shape), normalising back to the JSON-text the
// column stores.
func (ic *InboundClientIps) UnmarshalJSON(data []byte) error {
	type alias InboundClientIps
	aux := struct {
		*alias
		Ips json.RawMessage `json:"ips"`
	}{
		alias: (*alias)(ic),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	ic.Ips = jsonStringFieldFromRaw(aux.Ips)
	return nil
}

// HistoryOfSeeders tracks which database seeders have been executed to prevent re-running.
type HistoryOfSeeders struct {
	Id         int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SeederName string `json:"seederName"`
}

// ApiTokenUnixMillisecondsThreshold separates legacy millisecond timestamps
// from the seconds-based API token timestamp contract.
const ApiTokenUnixMillisecondsThreshold int64 = 100_000_000_000

const (
	ApiScopeAdmin     = "admin"
	ApiScopeMonitor   = "monitor"
	ApiScopeNodeSync  = "node-sync"
	ApiScopeNodeAdmin = "node-admin"
)

func IsKnownApiScope(s string) bool {
	return s == ApiScopeAdmin || s == ApiScopeMonitor || s == ApiScopeNodeSync || s == ApiScopeNodeAdmin
}

func IsNodeSyncApiScope(s string) bool {
	return s == ApiScopeNodeSync || s == ApiScopeNodeAdmin
}

type ApiToken struct {
	Id        int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Name      string `json:"name" gorm:"uniqueIndex;not null"`
	Token     string `json:"token" gorm:"not null;index:idx_api_tokens_token"` // SHA-256 hash; the plaintext is shown only once at creation
	Enabled   bool   `json:"enabled" gorm:"default:true"`
	CreatedAt int64  `json:"createdAt" gorm:"autoCreateTime"`
	Scope     string `json:"scope" gorm:"not null;default:admin"`
	ExpiresAt int64  `json:"expiresAt" gorm:"not null;default:0"`
}

// NodeCountersUnknown marks an inbound whose node was replaced. What the copy on the new server counts can be
// what the old one did, so its first sample is where counting goes on.
const NodeCountersUnknown = -1

// KnownToNode reports that the inbound's node has reported it or accepted a push of it.
func (i *Inbound) KnownToNode() bool {
	return i.OriginNodeGuid != "" || i.NodeDeliveredFp != ""
}

// PreservesClientTraffic reports whether a scheduled inbound reset keeps client usage.
func (i Inbound) PreservesClientTraffic() bool {
	return i.PreserveClientTraffic != nil && *i.PreserveClientTraffic
}

// HasTrafficResetSchedule reports whether the inbound has periodic resets enabled.
func (i *Inbound) HasTrafficResetSchedule() bool {
	return i.TrafficReset != "" && i.TrafficReset != "never"
}

// MarshalJSON emits settings, streamSettings, and sniffing as nested JSON
// objects rather than escaped strings, so API consumers don't need to JSON.parse
// a string inside a string. Empty fields render as null; fields whose stored
// text isn't valid JSON fall back to a JSON-encoded string so no data is lost.
func (i Inbound) MarshalJSON() ([]byte, error) {
	type alias Inbound
	return json.Marshal(struct {
		alias
		Settings       json.RawMessage `json:"settings"`
		StreamSettings json.RawMessage `json:"streamSettings"`
		Sniffing       json.RawMessage `json:"sniffing"`
	}{
		alias:          alias(i),
		Settings:       jsonStringFieldToRaw(i.Settings),
		StreamSettings: jsonStringFieldToRaw(i.StreamSettings),
		Sniffing:       jsonStringFieldToRaw(i.Sniffing),
	})
}

// UnmarshalJSON accepts settings, streamSettings, and sniffing as either a raw
// JSON object/array (the modern shape MarshalJSON emits) or a JSON-encoded
// string (the legacy shape). Either form is normalised back to the JSON-text
// string the DB column stores.
func (i *Inbound) UnmarshalJSON(data []byte) error {
	type alias Inbound
	aux := struct {
		*alias
		Settings       json.RawMessage `json:"settings"`
		StreamSettings json.RawMessage `json:"streamSettings"`
		Sniffing       json.RawMessage `json:"sniffing"`
	}{
		alias: (*alias)(i),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	i.Settings = jsonStringFieldFromRaw(aux.Settings)
	i.StreamSettings = jsonStringFieldFromRaw(aux.StreamSettings)
	i.Sniffing = jsonStringFieldFromRaw(aux.Sniffing)
	return nil
}

// NormalizeInboundWireJSON applies the same raw JSON field semantics as a
// marshaled and decoded Inbound, keeping number tokens and object order intact.
func NormalizeInboundWireJSON(value string) string {
	if value == "" {
		return ""
	}
	// jsonStringFieldToRaw always returns valid JSON. Marshal applies the
	// same compaction and HTML escaping as Inbound.MarshalJSON.
	raw, _ := json.Marshal(jsonStringFieldToRaw(value))
	return jsonStringFieldFromRaw(raw)
}

func jsonStringFieldToRaw(s string) json.RawMessage {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return json.RawMessage("null")
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	b, _ := json.Marshal(s)
	return b
}

func jsonStringFieldFromRaw(r json.RawMessage) string {
	trimmed := bytes.TrimSpace(r)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	return string(trimmed)
}

// hysteriaConfigVersion is the only hysteria version xray-core builds. Both
// the protocol settings and the transport settings answer anything else with
// "version != 2", and that error rejects the whole config — every other
// inbound on the server goes down with it, not just the hysteria one.
const hysteriaConfigVersion = 2

// HealHysteriaVersion pins a hysteria inbound's settings.version to the
// version xray-core accepts. Rows written before the panel settled on v2, or
// through the API and the raw JSON editor, can still carry the legacy 1 or no
// version at all, either of which stops the core from starting.
func HealHysteriaVersion(settings string) (string, bool) {
	return healVersionField(settings, nil)
}

// HealHysteriaStreamVersion does the same for the transport half,
// streamSettings.hysteriaSettings.version, which xray-core validates
// separately. An absent hysteriaSettings object is left alone.
func HealHysteriaStreamVersion(streamSettings string) (string, bool) {
	return healVersionField(streamSettings, []string{"hysteriaSettings"})
}

// healVersionField rewrites the "version" key of the object reached by path to
// hysteriaConfigVersion, reporting whether anything changed. A path that does
// not resolve to an object leaves the input untouched.
func healVersionField(raw string, path []string) (string, bool) {
	if raw == "" {
		return raw, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return raw, false
	}
	target := parsed
	for _, key := range path {
		next, ok := target[key].(map[string]any)
		if !ok {
			return raw, false
		}
		target = next
	}
	if version, ok := target["version"].(float64); ok && version == hysteriaConfigVersion {
		return raw, false
	}
	target["version"] = hysteriaConfigVersion
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return raw, false
	}
	return string(out), true
}

// NormalizeXhttpExtra applies Xray's replacement semantics to a decoded stream.
func NormalizeXhttpExtra(stream map[string]any) bool {
	xh, _ := stream["xhttpSettings"].(map[string]any)
	raw, wrapped := xh["extra"]
	if !wrapped {
		return false
	}
	inner, ok := raw.(map[string]any)
	if !ok && raw != nil {
		return false
	}
	flat := make(map[string]any, len(inner)+3)
	for k, v := range inner {
		flat[k] = v
	}
	for _, k := range []string{"host", "path", "mode"} {
		delete(flat, k)
		if v, ok := xh[k]; ok {
			flat[k] = v
		}
	}
	stream["xhttpSettings"] = flat
	return true
}

// StripInboundXhttpClientFields removes xHTTP knobs that belong on the
// client dialer and subscription share-link extras only. xray-core's XHTTP
// inbound listener does not consume them; the panel still stores them on
// the inbound row so buildXhttpExtra can push defaults to clients.
func StripInboundXhttpClientFields(streamSettings string) (string, bool) {
	if streamSettings == "" {
		return streamSettings, false
	}
	var stream map[string]any
	if err := json.Unmarshal([]byte(streamSettings), &stream); err != nil {
		return streamSettings, false
	}
	if stream["network"] != "xhttp" {
		return streamSettings, false
	}
	changed := NormalizeXhttpExtra(stream)
	xhttp, ok := stream["xhttpSettings"].(map[string]any)
	if !ok {
		return streamSettings, false
	}
	clientOnly := []string{
		"xmux",
		"downloadSettings",
		"scMinPostsIntervalMs",
		"uplinkChunkSize",
		"noGRPCHeader",
	}
	for _, key := range clientOnly {
		if _, has := xhttp[key]; has {
			delete(xhttp, key)
			changed = true
		}
	}
	if !changed {
		return streamSettings, false
	}
	out, err := json.MarshalIndent(stream, "", "  ")
	if err != nil {
		return streamSettings, false
	}
	return string(out), true
}

// GenXrayInboundConfig generates an Xray inbound configuration from the Inbound model.
func (i *Inbound) GenXrayInboundConfig() *xray.InboundConfig {
	listen := i.Listen
	if listen == "" {
		listen = "0.0.0.0"
	}
	// Encoded, not quoted by hand: an escaped "env:" prefix must stay literal text.
	encodedListen, _ := json.Marshal(listen)
	listen = string(encodedListen)
	protocol := string(i.Protocol)
	settings := i.Settings
	switch i.Protocol {
	case Shadowsocks:
		if healed, ok := HealShadowsocksClientMethods(settings); ok {
			settings = healed
		}
	case VMESS:
		if stripped, ok := StripVmessClientSecurity(settings); ok {
			settings = stripped
		}
	case VLESS:
		// Sanitize testseed before StripVlessInboundEncryption so duplicate keys
		// resolve in original document order rather than map-sorted order.
		if sanitized, ok := SanitizeVlessInboundTestseed(settings); ok {
			if i.Tag != "" {
				logger.Warningf("Inbound %q: dropping invalid VLESS testseed so Xray-core falls back to defaults", i.Tag)
			}
			settings = sanitized
		}
		if stripped, ok := StripVlessInboundEncryption(settings); ok {
			settings = stripped
		}
	case WireGuard:
		if converted, ok := WireguardClientsToPeers(settings); ok {
			settings = converted
		}
		if readable, ok := dropUnreadableWireguardPeers(i.Tag, settings); ok {
			settings = readable
		}
	case Hysteria:
		if healed, ok := HealHysteriaVersion(settings); ok {
			settings = healed
		}
	case MASQUE:
		if converted, ok := MasqueClientsToCore(settings); ok {
			settings = converted
		}
	case Mixed:
		if healed, ok := xray.DropUnusableSocksIP([]byte(settings)); ok {
			if i.Tag != "" {
				logger.Warningf("Inbound %q: dropping \"ip\", it is not an IP address and Xray-core crashes on it", i.Tag)
			}
			settings = string(healed)
		}
	}
	streamSettings := i.StreamSettings
	if stripped, ok := StripInboundXhttpClientFields(streamSettings); ok {
		streamSettings = stripped
	}
	if i.Protocol == Hysteria {
		if healed, ok := HealHysteriaStreamVersion(streamSettings); ok {
			streamSettings = healed
		}
	}
	return &xray.InboundConfig{
		Listen:         json_util.RawMessage(listen),
		Port:           i.Port,
		Protocol:       protocol,
		Settings:       json_util.RawMessage(settings),
		StreamSettings: json_util.RawMessage(streamSettings),
		Tag:            i.Tag,
		Sniffing:       json_util.RawMessage(i.Sniffing),
	}
}

func StripVmessClientSecurity(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	clients, ok := parsed["clients"].([]any)
	if !ok {
		return settings, false
	}
	changed := false
	for i := range clients {
		cm, ok := clients[i].(map[string]any)
		if !ok {
			continue
		}
		if _, has := cm["security"]; has {
			delete(cm, "security")
			clients[i] = cm
			changed = true
		}
	}
	if !changed {
		return settings, false
	}
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

// MasqueClientsToCore renames each client's panel "password" to the "pass" key the
// MASQUE server reads; xray-core refuses the whole inbound when one user's pass is empty.
func MasqueClientsToCore(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	clients, ok := parsed["clients"].([]any)
	if !ok {
		return settings, false
	}
	changed := false
	for i := range clients {
		cm, ok := clients[i].(map[string]any)
		if !ok {
			continue
		}
		password, has := cm["password"]
		if !has {
			continue
		}
		if _, set := cm["pass"]; !set {
			cm["pass"] = password
		}
		delete(cm, "password")
		changed = true
	}
	if !changed {
		return settings, false
	}
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

// WireguardPeerFromClient builds the xray wireguard inbound peer object for one
// WireGuard client. It is the single definition of the peer shape, shared by the
// full-config path (XrayService.GetXrayConfig) and the live AddInbound path
// (WireguardClientsToPeers), so both emit identical peers. The client's
// privateKey is intentionally omitted — it is the client's secret, not part of
// the server-side peer.
func WireguardPeerFromClient(c Client) map[string]any {
	peer := map[string]any{"email": c.Email, "level": 0}
	if c.PublicKey != "" {
		peer["publicKey"] = c.PublicKey
	}
	if len(c.AllowedIPs) > 0 {
		peer["allowedIPs"] = c.AllowedIPs
	}
	if c.PreSharedKey != "" {
		peer["preSharedKey"] = c.PreSharedKey
	}
	if ka := c.KeepAliveSeconds(); ka > 0 {
		peer["keepAlive"] = ka
	}
	return peer
}

// WireguardClientsToPeers rewrites a WireGuard inbound's settings JSON from the
// panel's client representation into the peers array xray-core's wireguard
// inbound expects. The panel stores WireGuard clients under "clients" (the shape
// every other protocol uses); xray is configured with "peers". GetXrayConfig
// already does this conversion when it builds the full config, but the live
// gRPC AddInbound paths (inbound create/edit and node reconcile) go through
// GenXrayInboundConfig directly — without the conversion they re-add the
// wireguard inbound with no peers, dropping every connected client until the
// next full restart. Clients are the source of truth and are always rebuilt
// into peers (matching GetXrayConfig), so the panel's empty "peers" placeholder
// never blocks the conversion. Idempotent: converting removes "clients", so a
// second call is a no-op, as is any inbound that carries no "clients".
func WireguardClientsToPeers(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	clients, ok := parsed["clients"].([]any)
	if !ok {
		return settings, false
	}
	peers := make([]any, 0, len(clients))
	for _, raw := range clients {
		cm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if enable, ok := cm["enable"].(bool); ok && !enable {
			continue
		}
		encoded, err := json.Marshal(cm)
		if err != nil {
			continue
		}
		var c Client
		if err := json.Unmarshal(encoded, &c); err != nil {
			continue
		}
		peers = append(peers, WireguardPeersFromClient(c)...)
	}
	delete(parsed, "clients")
	parsed["peers"] = peers
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

func StripVlessInboundEncryption(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	// Looking for the key at the top level first skips the client list instead of decoding it.
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(settings), &top); err != nil {
		return settings, false
	}
	if _, has := top["encryption"]; !has {
		return settings, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	delete(parsed, "encryption")
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

// SanitizeVlessInboundTestseed strips invalid VLESS testseed entries from
// legacy or hand-edited settings so Xray-core falls back to safe defaults (#7693).
func SanitizeVlessInboundTestseed(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	sanitized, changed := xray.SanitizeVLESSInboundTestseed([]byte(settings))
	if !changed {
		return settings, false
	}
	return string(sanitized), true
}

// ReplaceRemovedShadowsocksCipher maps ciphers that xray-core v26.7.11
// deleted ("none"/"plain" make the whole config fail with "unknown cipher
// method") to a still-supported replacement. Returns the replacement and
// true when the given method is one of the removed ciphers.
func ReplaceRemovedShadowsocksCipher(method string) (string, bool) {
	switch method {
	case "none", "plain":
		return "chacha20-ietf-poly1305", true
	}
	return method, false
}

// HealShadowsocksClientMethods normalises the `method` fields on a
// shadowsocks inbound's settings JSON before it leaves for xray-core:
//   - Ciphers removed upstream (none/plain): rewritten via
//     ReplaceRemovedShadowsocksCipher so one legacy row cannot prevent
//     xray from starting.
//   - Legacy ciphers (aes-*, chacha20-*): every client must carry a
//     per-user `method` matching the inbound's top-level method, otherwise
//     xray fails with "unsupported cipher method:".
//   - Shadowsocks 2022 (2022-blake3-*): xray's multi-user code rejects the
//     inbound with "users must have empty method" when a client carries
//     one — strip stale entries left over from a switch off a legacy
//     cipher.
//
// Returns the rewritten settings string and true when anything changed.
func HealShadowsocksClientMethods(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	method, _ := parsed["method"].(string)
	changed := false
	if replacement, removed := ReplaceRemovedShadowsocksCipher(method); removed {
		method = replacement
		parsed["method"] = method
		changed = true
	}
	clients, ok := parsed["clients"].([]any)
	if !ok {
		if !changed {
			return settings, false
		}
		out, err := json.MarshalIndent(parsed, "", "  ")
		if err != nil {
			return settings, false
		}
		return string(out), true
	}
	is2022 := strings.HasPrefix(method, "2022-blake3-")
	for i := range clients {
		cm, ok := clients[i].(map[string]any)
		if !ok {
			continue
		}
		if is2022 {
			if _, hasKey := cm["method"]; hasKey {
				delete(cm, "method")
				clients[i] = cm
				changed = true
			}
			continue
		}
		if method == "" {
			continue
		}
		existing, _ := cm["method"].(string)
		if existing == method {
			continue
		}
		cm["method"] = method
		clients[i] = cm
		changed = true
	}
	if !changed {
		return settings, false
	}
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

// GenerateFakeTLSSecret builds an MTProto FakeTLS secret for the given domain:
// the "ee" FakeTLS marker, 16 random bytes, then the domain encoded as hex.
// MTProto is multi-client, so this value belongs to one client: mtg's [secrets]
// config and that client's tg:// link both read it per client.
func GenerateFakeTLSSecret(domain string) string {
	return "ee" + mtprotoRandomMiddle() + hex.EncodeToString([]byte(domain))
}

func mtprotoRandomMiddle() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Errorf("mtproto: crypto/rand read failed: %w", err))
	}
	return hex.EncodeToString(buf)
}

// mtprotoSecretMiddle returns the 16-byte random middle of an existing secret
// when it is well-formed, otherwise a freshly generated one. Reusing the middle
// keeps the secret stable when only the FakeTLS domain changes.
func mtprotoSecretMiddle(secret string) string {
	s := secret
	if strings.HasPrefix(s, "ee") || strings.HasPrefix(s, "dd") {
		s = s[2:]
	}
	if len(s) >= 32 {
		mid := s[:32]
		if _, err := hex.DecodeString(mid); err == nil {
			return mid
		}
	}
	return mtprotoRandomMiddle()
}

// ValidMtprotoAdTag reports whether a Telegram advertising tag from
// @MTProxybot is well-formed: exactly 16 bytes as 32 hex characters. mtg
// refuses to start (or rejects a live update) on a malformed tag, so every
// write path validates before the tag can reach a generated config.
func ValidMtprotoAdTag(tag string) bool {
	if len(tag) != 32 {
		return false
	}
	_, err := hex.DecodeString(tag)
	return err == nil
}

// ValidMtprotoSecret mirrors mtg's secret parser: hex, else unpadded URL-safe
// base64, of the 0xee FakeTLS marker, a 16-byte key and a non-empty host name.
func ValidMtprotoSecret(secret string) bool {
	decoded, err := hex.DecodeString(secret)
	if err != nil {
		decoded, err = base64.RawURLEncoding.DecodeString(secret)
	}
	return err == nil && len(decoded) > 17 && decoded[0] == 0xee
}

// StripMtprotoInboundSecret removes the vestigial inbound-level `secret` from an
// mtproto inbound's settings JSON. MTProto is multi-client: every secret lives on
// a client, and mtg's [secrets] config plus every share link read only the
// per-client secrets. A lingering inbound-level secret is dead data — it once
// leaked into stale links that mtg rejected as "incorrect client random". Returns
// the rewritten settings and true when a `secret` key was removed.
func StripMtprotoInboundSecret(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	if _, ok := parsed["secret"]; !ok {
		return settings, false
	}
	delete(parsed, "secret")
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

// StripMtprotoInboundAdTag drops the dead inbound-level `adTag` — tags live on clients.
func StripMtprotoInboundAdTag(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	if _, ok := parsed["adTag"]; !ok {
		return settings, false
	}
	delete(parsed, "adTag")
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

// mtprotoSecretDomain extracts the FakeTLS domain embedded in the tail of a
// secret, returning an empty string when the secret is malformed. Each mtproto
// client carries its own domain inside its secret, so healing preserves it
// instead of forcing every client onto the inbound-level default.
func mtprotoSecretDomain(secret string) string {
	s := secret
	if strings.HasPrefix(s, "ee") || strings.HasPrefix(s, "dd") {
		s = s[2:]
	}
	if len(s) <= 32 {
		return ""
	}
	decoded, err := hex.DecodeString(s[32:])
	if err != nil || len(decoded) == 0 {
		return ""
	}
	return string(decoded)
}

// HealMtprotoClientSecrets normalises every client's FakeTLS secret in an
// mtproto inbound's settings JSON: each secret is rebuilt so it stays a valid
// FakeTLS value, keeping the client's own embedded domain when present and
// falling back to the inbound-level fakeTlsDomain otherwise. Returns the
// rewritten settings and true when anything changed.
func HealMtprotoClientSecrets(settings string) (string, bool) {
	if settings == "" {
		return settings, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return settings, false
	}
	clients, ok := parsed["clients"].([]any)
	if !ok || len(clients) == 0 {
		return settings, false
	}
	defaultDomain, _ := parsed["fakeTlsDomain"].(string)
	defaultDomain = strings.TrimSpace(defaultDomain)
	changed := false
	for _, raw := range clients {
		client, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		secret, _ := client["secret"].(string)
		domain := mtprotoSecretDomain(secret)
		if domain == "" {
			domain = defaultDomain
		}
		if domain == "" {
			continue
		}
		expected := "ee" + mtprotoSecretMiddle(secret) + hex.EncodeToString([]byte(domain))
		if secret != expected {
			client["secret"] = expected
			changed = true
		}
	}
	if !changed {
		return settings, false
	}
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

// Setting stores key-value configuration settings for the 3x-ui panel.
type Setting struct {
	Id    int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Key   string `json:"key" form:"key" gorm:"index:idx_settings_key"`
	Value string `json:"value" form:"value"`
}

// Node represents a remote 3x-ui panel registered with the central panel.
// The central panel polls each node's existing /panel/api/server/status
// endpoint over HTTP using the per-node ApiToken to populate the runtime
// status fields below.
type Node struct {
	Id                  int      `json:"id" form:"id" gorm:"primaryKey;autoIncrement" example:"1"`
	Name                string   `json:"name" form:"name" gorm:"uniqueIndex" validate:"required" example:"de-fra-1"`
	Remark              string   `json:"remark" form:"remark"`
	Scheme              string   `json:"scheme" form:"scheme" validate:"omitempty,oneof=http https" example:"https"`
	Address             string   `json:"address" form:"address" validate:"required" example:"node1.example.com"`
	Port                int      `json:"port" form:"port" validate:"gte=1,lte=65535" example:"2053"`
	BasePath            string   `json:"basePath" form:"basePath" example:"/"`
	ApiToken            string   `json:"-" form:"-" gorm:"column:api_token" validate:"required_unless=TlsVerifyMode mtls" example:"abcdef0123456789"`
	Enable              bool     `json:"enable" form:"enable" gorm:"default:true" example:"true"`
	AllowPrivateAddress bool     `json:"allowPrivateAddress" form:"allowPrivateAddress" gorm:"default:false"`
	TlsVerifyMode       string   `json:"tlsVerifyMode" form:"tlsVerifyMode" gorm:"column:tls_verify_mode;default:verify" validate:"omitempty,oneof=verify skip pin mtls"`
	PinnedCertSha256    string   `json:"pinnedCertSha256" form:"pinnedCertSha256" gorm:"column:pinned_cert_sha256"`
	InboundSyncMode     string   `json:"inboundSyncMode" form:"inboundSyncMode" gorm:"column:inbound_sync_mode;default:all" validate:"omitempty,oneof=all selected"`
	InboundTags         []string `json:"inboundTags" form:"inboundTags" gorm:"serializer:json;column:inbound_tags"`
	OutboundTag         string   `json:"outboundTag" form:"outboundTag" gorm:"column:outbound_tag"`

	// Guid is the remote panel's stable self-identifier (its panelGuid),
	// learned from each heartbeat. It is the globally stable node identity used
	// to attribute online clients/inbounds to the physical node across a chain
	// of nodes (#4983); panel-local autoincrement ids don't survive a hop.
	// Observed-state only — never user-edited.
	Guid string `json:"guid" gorm:"column:guid;index"`

	// Heartbeat-updated fields. LastHeartbeat is the last probe the node answered.
	Status        string `json:"status" gorm:"default:unknown" example:"online"` // online|offline|unknown
	LastHeartbeat int64  `json:"lastHeartbeat" example:"1700000000"`             // unix seconds, 0 = never
	// LastProbeAt is the last probe, answered or not; a build that does not know it leaves it behind LastHeartbeat.
	LastProbeAt  int64   `json:"-" gorm:"column:last_probe_at;not null;default:0"`
	LatencyMs    int     `json:"latencyMs" example:"42"`
	XrayVersion  string  `json:"xrayVersion" example:"25.10.31"`
	PanelVersion string  `json:"panelVersion" gorm:"column:panel_version" example:"v3.x.x"`
	CpuPct       float64 `json:"cpuPct" example:"23.5"`
	MemPct       float64 `json:"memPct" example:"45.1"`
	UptimeSecs   uint64  `json:"uptimeSecs" example:"86400"`
	// Nil on legacy rows and responses: zero remains a valid measured value.
	UnavailableMetrics []string       `json:"unavailableMetrics,omitempty" gorm:"serializer:json;column:unavailable_metrics"`
	Telemetry          *NodeTelemetry `json:"telemetry,omitempty" gorm:"serializer:json;type:text"`
	NetUp              uint64         `json:"netUp" gorm:"column:net_up" example:"1048576"`
	NetDown            uint64         `json:"netDown" gorm:"column:net_down" example:"2097152"`
	LastError          string         `json:"lastError"`

	// XrayState and XrayError are captured from the remote node's /panel/api/server/status
	// during heartbeats. They let the central panel distinguish "panel API reachable"
	// (status=online) from "Xray core itself has failed on the node" for monitoring.
	XrayState string `json:"xrayState" gorm:"column:xray_state"`
	XrayError string `json:"xrayError" gorm:"column:xray_error"`

	ConfigDirty   bool  `json:"configDirty" gorm:"default:false"`
	ConfigDirtyAt int64 `json:"configDirtyAt"`

	// SharedRouting is the operator's choice; RoutingHash is what the node last
	// confirmed it holds, and RoutingError why the last delivery was refused.
	SharedRouting bool   `json:"sharedRouting" gorm:"column:shared_routing;default:false"`
	RoutingHash   string `json:"routingHash" gorm:"column:routing_hash"`
	RoutingError  string `json:"routingError" gorm:"column:routing_error"`

	// InboundsAdoptedAt is the clean sync that imported the node's inbounds; a
	// save that grows the selection zeroes it so reconcile waits before sweeping.
	InboundsAdoptedAt int64 `json:"-" gorm:"column:inbounds_adopted_at;default:0"`

	// ConfigSequence and ConfigRun are the node's last seen ConfigMark.
	ConfigSequence int64  `json:"-" gorm:"column:config_sequence;not null;default:0"`
	ConfigRun      string `json:"-" gorm:"column:config_run;not null;default:''"`

	DownNotified bool `json:"-" gorm:"column:down_notified;default:false"`

	InboundCount int `json:"inboundCount" gorm:"-" example:"5"`
	ClientCount  int `json:"clientCount" gorm:"-" example:"27"`
	OnlineCount  int `json:"onlineCount" gorm:"-" example:"3"`
	// OnlineTotalCount also counts clients on inbounds this panel does not sync.
	OnlineTotalCount  int                         `json:"onlineTotalCount" gorm:"-" example:"7"`
	OnlineObservation *xray.NodeOnlineObservation `json:"-" gorm:"-"`
	ActiveCount       int                         `json:"activeCount" gorm:"-" example:"23"`
	DisabledCount     int                         `json:"disabledCount" gorm:"-" example:"3"`
	DepletedCount     int                         `json:"depletedCount" gorm:"-" example:"1"`

	// ParentGuid + Transitive are set only when a node is surfaced as part of a
	// node tree (#4983): direct nodes carry the master panel's own GUID, a
	// transitive sub-node carries its parent node's GUID. Transitive nodes are
	// read-only projections (Id == 0, not persisted) — never edited or deployed.
	ParentGuid string `json:"parentGuid,omitempty" gorm:"-"`
	Transitive bool   `json:"transitive,omitempty" gorm:"-"`
	// Key tells the nodes of a tree apart, as copies of a server share its GUID. It is what an inbound of
	// the node names as its origin.
	Key       string `json:"key,omitempty" gorm:"-"`
	ParentKey string `json:"parentKey,omitempty" gorm:"-"`

	CreatedAt int64 `json:"createdAt" gorm:"autoCreateTime:milli" example:"1700000000"`
	UpdatedAt int64 `json:"updatedAt" gorm:"autoUpdateTime:milli" example:"1700000000"`
}

// NodeSummary is the read-only identity of a node as published one hop up: the
// view a panel exposes about the nodes it directly manages, so a master can
// surface transitive sub-nodes in a chained topology (#4983). Counts are
// computed by the consuming master from its own per-GUID data, never trusted
// from the child, so this carries identity/health only.
type NodeSummary struct {
	Guid          string `json:"guid"`
	ParentGuid    string `json:"parentGuid"`
	Name          string `json:"name"`
	Address       string `json:"address"`
	Scheme        string `json:"scheme"`
	Port          int    `json:"port"`
	Status        string `json:"status"`
	LastHeartbeat int64  `json:"lastHeartbeat"`
	LatencyMs     int    `json:"latencyMs"`
	PanelVersion  string `json:"panelVersion"`
	XrayVersion   string `json:"xrayVersion"`
	// XrayState/XrayError forwarded so masters can surface xray failure on transitive sub-nodes too.
	XrayState string         `json:"xrayState"`
	XrayError string         `json:"xrayError,omitempty"`
	Enabled   *bool          `json:"enabled,omitempty"`
	BasePath  string         `json:"basePath,omitempty"`
	Telemetry *NodeTelemetry `json:"telemetry,omitempty"`
	// Key is what its inbounds name as their origin where that is not its GUID, which another server has too.
	Key string `json:"key,omitempty"`
	// Instance is the process that answers as this node now, empty while that is not known.
	Instance string `json:"instance,omitempty"`
	// Below lists the enabled servers under this node, however many levels down.
	Below []ServerRef `json:"below,omitempty"`
}

// ServerRef names a server in a chain of nodes. A server installed from a copy of another has the same
// GUID, so two are the same one only when their processes do not say otherwise.
type ServerRef struct {
	Guid     string `json:"guid"`
	Instance string `json:"instance,omitempty"`
}

func (r ServerRef) Same(other ServerRef) bool {
	return r.Guid == other.Guid && (r.Instance == "" || other.Instance == "" || r.Instance == other.Instance)
}

type ClientReverse struct {
	Tag string `json:"tag"`
}

// Client represents a client configuration for Xray inbounds with traffic limits and settings.
type Client struct {
	// KnownSwitch is transport only: the switch by the admin of the node the client is sent to that is known here.
	KnownSwitch      int64             `json:"-"`
	ID               string            `json:"id,omitempty"`       // Unique client identifier
	Security         string            `json:"security"`           // Security method (e.g., "auto", "aes-128-gcm")
	Password         string            `json:"password,omitempty"` // Client password
	Flow             string            `json:"flow,omitempty"`     // Flow control (XTLS)
	Reverse          *ClientReverse    `json:"reverse,omitempty"`  // VLESS simple reverse proxy settings
	Auth             string            `json:"auth,omitempty"`     // Auth password (Hysteria)
	WireguardDevices []WireguardDevice `json:"wireguardDevices,omitempty"`
	WgDeviceLimit    int               `json:"wgDeviceLimit,omitempty"`
	PrivateKey       string            `json:"privateKey,omitempty"`
	PublicKey        string            `json:"publicKey,omitempty"`
	AllowedIPs       []string          `json:"allowedIPs,omitempty"`
	// ClientHostRuleIds binds the client to these host rules, one link each; nil preserves, empty
	// clears, and bindings with no usable host leave that inbound out of the subscription.
	ClientHostRuleIds []int `json:"clientHostRuleIds,omitempty" example:"[1,2]"`
	// AllowedIPsByInbound optionally overrides AllowedIPs on a per-inbound
	// basis, keyed by inbound id. Lets one identity attached to both
	// WireGuard and AmneziaWG carry two genuinely different addresses in a
	// single Create/Update call instead of the shared AllowedIPs field
	// being broadcast to every attached tunnel inbound. Absent/unset for a
	// given inbound id falls back to the shared AllowedIPs exactly as
	// before -- fully backward compatible for callers that never set this.
	AllowedIPsByInbound map[int][]string `json:"allowedIPsByInbound,omitempty"`
	PreSharedKey        string           `json:"preSharedKey,omitempty"`
	KeepAlive           *KeepAliveValue  `json:"keepAlive,omitempty"`      // Numeric values or AmneziaWG ranges; 0 disables, omission preserves.
	ForwardedPorts      *string          `json:"forwardedPorts,omitempty"` // AmneziaWG port-forwarding spec, e.g. "80,443,8000-8100"; "" withdraws the forwards, omit to keep them
	Secret              string           `json:"secret,omitempty" example:"ee1234567890abcdef1234567890abcd7777772e636c6f7564666c6172652e636f6d"`
	AdTag               string           `json:"adTag,omitempty" example:"0123456789abcdef0123456789abcdef"`
	Email               string           `json:"email"`                            // Client email identifier
	LimitIP             int              `json:"limitIp"`                          // IP limit for this client
	TotalGB             int64            `json:"totalGB" form:"totalGB"`           // Total traffic limit in GB
	ExpiryTime          int64            `json:"expiryTime" form:"expiryTime"`     // Expiration timestamp
	Enable              bool             `json:"enable" form:"enable"`             // Whether the client is enabled
	TgID                int64            `json:"tgId" form:"tgId"`                 // Telegram user ID for notifications
	SubID               string           `json:"subId" form:"subId"`               // Subscription identifier
	Group               string           `json:"group,omitempty" form:"group"`     // Logical grouping label
	Comment             string           `json:"comment" form:"comment"`           // Client comment
	Reset               int              `json:"reset" form:"reset"`               // Reset period in days
	ResetDay            int              `json:"resetDay" form:"resetDay"`         // Calendar renewal day 1-31, 0 disables monthly renewal
	ResetWeekday        int              `json:"resetWeekday" form:"resetWeekday"` // Calendar weekday 1-7 (Mon-Sun), 0 disables weekly renewal
	ResetMax            int              `json:"resetMax" form:"resetMax"`         // Max auto-renew count, 0 = unlimited
	// Per-client traffic reset cycle, independent of the inbound's own (#5497).
	TrafficReset    string `json:"trafficReset,omitempty" form:"trafficReset" validate:"omitempty,oneof=never hourly daily weekly monthly"`
	TrafficResetDay int    `json:"trafficResetDay,omitempty" form:"trafficResetDay" validate:"omitempty,gte=1,lte=31"`
	CreatedAt       int64  `json:"created_at,omitempty"` // Creation timestamp
	UpdatedAt       int64  `json:"updated_at,omitempty"` // Last update timestamp
}

type ClientRecord struct {
	SnapshotRevision  string            `json:"-" gorm:"->;not null;default:''"`
	Id                int               `json:"id" gorm:"primaryKey;autoIncrement"`
	Email             string            `json:"email" gorm:"uniqueIndex;not null"`
	SubID             string            `json:"subId" gorm:"index;column:sub_id"`
	UUID              string            `json:"uuid" gorm:"column:uuid"`
	Password          string            `json:"password"`
	Auth              string            `json:"auth"`
	Flow              string            `json:"flow"`
	Security          string            `json:"security"`
	Reverse           string            `json:"reverse" gorm:"column:reverse"`
	ClientHostRuleIds []int             `json:"clientHostRuleIds,omitempty" gorm:"serializer:json;column:client_host_rule_ids" example:"[1,2]"`
	WireguardDevices  []WireguardDevice `json:"wireguardDevices" gorm:"serializer:json;column:wg_devices"`
	WgDeviceLimit     int               `json:"wgDeviceLimit" gorm:"column:wg_device_limit;default:0"`
	PrivateKey        string            `json:"privateKey" gorm:"column:wg_private_key"`
	PublicKey         string            `json:"publicKey" gorm:"column:wg_public_key"`
	AllowedIPs        string            `json:"allowedIPs" gorm:"column:wg_allowed_ips"`
	PreSharedKey      string            `json:"preSharedKey" gorm:"column:wg_pre_shared_key"`
	KeepAlive         KeepAliveValue    `json:"keepAlive" gorm:"-"` // Numeric values or AmneziaWG ranges.
	KeepAliveLegacy   int               `json:"-" gorm:"column:wg_keep_alive;default:0"`
	KeepAliveRange    KeepAliveValue    `json:"-" gorm:"column:wg_keep_alive_range;type:text;default:''"`
	ForwardedPorts    string            `json:"forwardedPorts" gorm:"column:wg_forwarded_ports"`
	Secret            string            `json:"secret" gorm:"column:secret"`
	AdTag             string            `json:"adTag" gorm:"column:ad_tag;default:''"`
	LimitIP           int               `json:"limitIp" gorm:"column:limit_ip"`
	LimitHwid         int               `json:"limitHwid" gorm:"column:limit_hwid;default:0"`
	TotalGB           int64             `json:"totalGB" gorm:"column:total_gb"`
	ExpiryTime        int64             `json:"expiryTime" gorm:"column:expiry_time"`
	Enable            bool              `json:"enable" gorm:"default:true"`
	TgID              int64             `json:"tgId" gorm:"column:tg_id;index:idx_clients_tg_id"`
	Group             string            `json:"group" gorm:"column:group_name;default:'';index:idx_client_record_group"`
	Comment           string            `json:"comment"`
	Reset             int               `json:"reset" gorm:"default:0"`
	ResetDay          int               `json:"resetDay" gorm:"column:reset_day;default:0"`
	ResetWeekday      int               `json:"resetWeekday" gorm:"column:reset_weekday;default:0"`
	ResetMax          int               `json:"resetMax" gorm:"column:reset_max;default:0"`
	TrafficReset      string            `json:"trafficReset" gorm:"column:traffic_reset;default:never;index:idx_clients_traffic_reset"`
	TrafficResetDay   int               `json:"trafficResetDay" gorm:"column:traffic_reset_day;default:1"`
	CreatedAt         int64             `json:"createdAt" gorm:"autoCreateTime:milli"`
	UpdatedAt         int64             `json:"updatedAt" gorm:"autoUpdateTime:milli"`
	// Owned solely by the node-snapshot sweep, which soft-orphans instead of
	// deleting; orphans from any other cause stay at zero and are never reaped.
	SyncOrphanedAt int64 `json:"-" gorm:"column:sync_orphaned_at;default:0"`
	// The node whose merge orphaned the record: only that node may take it back.
	SyncOrphanedBy int `json:"-" gorm:"column:sync_orphaned_by;default:0"`
	// Receiver-side upstream ownership provenance for conditional replica retirement.
	// Empty on all historical pre-upgrade rows and never backfilled by assumption.
	ReplicaOwnerGuid  string `json:"-" gorm:"column:replica_owner_guid;not null;default:'';index:idx_clients_replica_owner"`
	ReplicaProvenance string `json:"-" gorm:"column:replica_provenance;not null;default:''"`
}

func (ClientRecord) TableName() string { return "clients" }

func (r *ClientRecord) BeforeSave(*gorm.DB) error {
	legacy, ranged, err := splitKeepAliveStorage(r.KeepAlive)
	if err != nil {
		return err
	}
	r.KeepAliveLegacy = legacy
	r.KeepAliveRange = ranged
	return nil
}

func (r *ClientRecord) AfterFind(*gorm.DB) error {
	if r.KeepAliveLegacy != 0 {
		r.KeepAlive = KeepAliveValue(strconv.Itoa(r.KeepAliveLegacy))
	} else if r.KeepAliveRange != "" {
		r.KeepAlive = r.KeepAliveRange
	} else {
		r.KeepAlive = ""
	}
	return nil
}

func splitKeepAliveStorage(value KeepAliveValue) (int, KeepAliveValue, error) {
	if value == "" {
		return 0, "", nil
	}
	if n, err := strconv.Atoi(string(value)); err == nil && strconv.Itoa(n) == string(value) {
		if n == 0 {
			return 0, "0", nil
		}
		return n, "", nil
	}
	if err := value.Validate(true); err != nil || !strings.Contains(string(value), "-") {
		return 0, "", fmt.Errorf("invalid stored keepAlive %q", value)
	}
	return 0, value, nil
}

func KeepAliveStorage(value KeepAliveValue) (int, KeepAliveValue, error) {
	return splitKeepAliveStorage(value)
}

type ClientGroup struct {
	Id        int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Name      string `json:"name" gorm:"uniqueIndex;not null"`
	ResetUp   int64  `json:"resetUp" gorm:"column:reset_up;default:0"`
	ResetDown int64  `json:"resetDown" gorm:"column:reset_down;default:0"`
	CreatedAt int64  `json:"createdAt" gorm:"autoCreateTime:milli"`
	UpdatedAt int64  `json:"updatedAt" gorm:"autoUpdateTime:milli"`
}

func (ClientGroup) TableName() string { return "client_groups" }

// HostGroupClientGroup binds a host group (hosts.group_id) to a client group.
// Rows added later to the host group inherit the binding; no FK cascade.
type HostGroupClientGroup struct {
	HostGroupId   string `json:"hostGroupId" gorm:"column:host_group_id;primaryKey"`
	ClientGroupId int    `json:"clientGroupId" gorm:"column:client_group_id;primaryKey;index"`
}

func (HostGroupClientGroup) TableName() string { return "host_group_client_groups" }

// ReverseJSON returns the reverse column encoded as raw JSON (or null).
func (r ClientRecord) ReverseJSON() json.RawMessage {
	return jsonStringFieldToRaw(r.Reverse)
}

// MarshalJSON emits the reverse column as a nested JSON object rather than an
// escaped JSON-text string, matching the same convention Inbound uses for its
// JSON-text columns. Empty storage renders as null.
func (r ClientRecord) MarshalJSON() ([]byte, error) {
	type alias ClientRecord
	return json.Marshal(struct {
		alias
		Reverse json.RawMessage `json:"reverse"`
	}{
		alias:   alias(r),
		Reverse: jsonStringFieldToRaw(r.Reverse),
	})
}

// UnmarshalJSON accepts reverse as either a JSON object (modern shape) or a
// JSON-encoded string (legacy shape).
func (r *ClientRecord) UnmarshalJSON(data []byte) error {
	type alias ClientRecord
	aux := struct {
		*alias
		Reverse json.RawMessage `json:"reverse"`
	}{
		alias: (*alias)(r),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	r.Reverse = jsonStringFieldFromRaw(aux.Reverse)
	return nil
}

type ClientInbound struct {
	ClientId     int    `json:"clientId" gorm:"primaryKey;column:client_id;index"`
	InboundId    int    `json:"inboundId" gorm:"primaryKey;column:inbound_id;index"`
	FlowOverride string `json:"flowOverride" gorm:"column:flow_override"`
	// Password is the one this inbound serves the client with: a Shadowsocks 2022 key fits one cipher
	// only. The client's record keeps the one that new inbounds are offered.
	Password  string `json:"-" gorm:"not null;default:''"`
	CreatedAt int64  `json:"createdAt" gorm:"autoCreateTime:milli"`
	// Incarnation identifies a local membership across ordinary edits.
	Incarnation string `json:"-" gorm:"->;not null;default:''"`
}

func (ClientInbound) TableName() string { return "client_inbounds" }

type ClientHwid struct {
	Id          int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SubID       string `json:"subId" gorm:"column:sub_id;not null;uniqueIndex:idx_client_hwids_sub_hash,priority:1"`
	HwidHash    string `json:"-" gorm:"column:hwid_hash;size:64;not null;uniqueIndex:idx_client_hwids_sub_hash,priority:2"`
	Blocked     bool   `json:"blocked" gorm:"not null;default:false"`
	FirstSeen   int64  `json:"firstSeen" gorm:"column:first_seen;not null"`
	LastSeen    int64  `json:"lastSeen" gorm:"column:last_seen;not null"`
	UserAgent   string `json:"userAgent" gorm:"column:user_agent"`
	DeviceOS    string `json:"deviceOs" gorm:"column:device_os"`
	OsVersion   string `json:"osVersion" gorm:"column:os_version"`
	DeviceModel string `json:"deviceModel" gorm:"column:device_model"`
}

func (ClientHwid) TableName() string { return "client_hwids" }

// ClientExternalLink is a per-client entry surfaced in the client's
// subscription. Two kinds:
//   - "link": a single third-party share link (vless://, vmess://, trojan://,
//     ss://, hysteria2://, wireguard://). Emitted verbatim in raw subs; parsed
//     into an outbound/proxy for JSON and Clash.
//   - "subscription": a remote subscription URL. The panel fetches it (cached),
//     decodes its links, and merges them into the client's subscription.
type ClientExternalLink struct {
	Id             int    `json:"id" gorm:"primaryKey;autoIncrement"`
	ClientId       int    `json:"clientId" gorm:"index;column:client_id"`
	Kind           string `json:"kind" gorm:"column:kind"`
	Value          string `json:"value" gorm:"column:value"`
	Remark         string `json:"remark" gorm:"column:remark"`
	Enable         *bool  `json:"enable" gorm:"column:enable;default:true"`
	ExpiryTime     int64  `json:"expiryTime" gorm:"column:expiry_time;default:0"`
	NamePrefix     string `json:"namePrefix" gorm:"column:name_prefix"`
	LastFetchAt    int64  `json:"lastFetchAt" gorm:"column:last_fetch_at;default:0"`
	LastFetchError string `json:"lastFetchError" gorm:"column:last_fetch_error"`
	SortIndex      int    `json:"sortIndex" gorm:"column:sort_index"`
	CreatedAt      int64  `json:"createdAt" gorm:"autoCreateTime:milli"`
}

func (ClientExternalLink) TableName() string { return "client_external_links" }

// External link kinds.
const (
	ExternalLinkKindLink         = "link"
	ExternalLinkKindSubscription = "subscription"
)

type InboundFallback struct {
	Id        int    `json:"id" gorm:"primaryKey;autoIncrement"`
	MasterId  int    `json:"masterId" gorm:"index;not null;column:master_id"`
	ChildId   int    `json:"childId" gorm:"index;not null;column:child_id"`
	Name      string `json:"name"`
	Alpn      string `json:"alpn"`
	Path      string `json:"path"`
	Dest      string `json:"dest"`
	Xver      int    `json:"xver"`
	SortOrder int    `json:"sortOrder" gorm:"default:0;column:sort_order"`
}

func (InboundFallback) TableName() string { return "inbound_fallbacks" }

// SettingsWithoutFallbacks is settings for an inbound whose fallbacks are rows of their own: those are added
// to what the core and a node get, and a copy in the settings would outlive them.
func SettingsWithoutFallbacks(settings string) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(settings), &fields) != nil {
		return settings
	}
	if _, listed := fields["fallbacks"]; !listed {
		return settings
	}
	delete(fields, "fallbacks")
	rest, err := json.Marshal(fields)
	if err != nil {
		return settings
	}
	return string(rest)
}

type Host struct {
	Id                int      `json:"id" form:"id" gorm:"primaryKey;autoIncrement" example:"1"`
	GroupId           string   `json:"groupId" form:"groupId" gorm:"column:group_id;index"`
	InboundId         int      `json:"inboundId" form:"inboundId" gorm:"index;not null;column:inbound_id" validate:"required" example:"1"`
	SortOrder         int      `json:"sortOrder" form:"sortOrder" gorm:"default:0;column:sort_order"`
	Remark            string   `json:"remark" form:"remark" validate:"required,max=256" example:"cdn-front"`
	ServerDescription string   `json:"serverDescription" form:"serverDescription" gorm:"column:server_description" validate:"omitempty,max=64"`
	IsDisabled        bool     `json:"isDisabled" form:"isDisabled" gorm:"default:false;column:is_disabled"`
	IsHidden          bool     `json:"isHidden" form:"isHidden" gorm:"default:false;column:is_hidden"`
	Tags              []string `json:"tags" form:"tags" gorm:"serializer:json"`

	Address string `json:"address" form:"address" example:"cdn.example.com"`
	Port    int    `json:"port" form:"port" gorm:"default:0" validate:"gte=0,lte=65535" example:"8443"`

	Security               string   `json:"security" form:"security" gorm:"default:same" validate:"omitempty,oneof=same tls none reality" example:"same"`
	Sni                    string   `json:"sni" form:"sni"`
	Snis                   []string `json:"snis,omitempty" form:"snis" gorm:"serializer:json;column:snis"`
	SniSharedRandom        bool     `json:"sniSharedRandom" form:"sniSharedRandom" gorm:"column:sni_shared_random"`
	HostHeader             string   `json:"hostHeader" form:"hostHeader" gorm:"column:host_header"`
	Path                   string   `json:"path" form:"path"`
	Alpn                   []string `json:"alpn" form:"alpn" gorm:"serializer:json"`
	Fingerprint            string   `json:"fingerprint" form:"fingerprint"`
	CipherSuites           string   `json:"cipherSuites" form:"cipherSuites" gorm:"column:cipher_suites"`
	OverrideSniFromAddress bool     `json:"overrideSniFromAddress" form:"overrideSniFromAddress" gorm:"column:override_sni_from_address"`
	KeepSniBlank           bool     `json:"keepSniBlank" form:"keepSniBlank" gorm:"column:keep_sni_blank"`
	PinnedPeerCertSha256   []string `json:"pinnedPeerCertSha256" form:"pinnedPeerCertSha256" gorm:"serializer:json;column:pinned_peer_cert_sha256"`
	VerifyPeerCertByName   string   `json:"verifyPeerCertByName" form:"verifyPeerCertByName" gorm:"column:verify_peer_cert_by_name"`
	AllowInsecure          bool     `json:"allowInsecure" form:"allowInsecure" gorm:"column:allow_insecure"`
	EchConfigList          string   `json:"echConfigList" form:"echConfigList" gorm:"column:ech_config_list"`

	MuxParams     string `json:"muxParams" form:"muxParams" gorm:"type:text;column:mux_params"`
	SockoptParams string `json:"sockoptParams" form:"sockoptParams" gorm:"type:text;column:sockopt_params"`
	// FinalMask is a JSON object of xray finalmask masks (tcp/udp/quicParams),
	// merged into this host's JSON-subscription stream. Empty = no override.
	FinalMask string `json:"finalMask" form:"finalMask" gorm:"type:text;column:final_mask"`

	// Single VLESS route value (0-65535) baked into the subscription UUID's 3rd
	// group (bytes 6-7), which xray reads via net.PortFromBytes(id[6:8]). Empty = none.
	VlessRoute string `json:"vlessRoute" form:"vlessRoute" gorm:"column:vless_route" example:"443"`

	ExcludeFromSubTypes []string `json:"excludeFromSubTypes" form:"excludeFromSubTypes" gorm:"serializer:json;column:exclude_from_sub_types"`

	MihomoIpVersion string `json:"mihomoIpVersion" form:"mihomoIpVersion" gorm:"column:mihomo_ip_version" validate:"omitempty,oneof=dual ipv4 ipv6 ipv4-prefer ipv6-prefer"`
	MihomoX25519    bool   `json:"mihomoX25519" form:"mihomoX25519" gorm:"column:mihomo_x25519"`
	ShuffleHost     bool   `json:"shuffleHost" form:"shuffleHost" gorm:"column:shuffle_host"`
	RandomCount     int    `json:"randomCount" form:"randomCount" gorm:"default:1;column:random_count" example:"1"`

	NodeGuids []string `json:"nodeGuids,omitempty" form:"nodeGuids" gorm:"serializer:json;column:node_guids"`

	CreatedAt int64 `json:"createdAt" gorm:"autoCreateTime:milli"`
	UpdatedAt int64 `json:"updatedAt" gorm:"autoUpdateTime:milli"`
}

func (Host) TableName() string { return "hosts" }

// HostTombstone keeps the inbound a deleted host served, so a client still bound to that host
// fails closed on that inbound alone.
type HostTombstone struct {
	HostId    int `json:"hostId" gorm:"primaryKey;autoIncrement:false;column:host_id"`
	InboundId int `json:"inboundId" gorm:"not null;column:inbound_id"`
}

func (HostTombstone) TableName() string { return "host_tombstones" }

// KeepAliveSeconds returns a scalar value; ranges are emitted by native AWG config.
func (c Client) KeepAliveSeconds() int {
	if c.KeepAlive == nil {
		return 0
	}
	return c.KeepAlive.Seconds()
}

func (c Client) KeepAliveText() string {
	if c.KeepAlive == nil {
		return ""
	}
	return c.KeepAlive.String()
}

func KeepAlivePtr(v int) *KeepAliveValue {
	value := KeepAliveValue(fmt.Sprintf("%d", v))
	return &value
}

func keepAlivePtr(value KeepAliveValue) *KeepAliveValue {
	if value == "" {
		return nil
	}
	v := value
	return &v
}

func keepAliveValue(value *KeepAliveValue) KeepAliveValue {
	if value == nil {
		return ""
	}
	return *value
}

// ForwardedPortsSpec is the client's port-forwarding spec, "" when unset.
func (c Client) ForwardedPortsSpec() string {
	if c.ForwardedPorts == nil {
		return ""
	}
	return strings.TrimSpace(*c.ForwardedPorts)
}

// ForwardedPortsPtr wraps an explicit spec, "" included: distinct from a nil
// ForwardedPorts, which means the field was never sent.
func ForwardedPortsPtr(spec string) *string { return &spec }

// nonEmptyForwardedPorts keeps a stored "" nil: a record re-saved as a client must not
// read as a request to withdraw the forwards.
func nonEmptyForwardedPorts(spec string) *string {
	if spec == "" {
		return nil
	}
	return ForwardedPortsPtr(spec)
}

func (c *Client) ToRecord() *ClientRecord {
	rec := &ClientRecord{
		Email:             c.Email,
		SubID:             c.SubID,
		UUID:              c.ID,
		Password:          c.Password,
		Auth:              c.Auth,
		Flow:              c.Flow,
		Security:          c.Security,
		ClientHostRuleIds: CloneClientHostRuleIds(c.ClientHostRuleIds),
		LimitIP:           c.LimitIP,
		TotalGB:           c.TotalGB,
		ExpiryTime:        c.ExpiryTime,
		Enable:            c.Enable,
		TgID:              c.TgID,
		Group:             strings.TrimSpace(c.Group),
		Comment:           c.Comment,
		Reset:             c.Reset,
		ResetDay:          c.ResetDay,
		ResetWeekday:      c.ResetWeekday,
		ResetMax:          c.ResetMax,
		TrafficReset:      c.TrafficReset,
		TrafficResetDay:   c.TrafficResetDay,
		CreatedAt:         c.CreatedAt,
		UpdatedAt:         c.UpdatedAt,

		WireguardDevices: CloneWireguardDevices(c.WireguardDevices),
		WgDeviceLimit:    c.WgDeviceLimit,
		PrivateKey:       c.PrivateKey,
		PublicKey:        c.PublicKey,
		AllowedIPs:       strings.Join(c.AllowedIPs, ","),
		PreSharedKey:     c.PreSharedKey,
		KeepAlive:        keepAliveValue(c.KeepAlive),
		ForwardedPorts:   c.ForwardedPortsSpec(),
		Secret:           c.Secret,
		AdTag:            c.AdTag,
	}
	if c.Reverse != nil {
		if b, err := json.Marshal(c.Reverse); err == nil {
			rec.Reverse = string(b)
		}
	}
	return rec
}

func splitWireguardAllowedIPs(csv string) []string {
	if csv == "" {
		return nil
	}
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (r *ClientRecord) ToClient() *Client {
	c := &Client{
		ID:                r.UUID,
		Email:             r.Email,
		SubID:             r.SubID,
		Password:          r.Password,
		Auth:              r.Auth,
		Flow:              r.Flow,
		Security:          r.Security,
		ClientHostRuleIds: CloneClientHostRuleIds(r.ClientHostRuleIds),
		LimitIP:           r.LimitIP,
		TotalGB:           r.TotalGB,
		ExpiryTime:        r.ExpiryTime,
		Enable:            r.Enable,
		TgID:              r.TgID,
		Group:             r.Group,
		Comment:           r.Comment,
		Reset:             r.Reset,
		ResetDay:          r.ResetDay,
		ResetWeekday:      r.ResetWeekday,
		ResetMax:          r.ResetMax,
		TrafficReset:      r.TrafficReset,
		TrafficResetDay:   r.TrafficResetDay,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,

		WireguardDevices: CloneWireguardDevices(r.WireguardDevices),
		WgDeviceLimit:    r.WgDeviceLimit,
		PrivateKey:       r.PrivateKey,
		PublicKey:        r.PublicKey,
		AllowedIPs:       splitWireguardAllowedIPs(r.AllowedIPs),
		PreSharedKey:     r.PreSharedKey,
		KeepAlive:        keepAlivePtr(r.KeepAlive),
		ForwardedPorts:   nonEmptyForwardedPorts(r.ForwardedPorts),
		Secret:           r.Secret,
		AdTag:            r.AdTag,
	}
	if r.Reverse != "" {
		var rev ClientReverse
		if err := json.Unmarshal([]byte(r.Reverse), &rev); err == nil {
			c.Reverse = &rev
		}
	}
	return c
}

type ClientMergeConflict struct {
	Field string
	Old   any
	New   any
	Kept  any
}

// CloneClientHostRuleIds copies a host binding list, preserving the
// nil vs empty distinction so an explicit clear is not confused with unset.
func CloneClientHostRuleIds(in []int) []int {
	if in == nil {
		return nil
	}
	out := make([]int, len(in))
	copy(out, in)
	return out
}

// NormalizeClientHostRuleIds drops non-positive and repeated ids, keeping order; nil stays nil,
// since nil means "leave the stored binding alone" and empty clears it.
func NormalizeClientHostRuleIds(in []int) []int {
	if in == nil {
		return nil
	}
	out := make([]int, 0, len(in))
	seen := make(map[int]struct{}, len(in))
	for _, id := range in {
		if _, dup := seen[id]; id <= 0 || dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// equalClientHostRuleIds compares binding lists as sets of positive ids.
func equalClientHostRuleIds(a, b []int) bool {
	na, nb := NormalizeClientHostRuleIds(a), NormalizeClientHostRuleIds(b)
	if len(na) != len(nb) {
		return false
	}
	seen := make(map[int]int, len(na))
	for _, id := range na {
		seen[id]++
	}
	for _, id := range nb {
		seen[id]--
		if seen[id] < 0 {
			return false
		}
	}
	return true
}

// EncodeClientHostRuleIds marshals ids into the JSON text stored by raw
// column writes (Update/Updates), which bypass GORM's serializer.
func EncodeClientHostRuleIds(ids []int) string {
	b, err := json.Marshal(ids)
	if err != nil {
		return "null"
	}
	return string(b)
}

// EffectiveClientHostRuleIds returns the client's bound host rule ids, deduplicated, in order.
func EffectiveClientHostRuleIds(c Client) []int {
	return NormalizeClientHostRuleIds(c.ClientHostRuleIds)
}

type OutboundSubscription struct {
	Id                   int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Remark               string `json:"remark" form:"remark"`
	Url                  string `json:"url" form:"url"`
	Enabled              bool   `json:"enabled" form:"enabled" gorm:"default:true"`
	AllowPrivate         bool   `json:"allowPrivate" form:"allowPrivate" gorm:"default:false"`
	AllowInsecure        bool   `json:"allowInsecure" form:"allowInsecure" gorm:"default:false"`
	UserAgent            string `json:"userAgent" form:"userAgent"`
	TagPrefix            string `json:"tagPrefix" form:"tagPrefix"`
	UpdateInterval       int    `json:"updateInterval" form:"updateInterval" gorm:"default:600"` // seconds between refreshes
	Priority             int    `json:"priority" form:"priority" gorm:"default:0"`               // order among subscriptions in the merged outbounds (lower = earlier)
	Prepend              bool   `json:"prepend" form:"prepend" gorm:"default:false"`             // place this subscription's outbounds before the manual template outbounds
	LastUpdated          int64  `json:"lastUpdated" form:"lastUpdated"`
	LastError            string `json:"lastError" form:"lastError"`
	LastFetchedOutbounds string `json:"lastFetchedOutbounds" form:"lastFetchedOutbounds" gorm:"type:text"`
	LinkIdentities       string `json:"-" gorm:"type:text;column:link_identities"`
	CreatedAt            int64  `json:"createdAt" gorm:"autoCreateTime:milli"`
	UpdatedAt            int64  `json:"updatedAt" gorm:"autoUpdateTime:milli"`
	OutboundCount        int    `json:"outboundCount" gorm:"-"`
}

// HappProfileSubscription stores a remote array of complete Xray client
// configurations. Selected profiles are delivered unchanged to Happ clients and
// applied to the panel's own template as one namespaced set of entities.
type HappProfileSubscription struct {
	Id                 int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Remark             string `json:"remark"`
	Url                string `json:"url"`
	UserAgent          string `json:"userAgent"`
	XHwid              string `json:"xHwid" gorm:"column:x_hwid"`
	Enabled            bool   `json:"enabled" gorm:"default:true"`
	AllowPrivate       bool   `json:"allowPrivate" gorm:"default:false"`
	AllowInsecure      bool   `json:"allowInsecure" gorm:"default:false"`
	UpdateInterval     int    `json:"updateInterval" gorm:"default:3600"`
	SelectedProfileIDs string `json:"-" gorm:"type:text"`
	// WhitelistProfileIDs are served to selected clients but never applied to
	// this panel; their full configs live in HappWhitelistProfile.
	WhitelistProfileIDs string `json:"-" gorm:"type:text;column:whitelist_profile_ids"`
	LastFetchedProfiles string `json:"-" gorm:"type:text"`
	LastUpdated         int64  `json:"lastUpdated"`
	LastAttempt         int64  `json:"lastAttempt"`
	LastError           string `json:"lastError" gorm:"type:text"`
	// ApplyState records the panel entities this source owns, so a refresh can
	// update them in place and remove only what the provider itself dropped.
	ApplyState     string `json:"-" gorm:"type:text;column:apply_state"`
	LastApplied    int64  `json:"lastApplied" gorm:"column:last_applied"`
	LastApplyError string `json:"lastApplyError" gorm:"type:text;column:last_apply_error"`
	CreatedAt      int64  `json:"createdAt" gorm:"autoCreateTime:milli"`
	UpdatedAt      int64  `json:"updatedAt" gorm:"autoUpdateTime:milli"`
}

// HappWhitelistProfile is one provider profile stored for client-side use. It
// bypasses the panel: clients import its outbounds and balancers directly.
type HappWhitelistProfile struct {
	Id        int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceId  int    `json:"sourceId" gorm:"column:source_id;index;uniqueIndex:idx_happ_whitelist_source_profile,priority:1"`
	ProfileId string `json:"profileId" gorm:"column:profile_id;uniqueIndex:idx_happ_whitelist_source_profile,priority:2"`
	Remark    string `json:"remark"`
	RawJSON   string `json:"-" gorm:"column:raw_json;type:text"`
	Enabled   bool   `json:"enabled" gorm:"default:true"`
	CreatedAt int64  `json:"createdAt" gorm:"autoCreateTime:milli"`
	UpdatedAt int64  `json:"updatedAt" gorm:"autoUpdateTime:milli"`
}

func (HappWhitelistProfile) TableName() string { return "happ_whitelist_profiles" }

// ClientWhitelistProfile assigns one whitelist profile to one client record.
type ClientWhitelistProfile struct {
	Id                 int   `json:"id" gorm:"primaryKey;autoIncrement"`
	ClientId           int   `json:"clientId" gorm:"column:client_id;index;uniqueIndex:idx_client_whitelist,priority:1"`
	WhitelistProfileId int   `json:"whitelistProfileId" gorm:"column:whitelist_profile_id;index;uniqueIndex:idx_client_whitelist,priority:2"`
	CreatedAt          int64 `json:"createdAt" gorm:"autoCreateTime:milli"`
}

func (ClientWhitelistProfile) TableName() string { return "client_whitelist_profiles" }

// SubBalancer is one extra JSON-subscription config document whose members are
// the selected inbounds' proxy outbounds. SortOrder shares SubSortIndex semantics.
type SubBalancer struct {
	Id         int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement" example:"1"`
	Remark     string `json:"remark" form:"remark" validate:"required,max=256" example:"auto-fastest"`
	Strategy   string `json:"strategy" form:"strategy" validate:"omitempty,oneof=leastLoad leastPing random roundRobin" example:"random"`
	InboundIds []int  `json:"inboundIds" form:"inboundIds" gorm:"serializer:json;column:inbound_ids" example:"[1,3]"`
	// inboundId -> leastLoad weight; absent entries mean 1.0. Only meaningful
	// with Strategy "leastLoad" — xray ignores costs on every other strategy.
	MemberWeights map[int]float64 `json:"memberWeights,omitempty" form:"memberWeights" gorm:"serializer:json;column:member_weights"`
	// Per-balancer probe override for leastPing/leastLoad; nil uses the panel
	// subJsonObservatory setting, and an empty member keeps the panel value.
	Observatory *SubBalancerObservatory `json:"observatory,omitempty" form:"observatory" gorm:"serializer:json;column:observatory" validate:"omitempty" example:"{\"destination\":\"https://www.gstatic.com/generate_204\",\"interval\":\"2m\",\"sampling\":3}"`
	SortOrder   int                     `json:"sortOrder" form:"sortOrder" gorm:"column:sort_order" validate:"omitempty,gte=1" example:"1"`
	// No gorm default:true — a bool default makes an explicit false at insert
	// collapse back to the column default (zero value is skipped).
	Enabled   bool  `json:"enabled" form:"enabled" example:"true"`
	CreatedAt int64 `json:"createdAt" gorm:"autoCreateTime:milli" example:"1710000000000"`
	UpdatedAt int64 `json:"updatedAt" gorm:"autoUpdateTime:milli" example:"1710000000000"`
}

// SubBalancerObservatory overrides the burst observatory probe of one
// leastPing/leastLoad balancer: interval >= 60s, sampling 1-1000, http(s) URL.
type SubBalancerObservatory struct {
	Destination string `json:"destination,omitempty" form:"destination" validate:"omitempty" example:"https://www.gstatic.com/generate_204"`
	Interval    string `json:"interval,omitempty" form:"interval" validate:"omitempty" example:"2m"`
	Sampling    int    `json:"sampling,omitempty" form:"sampling" validate:"omitempty,gte=1,lte=1000" example:"3"`
}

func MergeClientRecord(existing *ClientRecord, incoming *ClientRecord) []ClientMergeConflict {
	var conflicts []ClientMergeConflict
	keep := func(field string, oldV, newV, kept any) {
		conflicts = append(conflicts, ClientMergeConflict{Field: field, Old: oldV, New: newV, Kept: kept})
	}
	const redacted = "<redacted>"
	keepSecret := func(field string) {
		conflicts = append(conflicts, ClientMergeConflict{Field: field, Old: redacted, New: redacted, Kept: redacted})
	}

	incomingNewer := incoming.UpdatedAt > existing.UpdatedAt ||
		(incoming.UpdatedAt == existing.UpdatedAt && incoming.CreatedAt > existing.CreatedAt)

	if existing.UUID != incoming.UUID && incoming.UUID != "" {
		if incomingNewer || existing.UUID == "" {
			existing.UUID = incoming.UUID
		}
		keepSecret("uuid")
	}
	if existing.Password != incoming.Password && incoming.Password != "" {
		if incomingNewer || existing.Password == "" {
			existing.Password = incoming.Password
			keepSecret("password")
		}
	}
	if existing.Auth != incoming.Auth && incoming.Auth != "" {
		if incomingNewer || existing.Auth == "" {
			existing.Auth = incoming.Auth
			keepSecret("auth")
		}
	}
	if existing.Flow != incoming.Flow && incoming.Flow != "" {
		if incomingNewer || existing.Flow == "" {
			keep("flow", existing.Flow, incoming.Flow, incoming.Flow)
			existing.Flow = incoming.Flow
		}
	}
	if existing.Security != incoming.Security && incoming.Security != "" {
		if incomingNewer || existing.Security == "" {
			keep("security", existing.Security, incoming.Security, incoming.Security)
			existing.Security = incoming.Security
		}
	}
	if existing.SubID != incoming.SubID && incoming.SubID != "" {
		if incomingNewer || existing.SubID == "" {
			existing.SubID = incoming.SubID
			keepSecret("subId")
		}
	}
	if existing.TotalGB != incoming.TotalGB {
		picked := existing.TotalGB
		if existing.TotalGB == 0 || (incoming.TotalGB != 0 && incoming.TotalGB > existing.TotalGB) {
			picked = incoming.TotalGB
		}
		if picked != existing.TotalGB {
			keep("totalGB", existing.TotalGB, incoming.TotalGB, picked)
			existing.TotalGB = picked
		}
	}
	if existing.ExpiryTime != incoming.ExpiryTime {
		picked := existing.ExpiryTime
		if existing.ExpiryTime == 0 || (incoming.ExpiryTime != 0 && incoming.ExpiryTime > existing.ExpiryTime) {
			picked = incoming.ExpiryTime
		}
		if picked != existing.ExpiryTime {
			keep("expiryTime", existing.ExpiryTime, incoming.ExpiryTime, picked)
			existing.ExpiryTime = picked
		}
	}
	if existing.LimitIP != incoming.LimitIP && incoming.LimitIP != 0 {
		picked := existing.LimitIP
		if existing.LimitIP == 0 || incoming.LimitIP > existing.LimitIP {
			picked = incoming.LimitIP
		}
		if picked != existing.LimitIP {
			keep("limitIp", existing.LimitIP, incoming.LimitIP, picked)
			existing.LimitIP = picked
		}
	}
	if existing.LimitHwid != incoming.LimitHwid && incoming.LimitHwid != 0 {
		picked := existing.LimitHwid
		if existing.LimitHwid == 0 || incoming.LimitHwid > existing.LimitHwid {
			picked = incoming.LimitHwid
		}
		if picked != existing.LimitHwid {
			keep("limitHwid", existing.LimitHwid, incoming.LimitHwid, picked)
			existing.LimitHwid = picked
		}
	}
	if existing.TgID != incoming.TgID && incoming.TgID != 0 {
		if incomingNewer || existing.TgID == 0 {
			keep("tgId", existing.TgID, incoming.TgID, incoming.TgID)
			existing.TgID = incoming.TgID
		}
	}
	if existing.ResetWeekday != 0 || incoming.ResetWeekday != 0 {
		// A mode switch must carry its zeroes, not fill them from another mode.
		// Empty snapshots still preserve the existing schedule during migration.
		incomingSet := incoming.Reset != 0 || incoming.ResetDay != 0 || incoming.ResetWeekday != 0
		existingSet := existing.Reset != 0 || existing.ResetDay != 0 || existing.ResetWeekday != 0
		if incomingSet && (incomingNewer || !existingSet) {
			for _, field := range []struct {
				name    string
				current *int
				value   int
			}{
				{"reset", &existing.Reset, incoming.Reset},
				{"resetDay", &existing.ResetDay, incoming.ResetDay},
				{"resetWeekday", &existing.ResetWeekday, incoming.ResetWeekday},
			} {
				if *field.current != field.value {
					keep(field.name, *field.current, field.value, field.value)
					*field.current = field.value
				}
			}
		}
	} else {
		if existing.Reset != incoming.Reset && incoming.Reset != 0 {
			if incomingNewer || existing.Reset == 0 {
				keep("reset", existing.Reset, incoming.Reset, incoming.Reset)
				existing.Reset = incoming.Reset
			}
		}
		if existing.ResetDay != incoming.ResetDay && incoming.ResetDay != 0 {
			if incomingNewer || existing.ResetDay == 0 {
				keep("resetDay", existing.ResetDay, incoming.ResetDay, incoming.ResetDay)
				existing.ResetDay = incoming.ResetDay
			}
		}
	}
	if existing.ResetMax != incoming.ResetMax && incoming.ResetMax != 0 {
		if incomingNewer || existing.ResetMax == 0 {
			keep("resetMax", existing.ResetMax, incoming.ResetMax, incoming.ResetMax)
			existing.ResetMax = incoming.ResetMax
		}
	}
	if existing.TrafficReset != incoming.TrafficReset && incoming.TrafficReset != "" {
		if incomingNewer || existing.TrafficReset == "" {
			keep("trafficReset", existing.TrafficReset, incoming.TrafficReset, incoming.TrafficReset)
			existing.TrafficReset = incoming.TrafficReset
		}
	}
	if existing.TrafficResetDay != incoming.TrafficResetDay && incoming.TrafficResetDay != 0 {
		if incomingNewer || existing.TrafficResetDay == 0 {
			keep("trafficResetDay", existing.TrafficResetDay, incoming.TrafficResetDay, incoming.TrafficResetDay)
			existing.TrafficResetDay = incoming.TrafficResetDay
		}
	}
	if existing.Reverse != incoming.Reverse && incoming.Reverse != "" {
		if incomingNewer || existing.Reverse == "" {
			keep("reverse", existing.Reverse, incoming.Reverse, incoming.Reverse)
			existing.Reverse = incoming.Reverse
		}
	}
	if incoming.WireguardDevices != nil && (incomingNewer || existing.WireguardDevices == nil) {
		existing.WireguardDevices = CloneWireguardDevices(incoming.WireguardDevices)
	}
	if incoming.WgDeviceLimit > 0 && (incomingNewer || existing.WgDeviceLimit == 0) {
		existing.WgDeviceLimit = incoming.WgDeviceLimit
	}
	if existing.PrivateKey != incoming.PrivateKey && incoming.PrivateKey != "" {
		if incomingNewer || existing.PrivateKey == "" {
			existing.PrivateKey = incoming.PrivateKey
			keepSecret("privateKey")
		}
	}
	if existing.PublicKey != incoming.PublicKey && incoming.PublicKey != "" {
		if incomingNewer || existing.PublicKey == "" {
			existing.PublicKey = incoming.PublicKey
			keepSecret("publicKey")
		}
	}
	if existing.PreSharedKey != incoming.PreSharedKey && incoming.PreSharedKey != "" {
		if incomingNewer || existing.PreSharedKey == "" {
			existing.PreSharedKey = incoming.PreSharedKey
			keepSecret("preSharedKey")
		}
	}
	if existing.Secret != incoming.Secret && incoming.Secret != "" {
		if incomingNewer || existing.Secret == "" {
			existing.Secret = incoming.Secret
			keepSecret("secret")
		}
	}
	if existing.AllowedIPs != incoming.AllowedIPs && incoming.AllowedIPs != "" {
		if incomingNewer || existing.AllowedIPs == "" {
			keep("allowedIPs", existing.AllowedIPs, incoming.AllowedIPs, incoming.AllowedIPs)
			existing.AllowedIPs = incoming.AllowedIPs
		}
	}
	if incoming.KeepAlive != "" && existing.KeepAlive != incoming.KeepAlive {
		if incomingNewer || existing.KeepAlive == "" {
			keep("keepAlive", existing.KeepAlive, incoming.KeepAlive, incoming.KeepAlive)
			existing.KeepAlive = incoming.KeepAlive
		}
	}
	if existing.ForwardedPorts != incoming.ForwardedPorts && incoming.ForwardedPorts != "" {
		if incomingNewer || existing.ForwardedPorts == "" {
			keep("forwardedPorts", existing.ForwardedPorts, incoming.ForwardedPorts, incoming.ForwardedPorts)
			existing.ForwardedPorts = incoming.ForwardedPorts
		}
	}
	if existing.Comment != incoming.Comment && incoming.Comment != "" {
		if incomingNewer || existing.Comment == "" {
			keep("comment", existing.Comment, incoming.Comment, incoming.Comment)
			existing.Comment = incoming.Comment
		}
	}
	if existing.Group != incoming.Group && incoming.Group != "" {
		if incomingNewer || existing.Group == "" {
			keep("group", existing.Group, incoming.Group, incoming.Group)
			existing.Group = incoming.Group
		}
	}
	if !equalClientHostRuleIds(existing.ClientHostRuleIds, incoming.ClientHostRuleIds) && incoming.ClientHostRuleIds != nil {
		if incomingNewer || existing.ClientHostRuleIds == nil {
			keep("clientHostRuleIds", existing.ClientHostRuleIds, incoming.ClientHostRuleIds, incoming.ClientHostRuleIds)
			existing.ClientHostRuleIds = CloneClientHostRuleIds(incoming.ClientHostRuleIds)
		}
	}
	existing.ClientHostRuleIds = NormalizeClientHostRuleIds(existing.ClientHostRuleIds)
	if existing.Enable != incoming.Enable {
		if incoming.Enable {
			if !existing.Enable {
				keep("enable", existing.Enable, incoming.Enable, true)
				existing.Enable = true
			}
		}
	}
	if incoming.CreatedAt != 0 && (existing.CreatedAt == 0 || incoming.CreatedAt < existing.CreatedAt) {
		existing.CreatedAt = incoming.CreatedAt
	}
	if incoming.UpdatedAt > existing.UpdatedAt {
		existing.UpdatedAt = incoming.UpdatedAt
	}
	return conflicts
}
