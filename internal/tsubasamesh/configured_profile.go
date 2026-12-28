package tsubasamesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"unicode/utf8"
)

const (
	configuredProfileEnv = "XUI_TSUBASA_MESH_PROFILE"
	maxConfiguredProfile = 16 << 10
)

var errConfiguredProfile = errors.New("invalid or untrusted administrator Tsubasa mesh profile")

// decodeConfiguredProfile accepts only the exact typed administrator schema.
// Every field is required; no arbitrary commands, secrets or raw paths are echoed.
func decodeConfiguredProfile(raw []byte) (Profile, error) {
	var empty Profile
	if len(raw) == 0 || len(raw) > maxConfiguredProfile || !utf8.Valid(raw) {
		return empty, errConfiguredProfile
	}
	fields := map[string]bool{
		"ID": false, "AdminRoot": false, "Binary": false, "Launcher": false, "NamespacePath": false, "GuardBinary": false,
		"ExpectedSelfID": false, "WireInterface": false, "WireAddress": false, "ListenPort": false,
		"TunnelAddress": false, "AllowedPeerEndpoints": false, "ShareTCPPorts": false,
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return empty, errConfiguredProfile
	}
	for dec.More() {
		token, err = dec.Token()
		name, ok := token.(string)
		seen, known := fields[name]
		if err != nil || !ok || !known || seen {
			return empty, errConfiguredProfile
		}
		fields[name] = true
		var value json.RawMessage
		if err = dec.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return empty, errConfiguredProfile
		}
	}
	if token, err = dec.Token(); err != nil || token != json.Delim('}') {
		return empty, errConfiguredProfile
	}
	if _, err = dec.Token(); !errors.Is(err, io.EOF) {
		return empty, errConfiguredProfile
	}
	for _, present := range fields {
		if !present {
			return empty, errConfiguredProfile
		}
	}
	var p Profile
	if err = json.Unmarshal(raw, &p); err != nil || p.Validate() != nil {
		return empty, errConfiguredProfile
	}
	return p, nil
}

// LoadConfiguredProfile reads one trusted administrator profile at startup.
// Absent means disabled; an explicitly configured invalid path never silently disables it.
func LoadConfiguredProfile() (Profile, bool, error) {
	path, configured := os.LookupEnv(configuredProfileEnv)
	if !configured {
		return Profile{}, false, nil
	}
	raw, err := readTrustedConfiguredProfile(path)
	if err != nil {
		return Profile{}, true, errConfiguredProfile
	}
	p, err := decodeConfiguredProfile(raw)
	return p, true, err
}

// NewManager constructs an unstarted owner; no namespace or state is touched.
func NewManager() *Manager { return &Manager{} }

// StartConfiguredMesh synchronously starts only the explicit administrator profile.
// A failed attempt returns the exact Manager so callers can confirm Stop.
func StartConfiguredMesh(ctx context.Context) (*Manager, bool, error) {
	p, configured, err := LoadConfiguredProfile()
	if err != nil || !configured {
		return nil, configured, err
	}
	m := NewManager()
	if err = m.Start(ctx, p); err != nil {
		return m, true, errors.New("configured isolated Tsubasa mesh could not start")
	}
	return m, true, nil
}
