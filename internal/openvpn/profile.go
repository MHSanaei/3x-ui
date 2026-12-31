package openvpn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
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
	ServerName  string `json:"serverName,omitempty"`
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
	// The panel's on/off switch. A disabled outbound is dropped before the config is built.
	Enabled *bool `json:"enabled"`
}

// dropFileOnlyDirectives blanks client cert/key lines that point at files an
// inline password profile cannot carry; inline blocks are kept.
func dropFileOnlyDirectives(text string) string {
	lowered := strings.ToLower(text)
	if !strings.Contains(lowered, "auth-user-pass") {
		return text
	}
	if strings.Contains(lowered, "<cert>") || strings.Contains(lowered, "<key>") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		switch strings.ToLower(fields[0]) {
		case "cert", "key":
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func (s Settings) normalizedProfile() string {
	return dropFileOnlyDirectives(s.Profile)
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

func (s Settings) validServerName() bool {
	if len(s.ServerName) > 255 || strings.ContainsAny(s.ServerName, "\x00\r\n") {
		return false
	}
	name := strings.TrimSpace(s.ServerName)
	if name == "" {
		return true
	}
	if strings.ContainsAny(name, " \t") {
		return false
	}
	return (client.X509Name{Mode: client.X509CommonName, Value: name}).Validate() == nil
}

func (s Settings) parserOptions() profile.Options {
	opts := profile.Options{
		AllowPasswordOnly:           s.Username != "",
		AllowCompatHints:            true,
		AllowLegacyUDPFragmentation: true,
	}
	if name := strings.TrimSpace(s.ServerName); name != "" {
		opts.ServerTrustMode = profile.ServerTrustCommonName
		opts.ServerName = name
	}
	if s.Username != "" {
		opts.Credentials = &client.Credentials{Username: s.Username, Password: s.Password}
	}
	return opts
}

func (s Settings) clientConfig() (client.Config, error) {
	config, _, err := s.parseClientConfig()
	return config, err
}

func (s Settings) parseClientConfig() (client.Config, profile.Options, error) {
	opts := s.parserOptions()
	if !s.validProfileInput() {
		return client.Config{}, opts, errProfileInput
	}
	if looksLikeWireGuardProfile(s.Profile) {
		return client.Config{}, opts, errWireGuardProfile
	}
	if s.ProfileMode != "" && s.ProfileMode != expressVPNManual {
		return client.Config{}, opts, validationError{"invalid_profile_mode", "OpenVPN profile mode is unsupported"}
	}
	if !s.validServerName() {
		return client.Config{}, opts, validationError{"invalid_server_name", "OpenVPN server certificate name is invalid"}
	}
	if (s.Username == "") != (s.Password == "") {
		return client.Config{}, opts, validationError{"credentials_required", "OpenVPN requires both username and password"}
	}
	if len(s.Username) > 255 || len(s.Password) > 255 || strings.ContainsAny(s.Username+s.Password, "\x00\r\n") {
		return client.Config{}, opts, validationError{"invalid_credentials", "OpenVPN credentials are invalid"}
	}
	config, _, err := profile.Parse(strings.NewReader(s.normalizedProfile()), opts)
	var diagnostic *profile.Diagnostic
	if errors.As(err, &diagnostic) && diagnostic.Directive == "fragment" && diagnostic.Code == profile.CodeConflict {
		// Keep SAN verification for ordinary prefix profiles. The library can
		// authorize CN-prefix fallback when legacy UDP framing requires it.
		retryOpts := opts
		retryOpts.AllowCNPrefixFallback = true
		retryConfig, _, retryErr := profile.Parse(strings.NewReader(s.normalizedProfile()), retryOpts)
		if retryErr != nil || slices.ContainsFunc(retryConfig.Endpoints, func(endpoint client.Endpoint) bool {
			return endpoint.ExpressVPNFragmentSize != 0
		}) {
			opts, config, err = retryOpts, retryConfig, retryErr
		}
	}
	if err != nil {
		if errors.As(err, &diagnostic) {
			return client.Config{}, opts, diagnostic
		}
		return client.Config{}, opts, validationError{"profile_read", "OpenVPN profile could not be parsed"}
	}
	if s.Username != "" && config.Credentials == nil {
		return client.Config{}, opts, validationError{"credentials_require_auth", "OpenVPN credentials require auth-user-pass"}
	}
	if config.Credentials != nil && (opts.Credentials == nil || *opts.Credentials != *config.Credentials) {
		return client.Config{}, opts, validationError{"credentials_separate", "OpenVPN credentials must be supplied separately"}
	}
	config.TLS.RequireServerUsage = true
	config.AdvertiseDNS = true
	return config, opts, nil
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
