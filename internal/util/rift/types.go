// Package rift implements the Rift subscription contract: RemoteConfig v1/v2,
// Happ/Clash importers, RIFT1 sealed envelopes, and RSK1 compact keys.
package rift

import "encoding/json"

// Hard limits matching Rift's core/profile/sanitize.go and core/sealed/sealed.go.
const (
	MaxRemoteConfigHeaderBytes = 64 * 1024
	MaxRemoteConfigBytes       = 256 * 1024
	AutoInlineThresholdBytes   = 4 * 1024
	MaxJSONDepth               = 16

	MaxGroups           = 32
	MaxRules            = 2000
	MaxDNSRules         = 128
	MaxButtons          = 4
	MaxEmojiTriggers    = 16
	MaxNameRunes        = 120
	MaxButtonLabelRunes = 24
	MaxAnnounceRunes    = 1000
	MaxRuleOrURLRunes   = 512
	MaxGroupFilterRunes = 128

	MaxPingConcurrency = 10
	MinUpdateHours     = 1
	MaxUpdateHours     = 168

	MaxRSKEndpoints = 3
	MaxRSKHintBytes = 24
)

// AllowedButtonIcons are the 12 Lucide icon keys accepted by Rift.
var AllowedButtonIcons = map[string]bool{
	"globe":          true,
	"send":           true,
	"message-circle": true,
	"shield":         true,
	"credit-card":    true,
	"life-buoy":      true,
	"zap":            true,
	"star":           true,
	"bell":           true,
	"external-link":  true,
	"sparkles":       true,
	"book-open":      true,
}

// AllowedButtonStyles are the 5 button style tokens accepted by Rift.
var AllowedButtonStyles = map[string]bool{
	"glass":   true,
	"accent":  true,
	"success": true,
	"warning": true,
	"danger":  true,
}

// AllowedButtonPlacements are the 3 button placement tokens accepted by Rift.
var AllowedButtonPlacements = map[string]bool{
	"header": true,
	"banner": true,
	"both":   true,
}

// RemoteConfig matches Rift's core/profile/types.go RemoteConfig byte-for-byte.
type RemoteConfig struct {
	Version              int                  `json:"version"`
	DefaultMode          string               `json:"default_mode,omitempty"`
	DNS                  *RemoteDNSConfig     `json:"dns,omitempty"`
	Routing              *RemoteRoutingConfig `json:"routing,omitempty"`
	ProxyGroups          []json.RawMessage    `json:"proxyGroups,omitempty"`
	Theme                *SubscriptionTheme   `json:"theme,omitempty"`
	Buttons              []CustomButton       `json:"buttons,omitempty"`
	HideConfig           bool                 `json:"hideConfig,omitempty"`
	DisableQR            bool                 `json:"disableQr,omitempty"`
	DisableURLEdit       bool                 `json:"disableUrlEdit,omitempty"`
	EmojiTriggers        []string             `json:"emojiTriggers,omitempty"`
	PingConcurrency      int                  `json:"pingConcurrency,omitempty"`
	PingConcurrencyScope string               `json:"pingConcurrencyScope,omitempty"`
}

// RemoteDNSRule matches Rift's core/rules/dns.go DNSRule.
type RemoteDNSRule struct {
	ID        string   `json:"id"`
	Enabled   bool     `json:"enabled"`
	Domains   []string `json:"domains"`
	Server    string   `json:"server"`
	ExpectIPs []string `json:"expectIps,omitempty"`
	Comment   string   `json:"comment,omitempty"`
	Source    string   `json:"source,omitempty"`
}

// RemoteDNSConfig matches Rift's core/profile/types.go RemoteDNSConfig.
type RemoteDNSConfig struct {
	Remote  string          `json:"remote,omitempty"`
	Direct  string          `json:"direct,omitempty"`
	FakeDNS *bool           `json:"fake_dns,omitempty"`
	Rules   []RemoteDNSRule `json:"rules,omitempty"`
}

// StandardRoutingConfig matches Rift's core/profile/types.go StandardRoutingConfig.
type StandardRoutingConfig struct {
	RouteOrder string   `json:"route_order,omitempty"`
	Direct     []string `json:"direct,omitempty"`
	Proxy      []string `json:"proxy,omitempty"`
	Block      []string `json:"block,omitempty"`
	DirectIPs  []string `json:"direct_ips,omitempty"`
	ProxyIPs   []string `json:"proxy_ips,omitempty"`
	BlockIPs   []string `json:"block_ips,omitempty"`
}

// GroupedGroupSpec matches Rift's core/profile/types.go GroupedGroupSpec.
type GroupedGroupSpec struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Type        string   `json:"type"` // "select" | "url-test" | "fallback"
	Icon        string   `json:"icon,omitempty"`
	Nodes       []string `json:"nodes,omitempty"`
	Filter      string   `json:"filter,omitempty"`
	Default     string   `json:"default,omitempty"` // "auto" | node name | "DIRECT" | "BLOCK"
	IntervalSec int      `json:"interval_sec,omitempty"`
}

// GroupedRuleSpec matches Rift's core/profile/types.go GroupedRuleSpec.
type GroupedRuleSpec struct {
	Match   string `json:"match"`
	Target  string `json:"target"`
	Comment string `json:"comment,omitempty"`
}

// GroupedRoutingConfig matches Rift's core/profile/types.go GroupedRoutingConfig.
type GroupedRoutingConfig struct {
	Groups []GroupedGroupSpec `json:"groups,omitempty"`
	Rules  []GroupedRuleSpec  `json:"rules,omitempty"`
}

