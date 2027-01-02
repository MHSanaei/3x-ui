package rift

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
)

var (
	hexColorRe       = regexp.MustCompile(`^#([0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	groupIDRe        = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	validModes       = map[string]bool{"": true, "rule": true, "global": true, "direct": true}
	validPrefMode    = map[string]bool{"": true, "standard": true, "grouped": true}
	validGrpTypes    = map[string]bool{"select": true, "url-test": true, "fallback": true}
	validBadgeRad    = map[string]bool{"": true, "pill": true, "soft": true, "sharp": true}
	validPingScp     = map[string]bool{"": true, "always": true, "mobile_only": true}
	reservedGroupIDs = map[string]bool{"direct": true, "proxy": true, "block": true, "reject": true, "auto": true}
)

// CheckJSONDepth verifies that JSON nesting depth does not exceed maxDepth.
func CheckJSONDepth(data []byte, maxDepth int) error {
	depth := 0
	inStr := false
	esc := false
	for _, b := range data {
		if inStr {
			if esc {
				esc = false
				continue
			}
			if b == '\\' {
				esc = true
				continue
			}
			if b == '"' {
				inStr = false
			}
			continue
		}
		switch b {
		case '"':
			inStr = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return fmt.Errorf("JSON nesting depth exceeds limit %d", maxDepth)
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return nil
}

// ValidateRemoteConfigJSON parses and validates a RemoteConfig JSON string against all Rift hard limits.
func ValidateRemoteConfigJSON(raw string, maxBytes int) (*RemoteConfig, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	data := []byte(trimmed)
	if maxBytes <= 0 {
		maxBytes = MaxRemoteConfigBytes
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("rift config size %d exceeds %d byte limit", len(data), maxBytes)
	}
	if err := CheckJSONDepth(data, MaxJSONDepth); err != nil {
		return nil, err
	}
	var rc RemoteConfig
	if err := json.Unmarshal(data, &rc); err != nil {
		return nil, fmt.Errorf("invalid rift config JSON: %w", err)
	}
	if err := ValidateRemoteConfig(&rc); err != nil {
		return nil, err
	}
	return &rc, nil
}

// ValidateRemoteConfig validates every field of a RemoteConfig against Rift's exact rules.
func ValidateRemoteConfig(rc *RemoteConfig) error {
	if rc == nil {
		return nil
	}
	if rc.Version != 0 && rc.Version != 1 && rc.Version != 2 {
		return fmt.Errorf("unsupported version %d (allowed: 1 or 2)", rc.Version)
	}
	if !validModes[strings.ToLower(strings.TrimSpace(rc.DefaultMode))] {
		return fmt.Errorf("invalid default_mode %q (allowed: rule, global, direct)", rc.DefaultMode)
	}
	if rc.PingConcurrency < 0 || rc.PingConcurrency > MaxPingConcurrency {
		return fmt.Errorf("pingConcurrency must be 0..%d", MaxPingConcurrency)
	}
	if !validPingScp[strings.ToLower(strings.TrimSpace(rc.PingConcurrencyScope))] {
		return fmt.Errorf("invalid pingConcurrencyScope %q (allowed: always, mobile_only)", rc.PingConcurrencyScope)
	}
	if len(rc.EmojiTriggers) > MaxEmojiTriggers {
		return fmt.Errorf("emojiTriggers count %d exceeds limit %d", len(rc.EmojiTriggers), MaxEmojiTriggers)
	}
	if rc.DNS != nil {
		if err := ValidateDNS(rc.DNS); err != nil {
			return err
		}
	}
	if rc.Routing != nil {
		if err := ValidateRouting(rc.Routing); err != nil {
			return err
		}
	}
	if len(rc.ProxyGroups) > MaxGroups {
		return fmt.Errorf("proxyGroups count %d exceeds limit %d", len(rc.ProxyGroups), MaxGroups)
	}
	if rc.Theme != nil {
		if err := ValidateTheme(rc.Theme); err != nil {
			return err
		}
	}
	if len(rc.Buttons) > MaxButtons {
		return fmt.Errorf("buttons count %d exceeds limit %d", len(rc.Buttons), MaxButtons)
	}
	for i, b := range rc.Buttons {
		if err := ValidateButton(b, i); err != nil {
			return err
		}
	}
	return nil
}

// ValidateDNS validates Rift's RemoteDNSConfig.
func ValidateDNS(d *RemoteDNSConfig) error {
	if d == nil {
		return nil
	}
	if err := validateDNSServerValue(d.Remote); err != nil {
		return fmt.Errorf("dns.remote: %w", err)
	}
	if err := validateDNSServerValue(d.Direct); err != nil {
		return fmt.Errorf("dns.direct: %w", err)
	}
	if len(d.Rules) > MaxDNSRules {
		return fmt.Errorf("dns.rules count %d exceeds limit %d", len(d.Rules), MaxDNSRules)
	}
	for i, r := range d.Rules {
		if len(r.Domains) == 0 || strings.TrimSpace(r.Server) == "" {
			return fmt.Errorf("dns.rules[%d] requires domains and server", i)
		}
		if err := validateDNSServerValue(r.Server); err != nil {
			return fmt.Errorf("dns.rules[%d].server: %w", i, err)
		}
	}
	return nil
}

func validateDNSServerValue(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if strings.ContainsAny(s, "\r\n\x00 ") {
		return errors.New("contains invalid characters")
	}
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "tls://") || strings.HasPrefix(s, "quic://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return errors.New("malformed DNS URL")
		}
		return nil
	}
	if strings.Contains(s, "://") {
		return errors.New("unsupported DNS scheme")
	}
	return nil
}

// ValidateRouting validates Rift RemoteRoutingConfig (v1 flat + v2 standard/grouped hybrid).
func ValidateRouting(r *RemoteRoutingConfig) error {
	if r == nil {
		return nil
	}
	if !validPrefMode[strings.ToLower(strings.TrimSpace(r.PreferredMode))] {
		return fmt.Errorf("invalid routing.preferred_mode %q (allowed: standard, grouped)", r.PreferredMode)
	}

	v1Total := len(r.DirectDomains) + len(r.ProxyDomains) + len(r.BlockDomains) + len(r.DirectIPs) + len(r.ProxyIPs)
	if v1Total > MaxRules {
		return fmt.Errorf("routing rule count %d exceeds limit %d", v1Total, MaxRules)
	}
	for _, list := range [][]string{r.DirectDomains, r.ProxyDomains, r.BlockDomains, r.DirectIPs, r.ProxyIPs} {
		for _, item := range list {
			if err := validateRuleEntry(item); err != nil {
				return err
			}
		}
	}

	if r.Standard != nil {
		std := r.Standard
		stdTotal := len(std.Direct) + len(std.Proxy) + len(std.Block) +
			len(std.DirectIPs) + len(std.ProxyIPs) + len(std.BlockIPs)
		if stdTotal > MaxRules {
			return fmt.Errorf("routing.standard rule count %d exceeds limit %d", stdTotal, MaxRules)
		}
		for _, list := range [][]string{std.Direct, std.Proxy, std.Block, std.DirectIPs, std.ProxyIPs, std.BlockIPs} {
			for _, item := range list {
				if err := validateRuleEntry(item); err != nil {
					return fmt.Errorf("routing.standard: %w", err)
				}
			}
		}
	}

	if r.Grouped != nil {
		grp := r.Grouped
		if len(grp.Groups) > MaxGroups {
			return fmt.Errorf("routing.grouped.groups count %d exceeds limit %d", len(grp.Groups), MaxGroups)
		}
		seenIDs := make(map[string]bool, len(grp.Groups))
		seenNames := make(map[string]bool, len(grp.Groups))
		for i, g := range grp.Groups {
			if !groupIDRe.MatchString(g.ID) {
				return fmt.Errorf("routing.grouped.groups[%d].id %q must match ^[a-zA-Z0-9_-]{1,64}$", i, g.ID)
			}
			if reservedGroupIDs[strings.ToLower(g.ID)] {
				return fmt.Errorf("routing.grouped.groups[%d].id %q is a reserved action name", i, g.ID)
			}
			if seenIDs[g.ID] {
				return fmt.Errorf("duplicate group id %q", g.ID)
			}
			seenIDs[g.ID] = true
			if strings.TrimSpace(g.Name) == "" || utf8.RuneCountInString(g.Name) > MaxNameRunes {
				return fmt.Errorf("routing.grouped.groups[%d].name must be 1..%d runes", i, MaxNameRunes)
			}
			seenNames[strings.TrimSpace(g.Name)] = true
			if !validGrpTypes[strings.ToLower(strings.TrimSpace(g.Type))] {
				return fmt.Errorf("routing.grouped.groups[%d].type %q must be select, url-test, or fallback", i, g.Type)
			}
			if g.Filter != "" {
				if utf8.RuneCountInString(g.Filter) > MaxGroupFilterRunes {
					return fmt.Errorf("routing.grouped.groups[%d].filter exceeds %d runes", i, MaxGroupFilterRunes)
				}
				if _, err := regexp.Compile(g.Filter); err != nil {
					return fmt.Errorf("routing.grouped.groups[%d].filter invalid RE2 regex: %w", i, err)
				}
			}
		}
		if len(grp.Rules) > MaxRules {
			return fmt.Errorf("routing.grouped.rules count %d exceeds limit %d", len(grp.Rules), MaxRules)
		}
		for i, rl := range grp.Rules {
			if err := validateRuleEntry(rl.Match); err != nil {
				return fmt.Errorf("routing.grouped.rules[%d].match: %w", i, err)
			}
			target := strings.TrimSpace(rl.Target)
			if target == "" {
				return fmt.Errorf("routing.grouped.rules[%d].target must not be empty", i)
			}
			upper := strings.ToUpper(target)
			if upper != "DIRECT" && upper != "PROXY" && upper != "BLOCK" && upper != "REJECT" &&
				!seenIDs[target] && !seenNames[target] {
				return fmt.Errorf("routing.grouped.rules[%d].target %q does not match any group or built-in action", i, target)
			}
		}
	}

	return nil
}

func validateRuleEntry(item string) error {
	s := strings.TrimSpace(item)
	if s == "" || utf8.RuneCountInString(s) > MaxRuleOrURLRunes || strings.ContainsAny(s, "\r\n\x00") {
		return errors.New("invalid routing rule entry")
	}
	return nil
}

// ValidateTheme validates Rift's SubscriptionTheme (strict #RRGGBB / #RRGGBBAA + pill|soft|sharp).
func ValidateTheme(th *SubscriptionTheme) error {
	if th == nil {
		return nil
	}
	colors := map[string]string{
		"bgColor":               th.BgColor,
		"borderColor":           th.BorderColor,
		"titleColor":            th.TitleColor,
		"subtitleColor":         th.SubtitleColor,
		"accentColor":           th.AccentColor,
		"cardBgColor":           th.CardBgColor,
		"cardBorderColor":       th.CardBorderColor,
		"cardHoverBgColor":      th.CardHoverBgColor,
		"cardActiveBgColor":     th.CardActiveBgColor,
		"cardActiveBorderColor": th.CardActiveBorderColor,
		"cardTitleColor":        th.CardTitleColor,
		"progressFromColor":     th.ProgressFromColor,
		"progressToColor":       th.ProgressToColor,
		"bannerBgColor":         th.BannerBgColor,
		"bannerBorderColor":     th.BannerBorderColor,
		"bannerTextColor":       th.BannerTextColor,
		"linkColor":             th.LinkColor,
		"headerColor":           th.HeaderColor,
		"backgroundTint":        th.BackgroundTint,
		"serverTitleColor":      th.ServerTitleColor,
		"bannerBg":              th.BannerBg,
	}
	for name, val := range colors {
		if strings.TrimSpace(val) != "" && !hexColorRe.MatchString(strings.TrimSpace(val)) {
			return fmt.Errorf("theme.%s %q must be #RRGGBB or #RRGGBBAA", name, val)
		}
	}
	if th.BgGradient != nil {
		if strings.TrimSpace(th.BgGradient.From) != "" && !hexColorRe.MatchString(strings.TrimSpace(th.BgGradient.From)) {
			return fmt.Errorf("theme.bgGradient.from %q must be #RRGGBB or #RRGGBBAA", th.BgGradient.From)
		}
		if strings.TrimSpace(th.BgGradient.To) != "" && !hexColorRe.MatchString(strings.TrimSpace(th.BgGradient.To)) {
			return fmt.Errorf("theme.bgGradient.to %q must be #RRGGBB or #RRGGBBAA", th.BgGradient.To)
		}
		if th.BgGradient.Angle < 0 || th.BgGradient.Angle > 360 {
			return errors.New("theme.bgGradient.angle must be 0..360")
		}
	}
	if !validBadgeRad[strings.ToLower(strings.TrimSpace(th.BadgeRadius))] {
		return fmt.Errorf("theme.badgeRadius %q must be pill, soft, or sharp", th.BadgeRadius)
	}
	return nil
}

// ValidateButton validates a single custom button against Rift's exact rules.
func ValidateButton(b CustomButton, idx int) error {
	if strings.TrimSpace(b.Label) == "" || utf8.RuneCountInString(b.Label) > MaxButtonLabelRunes {
		return fmt.Errorf("buttons[%d].label must be 1..%d runes", idx, MaxButtonLabelRunes)
	}
	if err := ValidatePublicHTTPSURL(b.URL); err != nil {
		return fmt.Errorf("buttons[%d].url: %w", idx, err)
	}
	if b.Icon != "" && !AllowedButtonIcons[strings.ToLower(strings.TrimSpace(b.Icon))] {
		return fmt.Errorf("buttons[%d].icon %q is not in allowed icon set", idx, b.Icon)
	}
	if b.Style != "" && !AllowedButtonStyles[strings.ToLower(strings.TrimSpace(b.Style))] {
		return fmt.Errorf("buttons[%d].style %q is invalid", idx, b.Style)
	}
	if b.Placement != "" && !AllowedButtonPlacements[strings.ToLower(strings.TrimSpace(b.Placement))] {
		return fmt.Errorf("buttons[%d].placement %q is invalid", idx, b.Placement)
	}
	if strings.TrimSpace(b.BgColor) != "" && !hexColorRe.MatchString(strings.TrimSpace(b.BgColor)) {
		return fmt.Errorf("buttons[%d].bgColor %q must be #RRGGBB or #RRGGBBAA", idx, b.BgColor)
	}
	if strings.TrimSpace(b.TextColor) != "" && !hexColorRe.MatchString(strings.TrimSpace(b.TextColor)) {
		return fmt.Errorf("buttons[%d].textColor %q must be #RRGGBB or #RRGGBBAA", idx, b.TextColor)
	}
	return nil
}

var extraBlockedPublicURLPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func isBlockedPublicURLIP(ip net.IP) bool {
	if netsafe.IsBlockedIP(ip) || ip.IsMulticast() {
		return true
	}
	if addr, ok := netip.AddrFromSlice(ip); ok {
		addr = addr.Unmap()
		for _, p := range extraBlockedPublicURLPrefixes {
			if p.Contains(addr) {
				return true
			}
		}
	}
	return false
}

// ValidatePublicHTTPSURL ensures a URL is strictly https:// and targets a public host without credentials.
func ValidatePublicHTTPSURL(raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return errors.New("URL must not be empty")
	}
	if utf8.RuneCountInString(v) > MaxRuleOrURLRunes {
		return fmt.Errorf("URL exceeds %d runes", MaxRuleOrURLRunes)
	}
	u, err := url.Parse(v)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("URL must use https:// scheme")
	}
	if u.User != nil {
		return errors.New("URL must not contain embedded credentials")
	}
	rawHost := strings.ToLower(u.Hostname())
	if rawHost == "" || strings.Contains(rawHost, "%") {
		return errors.New("URL host must be a public hostname")
	}
	host := strings.TrimRight(rawHost, ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return errors.New("URL host must be a public hostname")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedPublicURLIP(ip) {
			return errors.New("URL must not target private, loopback, or blocked IP")
		}
	}
	return nil
}

// ValidateExternalLinkURL validates announce-url / support-url / web-page-url (https, tg, mailto).
func ValidateExternalLinkURL(raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil
	}
	if utf8.RuneCountInString(v) > MaxRuleOrURLRunes {
		return fmt.Errorf("URL exceeds %d runes", MaxRuleOrURLRunes)
	}
	u, err := url.Parse(v)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return ValidatePublicHTTPSURL(v)
	case "tg", "mailto":
		return nil
	default:
		return errors.New("URL scheme must be https, tg, or mailto")
	}
}

// NormalizeEmojiTriggers deduplicates and normalizes emoji triggers (stripping FE0F variation selector).
func NormalizeEmojiTriggers(list []string) []string {
	seen := make(map[string]bool, len(list))
	out := make([]string, 0, len(list))
	for _, raw := range list {
		clean := strings.TrimSpace(strings.ReplaceAll(raw, "\uFE0F", ""))
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
		if len(out) >= MaxEmojiTriggers {
			break
		}
	}
	return out
}

// ParseEmojiTriggersSetting parses a JSON array or CSV string of emoji triggers.
func ParseEmojiTriggersSetting(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "[") {
		var arr []string
		if json.Unmarshal([]byte(s), &arr) == nil {
			return NormalizeEmojiTriggers(arr)
		}
	}
	parts := strings.Split(s, ",")
	return NormalizeEmojiTriggers(parts)
}
