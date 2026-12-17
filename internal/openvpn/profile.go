package openvpn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/hamedsanaei/openvpn-go/client"
	"github.com/hamedsanaei/openvpn-go/profile"
)

const (
	Protocol         = "openvpn"
	expressVPNManual = "expressvpn-manual"
	// MaxProfileBytes also bounds the modal's paste and file inputs.
	MaxProfileBytes = 128 << 10
	maxOutbounds    = 16
)

// ExperimentalEnabled reports whether managed OpenVPN is available on this panel.
func ExperimentalEnabled() bool {
	value := strings.TrimSpace(os.Getenv("XUI_EXPERIMENTAL_OPENVPN"))
	return value == "" || value == "1"
}

// Settings is kept in the administrative Xray template. Profile material and
// credentials are deliberately preserved as literal strings.
type Settings struct {
	Profile     string `json:"profile"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	Disabled    bool   `json:"disabled,omitempty"`
	ProfileMode string `json:"profileMode,omitempty"`
}

func IsOutbound(raw json.RawMessage) bool {
	var header struct {
		Protocol string `json:"protocol"`
	}
	return json.Unmarshal(raw, &header) == nil && strings.EqualFold(header.Protocol, Protocol)
}

type configuredOutbound struct {
	Tag      string   `json:"tag"`
	Protocol string   `json:"protocol"`
	Settings Settings `json:"settings"`
}

func parseOutbound(raw json.RawMessage) (configuredOutbound, client.Config, error) {
	var outbound configuredOutbound
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&outbound); err != nil {
		return outbound, client.Config{}, errors.New("OpenVPN outbound contains invalid or unsupported settings")
	}
	if len(outbound.Tag) > 128 || strings.TrimSpace(outbound.Tag) == "" {
		return outbound, client.Config{}, errors.New("OpenVPN outbound requires a tag of 1 to 128 bytes")
	}
	config, err := outbound.Settings.clientConfig()
	return outbound, config, err
}

type validationError struct {
	code    profile.Code
	message string
}

func (e validationError) Error() string { return e.message }

var errProfileInput = validationError{"invalid_profile", "OpenVPN profile has an invalid size or encoding"}

func (s Settings) validProfileInput() bool {
	return len(s.Profile) <= MaxProfileBytes && utf8.ValidString(s.Profile) && strings.TrimSpace(s.Profile) != ""
}

var errWireGuardProfile = validationError{"wireguard_profile_detected", "This looks like a WireGuard configuration. Use the WireGuard outbound protocol"}

func looksLikeWireGuardProfile(raw string) bool {
	var hasInterface, hasPeer bool
	for line := range strings.SplitSeq(strings.TrimPrefix(raw, "\uFEFF"), "\n") {
		line, _, _ = strings.Cut(line, "#")
		switch strings.TrimSpace(line) {
		case "[Interface]":
			hasInterface = true
		case "[Peer]":
			hasPeer = true
		case "":
			continue
		default:
			// A WireGuard section must precede any settings or inline material.
			if !hasInterface && !hasPeer {
				return false
			}
		}
		if hasInterface && hasPeer {
			return true
		}
	}
	return false
}

func (s Settings) parserOptions() profile.Options {
	express := s.ProfileMode == expressVPNManual
	opts := profile.Options{ExpressVPNManual: express, AllowPasswordOnly: !express && s.Username != ""}
	if s.Username != "" {
		opts.Credentials = &client.Credentials{Username: s.Username, Password: s.Password}
	}
	return opts
}

func (s Settings) clientConfig() (client.Config, error) {
	if !s.validProfileInput() {
		return client.Config{}, errProfileInput
	}
	if looksLikeWireGuardProfile(s.Profile) {
		return client.Config{}, errWireGuardProfile
	}
	if s.ProfileMode != "" && s.ProfileMode != expressVPNManual {
		return client.Config{}, validationError{"invalid_profile_mode", "OpenVPN profile mode is unsupported"}
	}
	opts := s.parserOptions()
	if opts.ExpressVPNManual && (s.Username == "" || s.Password == "") {
		return client.Config{}, validationError{"credentials_required", "ExpressVPN Manual Configuration requires separate username and password"}
	}
	if (s.Username == "") != (s.Password == "") {
		return client.Config{}, validationError{"credentials_required", "OpenVPN requires both username and password"}
	}
	if len(s.Username) > 255 || len(s.Password) > 255 || strings.ContainsAny(s.Username+s.Password, "\x00\r\n") {
		return client.Config{}, validationError{"invalid_credentials", "OpenVPN credentials are invalid"}
	}
	config, warnings, err := profile.Parse(strings.NewReader(s.Profile), opts)
	if err != nil {
		var diagnostic *profile.Diagnostic
		if errors.As(err, &diagnostic) {
			return client.Config{}, diagnostic
		}
		return client.Config{}, validationError{"profile_read", "OpenVPN profile could not be parsed"}
	}
	for _, warning := range warnings {
		if !allowsHint(warning.Directive, opts.ExpressVPNManual) {
			return client.Config{}, &profile.Diagnostic{Line: warning.Line, Directive: warning.Directive, Code: profile.CodeUnsupported}
		}
	}
	if s.Username != "" && config.Credentials == nil {
		return client.Config{}, validationError{"credentials_require_auth", "OpenVPN credentials require auth-user-pass"}
	}
	if config.Credentials != nil && (opts.Credentials == nil || *opts.Credentials != *config.Credentials) {
		return client.Config{}, validationError{"credentials_separate", "OpenVPN credentials must be supplied separately"}
	}
	config.TLS.RequireServerUsage = true
	config.AdvertiseDNS = true
	return config, nil
}

func allowsHint(directive string, express bool) bool {
	switch directive {
	case "verb", "persist-key", "persist-tun", "push-peer-info":
		return true
	case "cipher", "fast-io", "route-method", "route-delay", "mssfix", "sndbuf", "rcvbuf":
		return express
	default:
		return false
	}
}

func validateRuntime(config client.Config) error {
	if _, err := newManagedRuntime(config); err != nil {
		return validationError{"invalid_configuration", "OpenVPN client configuration is invalid"}
	}
	return nil
}

// ValidateOutbounds validates the managed subset without opening any sockets.
func ValidateOutbounds(raws []json.RawMessage) error {
	tags := make(map[string]int, len(raws))
	for _, raw := range raws {
		var header struct{ Tag string }
		if json.Unmarshal(raw, &header) == nil {
			tags[header.Tag]++
		}
	}
	count := 0
	for i, raw := range raws {
		if !IsOutbound(raw) {
			continue
		}
		count++
		if count > maxOutbounds {
			return errors.New("too many managed OpenVPN outbounds")
		}
		outbound, config, err := parseOutbound(raw)
		if err != nil {
			return fmt.Errorf("OpenVPN outbound %d: %w", i+1, err)
		}
		if tags[outbound.Tag] != 1 {
			return errors.New("managed OpenVPN outbounds require unique tags")
		}
		if err := validateRuntime(config); err != nil {
			return fmt.Errorf("OpenVPN outbound %d: %w", i+1, err)
		}
	}
	return nil
}