// RemoteRoutingConfig matches Rift's core/profile/types.go RemoteRoutingConfig (v1 flat + v2 hybrid).
type RemoteRoutingConfig struct {
	PreferredMode string                 `json:"preferred_mode,omitempty"` // "" | "standard" | "grouped"
	Standard      *StandardRoutingConfig `json:"standard,omitempty"`
	Grouped       *GroupedRoutingConfig  `json:"grouped,omitempty"`

	// Legacy v1 flat fields (100% backwards compatible)
	DirectDomains []string `json:"direct_domains,omitempty"`
	ProxyDomains  []string `json:"proxy_domains,omitempty"`
	BlockDomains  []string `json:"block_domains,omitempty"`
	DirectIPs     []string `json:"direct_ips,omitempty"`
	ProxyIPs      []string `json:"proxy_ips,omitempty"`
}

// ThemeGradient matches Rift's core/profile/types.go ThemeGradient.
type ThemeGradient struct {
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
	Angle int    `json:"angle,omitempty"`
}

// SubscriptionTheme matches Rift's core/profile/types.go SubscriptionTheme 1-to-1.
type SubscriptionTheme struct {
	// Container
	BgColor       string         `json:"bgColor,omitempty"`
	BgGradient    *ThemeGradient `json:"bgGradient,omitempty"`
	BorderColor   string         `json:"borderColor,omitempty"`
	TitleColor    string         `json:"titleColor,omitempty"`
	SubtitleColor string         `json:"subtitleColor,omitempty"`
	AccentColor   string         `json:"accentColor,omitempty"`

	// Server cards
	CardBgColor           string `json:"cardBgColor,omitempty"`
	CardBorderColor       string `json:"cardBorderColor,omitempty"`
	CardHoverBgColor      string `json:"cardHoverBgColor,omitempty"`
	CardActiveBgColor     string `json:"cardActiveBgColor,omitempty"`
	CardActiveBorderColor string `json:"cardActiveBorderColor,omitempty"`
	CardTitleColor        string `json:"cardTitleColor,omitempty"`
	BadgeRadius           string `json:"badgeRadius,omitempty"` // "pill" | "soft" | "sharp"

	// Status & banner
	ProgressFromColor string `json:"progressFromColor,omitempty"`
	ProgressToColor   string `json:"progressToColor,omitempty"`
	BannerBgColor     string `json:"bannerBgColor,omitempty"`
	BannerBorderColor string `json:"bannerBorderColor,omitempty"`
	BannerTextColor   string `json:"bannerTextColor,omitempty"`
	LinkColor         string `json:"linkColor,omitempty"`

	// Legacy v1 aliases
	HeaderColor      string `json:"headerColor,omitempty"`
	BackgroundTint   string `json:"backgroundTint,omitempty"`
	ServerTitleColor string `json:"serverTitleColor,omitempty"`
	BannerBg         string `json:"bannerBg,omitempty"`
}

// CustomButton matches Rift's core/profile/types.go CustomButton 1-to-1.
type CustomButton struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	URL       string `json:"url"`
	Icon      string `json:"icon,omitempty"`
	Style     string `json:"style,omitempty"`
	BgColor   string `json:"bgColor,omitempty"`
	TextColor string `json:"textColor,omitempty"`
	Placement string `json:"placement,omitempty"`
}

// SealedMeta matches Rift's core/sealed/sealed.go SealedMeta 1-to-1.
type SealedMeta struct {
	Title               string `json:"title,omitempty"`
	Upload              int64  `json:"upload,omitempty"`
	Download            int64  `json:"download,omitempty"`
	Total               int64  `json:"total,omitempty"`
	Expire              int64  `json:"expire,omitempty"`
	Announce            string `json:"announce,omitempty"`
	AnnounceURL         string `json:"announceUrl,omitempty"`
	SupportURL          string `json:"supportUrl,omitempty"`
	WebPageURL          string `json:"webPageUrl,omitempty"`
	UpdateIntervalHours int    `json:"updateIntervalHours,omitempty"`
	DefaultMode         string `json:"defaultMode,omitempty"`
}

// SealedPayload is the plaintext JSON encrypted inside a RIFT1 envelope.
type SealedPayload struct {
	Nodes                []string          `json:"nodes"`
	XrayConfigs          []json.RawMessage `json:"xrayConfigs,omitempty"`
	HideConfig           bool              `json:"hideConfig,omitempty"`
	DisableQR            bool              `json:"disableQr,omitempty"`
	DisableURLEdit       bool              `json:"disableUrlEdit,omitempty"`
	EmojiTriggers        []string          `json:"emojiTriggers,omitempty"`
	PingConcurrency      int               `json:"pingConcurrency,omitempty"`
	PingConcurrencyScope string            `json:"pingConcurrencyScope,omitempty"`
	DNS                  *RemoteDNSConfig  `json:"dns,omitempty"`
	DNSRules             []RemoteDNSRule   `json:"dnsRules,omitempty"`
	RouteOrder           string            `json:"routeOrder,omitempty"`
	Theme                json.RawMessage   `json:"theme,omitempty"`
	Buttons              json.RawMessage   `json:"buttons,omitempty"`
	Routing              json.RawMessage   `json:"routing,omitempty"`
	Meta                 SealedMeta        `json:"meta,omitempty"`
}
