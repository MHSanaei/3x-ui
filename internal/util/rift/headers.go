package rift

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// HeaderSettings holds panel-level Rift subscription settings for header computation.
type HeaderSettings struct {
	ConfigDelivery       string
	ConfigExternalURL    string
	HideConfig           bool
	PingConcurrency      int
	PingConcurrencyScope string
	Announce             string
	AnnounceURL          string
	SupportURL           string
	WebPageURL           string
	UpdateInterval       string
	DefaultMode          string
	RoutingEnable        string
	ConfigJSON           string
	EmojiTriggers        string
}

// BuildEffectiveRemoteConfig merges subRiftConfigJson with top-level settings
// and returns compact validated JSON (or nil when no remote config is set).
func BuildEffectiveRemoteConfig(cfg HeaderSettings) ([]byte, *RemoteConfig, error) {
	var rc *RemoteConfig
	if strings.TrimSpace(cfg.ConfigJSON) != "" {
		parsed, err := ValidateRemoteConfigJSON(cfg.ConfigJSON, MaxRemoteConfigBytes)
		if err != nil {
			return nil, nil, err
		}
		rc = parsed
	}

	triggers := ParseEmojiTriggersSetting(cfg.EmojiTriggers)
	hasTopLevel := cfg.HideConfig ||
		strings.TrimSpace(cfg.DefaultMode) != "" ||
		cfg.PingConcurrency > 0 ||
		len(triggers) > 0

	if rc == nil && !hasTopLevel {
		return nil, nil, nil
	}
	if rc == nil {
		rc = &RemoteConfig{Version: 1}
	}
	if rc.Version == 0 {
		rc.Version = 1
	}
	if cfg.HideConfig {
		rc.HideConfig = true
	}
	if dm := strings.ToLower(strings.TrimSpace(cfg.DefaultMode)); dm != "" {
		rc.DefaultMode = dm
	}
	if cfg.PingConcurrency >= 1 && cfg.PingConcurrency <= MaxPingConcurrency {
		rc.PingConcurrency = cfg.PingConcurrency
		if strings.EqualFold(strings.TrimSpace(cfg.PingConcurrencyScope), "mobile_only") {
			rc.PingConcurrencyScope = "mobile_only"
		} else {
			rc.PingConcurrencyScope = "always"
		}
	}
	if len(triggers) > 0 {
		rc.EmojiTriggers = triggers
	}

	if err := ValidateRemoteConfig(rc); err != nil {
		return nil, nil, err
	}
	compact, err := json.Marshal(rc)
	if err != nil {
		return nil, nil, err
	}
	if len(compact) > MaxRemoteConfigBytes {
		return nil, nil, fmt.Errorf("rift config size %d exceeds %d byte limit", len(compact), MaxRemoteConfigBytes)
	}
	return compact, rc, nil
}

// ComputeHeaders computes the exact HTTP headers, compact JSON, and resolved delivery mode.
// Both the live subscription server and the settings preview endpoint call this function.
func ComputeHeaders(cfg HeaderSettings, hostedConfigURL string) (map[string]string, []byte, string, error) {
	headers := make(map[string]string)

	if cfg.HideConfig {
		headers["X-Rift-Hide-Config"] = "true"
	}
	if cfg.PingConcurrency >= 1 && cfg.PingConcurrency <= MaxPingConcurrency {
		headers["X-Rift-Ping-Concurrency"] = strconv.Itoa(cfg.PingConcurrency)
		if strings.EqualFold(strings.TrimSpace(cfg.PingConcurrencyScope), "mobile_only") {
			headers["X-Rift-Ping-Concurrency-Scope"] = "mobile_only"
		} else {
			headers["X-Rift-Ping-Concurrency-Scope"] = "always"
		}
	}
	if triggers := ParseEmojiTriggersSetting(cfg.EmojiTriggers); len(triggers) > 0 {
		if raw, err := json.Marshal(triggers); err == nil {
			headers["X-Rift-Emoji-Triggers"] = string(raw)
		}
	}
	if ann := strings.TrimSpace(cfg.Announce); ann != "" {
		headers["Announce"] = "base64:" + base64.StdEncoding.EncodeToString([]byte(ann))
	}
	if annURL := strings.TrimSpace(cfg.AnnounceURL); annURL != "" {
		headers["Announce-Url"] = annURL
	}
	if supURL := strings.TrimSpace(cfg.SupportURL); supURL != "" {
		headers["Support-Url"] = supURL
	}
	if webURL := strings.TrimSpace(cfg.WebPageURL); webURL != "" {
		headers["Profile-Web-Page-Url"] = webURL
	}
	if iv := strings.TrimSpace(cfg.UpdateInterval); iv != "" {
		if n, err := strconv.Atoi(iv); err == nil && n >= MinUpdateHours && n <= MaxUpdateHours {
			headers["Profile-Update-Interval"] = strconv.Itoa(n)
		}
	}
	if re := strings.ToLower(strings.TrimSpace(cfg.RoutingEnable)); re == "true" || re == "false" {
		headers["Routing-Enable"] = re
	}
	if dm := strings.ToLower(strings.TrimSpace(cfg.DefaultMode)); dm == "rule" || dm == "global" || dm == "direct" {
		headers["Routing-Mode"] = dm
	}

	compact, _, err := BuildEffectiveRemoteConfig(cfg)
	if err != nil {
		return headers, nil, "error", err
	}

	delivery := strings.ToLower(strings.TrimSpace(cfg.ConfigDelivery))
	if delivery == "" {
		delivery = "auto"
	}
	resolved := "none"

	if delivery == "external" {
		if ext := strings.TrimSpace(cfg.ConfigExternalURL); ext != "" {
			headers["X-Rift-Config-Url"] = ext
			resolved = "external"
		}
		return headers, compact, resolved, nil
	}

	if len(compact) == 0 {
		return headers, nil, "none", nil
	}

	b64 := "base64:" + base64.StdEncoding.EncodeToString(compact)
	switch delivery {
	case "inline":
		if len(b64) <= MaxRemoteConfigHeaderBytes {
			headers["X-Rift-Config"] = b64
			resolved = "inline"
		} else if hostedConfigURL != "" {
			headers["X-Rift-Config-Url"] = hostedConfigURL
			resolved = "url"
		} else {
			return headers, compact, "error", fmt.Errorf("inline X-Rift-Config header size %d exceeds %d bytes and no hosted URL is available", len(b64), MaxRemoteConfigHeaderBytes)
		}
	case "url":
		if hostedConfigURL == "" {
			return headers, compact, "error", fmt.Errorf("url config delivery requires a hosted config URL")
		}
		headers["X-Rift-Config-Url"] = hostedConfigURL
		resolved = "url"
	default:
		if len(b64) <= AutoInlineThresholdBytes {
			headers["X-Rift-Config"] = b64
			resolved = "inline"
		} else if hostedConfigURL != "" {
			headers["X-Rift-Config-Url"] = hostedConfigURL
			resolved = "url"
		} else if len(b64) <= MaxRemoteConfigHeaderBytes {
			headers["X-Rift-Config"] = b64
			resolved = "inline"
		} else {
			return headers, compact, "error", fmt.Errorf("auto X-Rift-Config header size %d exceeds %d bytes and no hosted URL is available", len(b64), MaxRemoteConfigHeaderBytes)
		}
	}

	return headers, compact, resolved, nil
}
