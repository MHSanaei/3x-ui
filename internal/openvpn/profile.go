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
	Protocol = "openvpn"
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
	Profile  string `json:"profile"`
	Username string `json:"username"`
	Password string `json:"password"`
	Disabled bool   `json:"disabled,omitempty"`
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

func (s Settings) clientConfig() (client.Config, error) {
	if len(s.Profile) > MaxProfileBytes || strings.TrimSpace(s.Profile) == "" || !utf8.ValidString(s.Profile) {
		return client.Config{}, errors.New("OpenVPN profile has an invalid size or encoding")
	}
	if (s.Username == "") != (s.Password == "") {
		return client.Config{}, errors.New("OpenVPN requires both username and password")
	}
	if len(s.Username) > 255 || len(s.Password) > 255 || strings.ContainsAny(s.Username+s.Password, "\x00\r\n") {
		return client.Config{}, errors.New("OpenVPN credentials are invalid")
	}
	opts := profile.Options{AllowPasswordOnly: s.Username != ""}
	if s.Username != "" {
		opts.Credentials = &client.Credentials{Username: s.Username, Password: s.Password}
	}
	config, warnings, err := profile.Parse(strings.NewReader(s.Profile), opts)
	if err != nil {
		var diagnostic *profile.Diagnostic
		if errors.As(err, &diagnostic) {
			return client.Config{}, diagnostic
		}
		return client.Config{}, errors.New("OpenVPN profile could not be parsed")
	}
	for _, warning := range warnings {
		switch warning.Directive {
		case "verb", "persist-key", "persist-tun", "push-peer-info":
			// These hints do not select authentication, routing, or DNS policy.
		default:
			return client.Config{}, fmt.Errorf("OpenVPN does not support this profile option: %w", warning)
		}
	}
	if s.Username != "" && config.Credentials == nil {
		return client.Config{}, errors.New("OpenVPN credentials require auth-user-pass")
	}
	if config.Credentials != nil && (opts.Credentials == nil || *opts.Credentials != *config.Credentials) {
		return client.Config{}, errors.New("OpenVPN credentials must be supplied separately")
	}
	config.TLS.RequireServerUsage = true
	config.AdvertiseDNS = true
	return config, nil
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
		if _, err := newManagedRuntime(config); err != nil {
			return fmt.Errorf("OpenVPN outbound %d: %w", i+1, err)
		}
	}
	return nil
}
