// Package permission defines the capability keys that limit an operator account.
package permission

import (
	"encoding/json"
	"strings"
)

// Panel roles. Admins bypass capability checks; operators are limited to their set.
const (
	RoleAdmin    = "admin"
	RoleOperator = "operator"
)

// Capability keys. A family has a view key for reads and an edit key for writes.
const (
	DashboardView = "dashboard.view"
	InboundsView  = "inbounds.view"
	InboundsEdit  = "inbounds.edit"
	ClientsView   = "clients.view"
	ClientsEdit   = "clients.edit"
	NodesView     = "nodes.view"
	NodesEdit     = "nodes.edit"
	HostsView     = "hosts.view"
	HostsEdit     = "hosts.edit"
	XrayView      = "xray.view"
	XrayEdit      = "xray.edit"
	SettingsView  = "settings.view"
	SettingsEdit  = "settings.edit"
	AdminsView    = "admins.view"
	AdminsEdit    = "admins.edit"
	ExternalAppsView = "external_apps.view"
	ExternalAppsEdit = "external_apps.edit"
	TunnelsView      = "virtual_tunnels.view"
	TunnelsEdit      = "virtual_tunnels.edit"
	APIDocsView   = "api_docs.view"
)

// Keys is the canonical order used by the UI and by Encode.
var Keys = []string{
	DashboardView,
	InboundsView, InboundsEdit,
	ClientsView, ClientsEdit,
	NodesView, NodesEdit,
	HostsView, HostsEdit,
	XrayView, XrayEdit,
	SettingsView, SettingsEdit,
	AdminsView, AdminsEdit,
	ExternalAppsView, ExternalAppsEdit,
	TunnelsView, TunnelsEdit,
	APIDocsView,
}

// Set is a parsed capability collection.
type Set map[string]bool

// Parse decodes a stored JSON array, tolerating legacy or malformed values.
func Parse(raw string) Set {
	set := Set{}
	if strings.TrimSpace(raw) == "" {
		return set
	}
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return set
	}
	granted := map[string]bool{}
	for _, key := range keys {
		granted[key] = true
	}
	for _, key := range Keys {
		if granted[key] {
			set[key] = true
		}
	}
	return set
}

// Encode serialises only known keys, in canonical order, as a JSON array.
func Encode(set Set) string {
	keys := make([]string, 0, len(set))
	for _, key := range Keys {
		if set[key] {
			keys = append(keys, key)
		}
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return "[]"
	}
	return string(data)
}

// Has reports whether the set grants key.
func (s Set) Has(key string) bool { return s[key] }

// All returns every known capability.
func All() Set {
	set := Set{}
	for _, key := range Keys {
		set[key] = true
	}
	return set
}

// Allows reports whether a role/capability pair may perform key.
func Allows(role string, set Set, key string) bool {
	return role == RoleAdmin || set.Has(key)
}

// familyPrefixes maps the first API segment to its capability family.
var familyPrefixes = []struct {
	prefix string
	family string
}{
	{"/inbounds", "inbounds"},
	{"/clients", "clients"},
	{"/nodes", "nodes"},
	{"/hosts", "hosts"},
	{"/xray", "xray"},
	{"/subBalancers", "xray"},
	{"/realityWatch", "xray"},
	{"/setting", "settings"},
	{"/admins", "admins"},
	{"/externalApps", "external_apps"},
	{"/virtualTunnels", "virtual_tunnels"},
}

// readOverrides are GET routes whose payload is too sensitive for a viewer.
var readOverrides = map[string]string{
	"/server/getDb":         SettingsEdit,
	"/server/getConfigJson": SettingsEdit,
	"/server/getLogs":       SettingsEdit,
	"/server/getXrayLogs":   SettingsEdit,
	"/server/getMigration":  SettingsEdit,
}

// RelAPIPath strips the /panel/api prefix from a registered Gin route pattern.
func RelAPIPath(fullPath string) string {
	const marker = "/panel/api"
	_, after, ok := strings.Cut(fullPath, marker)
	if !ok {
		return ""
	}
	return after
}

// RequiredFor resolves a /panel/api-relative path and method to a capability.
// ok is false for unmapped routes, which restricted accounts must not reach.
func RequiredFor(rel, method string) (string, bool) {
	if rel == "/openapi.json" {
		return APIDocsView, true
	}
	if key, exists := readOverrides[rel]; exists && (method == "GET" || method == "HEAD") {
		return key, true
	}
	if rel == "/backuptotgbot" || rel == "/mcp" {
		return SettingsEdit, true
	}
	if strings.HasPrefix(rel, "/server") {
		if method == "GET" || method == "HEAD" {
			return DashboardView, true
		}
		return SettingsEdit, true
	}
	for _, entry := range familyPrefixes {
		if rel == entry.prefix || strings.HasPrefix(rel, entry.prefix+"/") {
			if method == "GET" || method == "HEAD" {
				return entry.family + ".view", true
			}
			return entry.family + ".edit", true
		}
	}
	return "", false
}
