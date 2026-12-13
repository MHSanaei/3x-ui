// Package smproxy implements public SMProxy subscription metadata and import links.
package smproxy

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Header is a selected override; absent rows emit nothing, explicit empty/off values remain.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

//go:embed headers.json
var headerNamesJSON []byte

var allowedHeaders = func() map[string]bool {
	var names []string
	if err := json.Unmarshal(headerNamesJSON, &names); err != nil {
		panic(err)
	}
	out := map[string]bool{}
	for _, n := range names {
		out[n] = true
	}
	return out
}()

var ErrHeaders = errors.New("invalid SMProxy response headers")

// ParseHeaders validates public metadata, excluding transport and per-user
// traffic/HWID/group state, which come from the panel.
func ParseHeaders(raw string) ([]Header, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if len(raw) > 65536 {
		return nil, ErrHeaders
	}
	var headers []Header
	if err := json.Unmarshal([]byte(raw), &headers); err != nil || len(headers) > 64 {
		return nil, ErrHeaders
	}
	seen := map[string]bool{}
	for i := range headers {
		h := &headers[i]
		h.Name = strings.ToLower(strings.TrimSpace(h.Name))
		if !allowedHeaders[h.Name] || seen[h.Name] || len(h.Value) > 8192 || !utf8.ValidString(h.Value) {
			return nil, ErrHeaders
		}
		seen[h.Name] = true
		if textHeader(h.Name) && !strings.HasPrefix(h.Value, "base64:") && strings.ContainsFunc(h.Value, func(r rune) bool { return r > 126 || r == '\n' || r == '\r' }) {
			h.Value = "base64:" + base64.StdEncoding.EncodeToString([]byte(h.Value))
		}
		if strings.ContainsFunc(h.Value, func(r rune) bool { return unicode.IsControl(r) || r > 126 }) {
			return nil, ErrHeaders
		}
	}
	return headers, nil
}

func textHeader(name string) bool {
	switch name {
	case "s-appearance", "s-actions", "s-layout", "s-fonts", "s-settings", "profile-title", "s-title", "profile-description", "announce", "banner-text", "banner-button-text", "s-sitename", "sub-info-text", "sub-info-button-text", "sub-expire-button-text", "subscription-name":
		return true
	}
	return false
}

// Apply sends selected native headers after shared metadata. The receiving client
// validates active provider privileges; this package never creates a Provider ID.
func Apply(dst http.Header, headers []Header) {
	for _, h := range headers {
		dst.Set(h.Name, h.Value)
	}
}
