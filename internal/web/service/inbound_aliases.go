package service

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// usersKey is the name each protocol's account list is stored under. The core also calls all of them
// "users", which no panel reader knows and an older core ignores.
var usersKey = map[model.Protocol]string{
	model.HTTP:        "accounts",
	model.Mixed:       "accounts",
	model.VLESS:       "clients",
	model.VMESS:       "clients",
	model.Trojan:      "clients",
	model.Shadowsocks: "clients",
	model.Hysteria:    "clients",
	model.MASQUE:      "clients",
}

// canonicalizeSettingsNames stores posted settings under the names, and in the spellings, every
// panel reader looks for.
func canonicalizeSettingsNames(inbound *model.Inbound) {
	switch inbound.Protocol {
	case model.Tunnel:
		canonicalizeTunnelTarget(inbound)
	case model.Shadowsocks:
		canonicalizeSettingsUsers(inbound)
		canonicalizeShadowsocksServer(inbound)
	default:
		canonicalizeSettingsUsers(inbound)
	}
}

// adoptWireguardPeers makes clients of the peers a WireGuard inbound was posted with: the panel manages,
// lists and exports clients only. A push keeps them, since its master names the clients.
func (s *InboundService) adoptWireguardPeers(inbound *model.Inbound) error {
	if inbound.Protocol != model.WireGuard || s.FromNodeSync {
		return nil
	}
	var settings map[string]any
	if json.Unmarshal([]byte(inbound.Settings), &settings) != nil {
		return nil
	}
	peers, _ := settings["peers"].([]any)
	if clients, _ := settings["clients"].([]any); len(peers) == 0 || len(clients) > 0 {
		return nil
	}
	var emails []string
	if err := database.GetDB().Model(&model.ClientRecord{}).Pluck("email", &emails).Error; err != nil {
		return err
	}
	used := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		used[strings.ToLower(email)] = struct{}{}
	}
	objects, _ := model.WireguardPeersToClients(inbound.Remark, peers, used)
	if len(objects) != len(peers) {
		// The build check names what is wrong with the peer.
		return nil
	}
	delete(settings, "peers")
	settings["clients"] = objects
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	inbound.Settings = string(out)
	return nil
}

func canonicalizeTunnelTarget(inbound *model.Inbound) {
	var settings map[string]any
	if json.Unmarshal([]byte(inbound.Settings), &settings) != nil {
		return
	}
	renamed := model.RenameTunnelKeys(settings)
	if !useCanonicalNetworkList(settings, "allowedNetwork") && !renamed {
		return
	}
	if out, err := json.MarshalIndent(settings, "", "  "); err == nil {
		inbound.Settings = string(out)
	}
}

// canonicalizeShadowsocksServer decodes only the server's own values: the client list can be long.
func canonicalizeShadowsocksServer(inbound *model.Inbound) {
	var settings map[string]json.RawMessage
	var server map[string]any
	if json.Unmarshal([]byte(inbound.Settings), &settings) != nil {
		return
	}
	own, _ := json.Marshal(map[string]json.RawMessage{"method": settings["method"], "network": settings["network"]})
	if json.Unmarshal(own, &server) != nil {
		return
	}
	respelled := useCanonicalShadowsocksMethod(server)
	if !useCanonicalNetworkList(server, "network") && !respelled {
		return
	}
	for key, value := range server {
		if value != nil {
			settings[key], _ = json.Marshal(value)
		}
	}
	if out, err := json.MarshalIndent(settings, "", "  "); err == nil {
		inbound.Settings = string(out)
	}
}

// useCanonicalNetworkList turns the core's list, an array or one string in any order and letter case,
// into the panel's "tcp", "udp" or "tcp,udp".
func useCanonicalNetworkList(settings map[string]any, key string) bool {
	var given []string
	switch value := settings[key].(type) {
	case string:
		given = strings.Split(strings.ToLower(value), ",")
	case []any:
		for _, entry := range value {
			name, _ := entry.(string)
			given = append(given, strings.ToLower(name))
		}
	}
	var names []string
	for _, name := range []string{"tcp", "udp"} {
		if slices.Contains(given, name) {
			names = append(names, name)
		}
	}
	canonical := strings.Join(names, ",")
	if canonical == "" || settings[key] == any(canonical) {
		return false
	}
	settings[key] = canonical
	return true
}

// shadowsocksMethodAliases are names the core takes for a method that clients know by another one.
var shadowsocksMethodAliases = map[string]string{
	"aead_aes_128_gcm":        "aes-128-gcm",
	"aead_aes_256_gcm":        "aes-256-gcm",
	"aead_chacha20_poly1305":  "chacha20-ietf-poly1305",
	"aead_xchacha20_poly1305": "xchacha20-ietf-poly1305",
	"xchacha20-poly1305":      "xchacha20-ietf-poly1305",
}

func canonicalShadowsocksMethod(method string) string {
	method = strings.ToLower(method)
	if alias, ok := shadowsocksMethodAliases[method]; ok {
		return alias
	}
	return method
}

// ShadowsocksClientMethod names a method for client apps. "chacha20-poly1305" is stored as the
// panel's form offers it, but mihomo and sing-box know only the ietf name.
func ShadowsocksClientMethod(method string) string {
	method = canonicalShadowsocksMethod(method)
	if method == "chacha20-poly1305" {
		return "chacha20-ietf-poly1305"
	}
	return method
}

func useCanonicalShadowsocksMethod(settings map[string]any) bool {
	method, _ := settings["method"].(string)
	canonical := canonicalShadowsocksMethod(method)
	if canonical == method {
		return false
	}
	settings["method"] = canonical
	return true
}

// canonicalizeSettingsUsers stores a posted "users" list under the panel's own name. As in the core,
// a list already there under that name wins.
func canonicalizeSettingsUsers(inbound *model.Inbound) {
	key, ok := usersKey[inbound.Protocol]
	if !ok || !strings.Contains(inbound.Settings, `"users"`) {
		return
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(inbound.Settings), &settings) != nil {
		return
	}
	users, ok := settings["users"]
	if !ok {
		return
	}
	delete(settings, "users")
	if isJSONNull(settings[key]) && !isJSONNull(users) {
		settings[key] = users
	}
	if out, err := json.MarshalIndent(settings, "", "  "); err == nil {
		inbound.Settings = string(out)
	}
}

func isJSONNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

// canonicalizeStreamNetworkKey rewrites a stream to the names every panel reader looks for: "network"
// for "method", tcp for raw, tls for TLS, and so on. The core's own precedence decides.
func canonicalizeStreamNetworkKey(streamSettings string) string {
	return canonicalizeStream(streamSettings, useCanonicalStreamNames)
}

// useCanonicalSecurity matters beyond looks: a link for "TLS" was built as one without TLS.
func useCanonicalSecurity(stream map[string]any) bool {
	changed := false
	if security, ok := stream["security"].(string); ok {
		if canonical := cmp.Or(strings.ToLower(security), "none"); canonical != security {
			stream["security"] = canonical
			changed = true
		}
	}
	tls, _ := stream["tlsSettings"].(map[string]any)
	if alpn, ok := tls["alpn"].(string); ok {
		names := []any{}
		for name := range strings.SplitSeq(alpn, ",") {
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, name)
			}
		}
		tls["alpn"] = names
		changed = true
	}
	return changed
}

// useCanonicalHTTPHeader stores the lists of RAW's HTTP camouflage as lists: the core also reads each
// as one string, where a link found no path.
func useCanonicalHTTPHeader(header any) bool {
	fields, _ := header.(map[string]any)
	changed := false
	if kind, _ := fields["type"].(string); kind != strings.ToLower(kind) {
		fields["type"] = strings.ToLower(kind)
		changed = true
	}
	for _, key := range []string{"request", "response"} {
		message, _ := fields[key].(map[string]any)
		headers, _ := message["headers"].(map[string]any)
		if useStringList(message, "path") {
			changed = true
		}
		for name := range headers {
			if useStringList(headers, name) {
				changed = true
			}
		}
	}
	return changed
}

// useStringList turns one comma-separated string into the list the core reads it as.
func useStringList(fields map[string]any, key string) bool {
	joined, ok := fields[key].(string)
	if !ok {
		return false
	}
	list := []any{}
	for value := range strings.SplitSeq(joined, ",") {
		list = append(list, value)
	}
	fields[key] = list
	return true
}

// nameDefaultTransport names the RAW transport the core runs when a stream names none. Tunnel and
// WireGuard inbounds offer no choice, and theirs stays unnamed.
func nameDefaultTransport(protocol model.Protocol, stream map[string]any) bool {
	switch protocol {
	case model.VMESS, model.VLESS, model.Trojan, model.Shadowsocks:
	default:
		return false
	}
	if len(stream) == 0 || stream["network"] != nil {
		return false
	}
	stream["network"] = "tcp"
	return true
}

func useCanonicalStreamNames(stream map[string]any) bool {
	changed := useCanonicalSecurity(stream)
	if method, _ := stream["method"].(string); method != "" {
		stream["network"] = method
		delete(stream, "method")
		changed = true
	}
	if network, _ := stream["network"].(string); network != "" {
		if canonical := common.CanonicalTransport(network); canonical != network {
			stream["network"] = canonical
			changed = true
		}
	}
	if raw, ok := stream["rawSettings"]; ok {
		if raw != nil {
			stream["tcpSettings"] = raw
		}
		delete(stream, "rawSettings")
		changed = true
	}
	if stream["network"] == nil && stream["tcpSettings"] != nil {
		stream["network"] = "tcp"
		changed = true
	}
	if tcp, _ := stream["tcpSettings"].(map[string]any); useCanonicalHTTPHeader(tcp["header"]) {
		changed = true
	}
	if split, ok := stream["splithttpSettings"]; ok {
		if stream["xhttpSettings"] == nil && split != nil {
			stream["xhttpSettings"] = split
		}
		delete(stream, "splithttpSettings")
		changed = true
	}
	xhttp, _ := stream["xhttpSettings"].(map[string]any)
	extra, _ := xhttp["extra"].(map[string]any)
	for _, settings := range []map[string]any{xhttp, extra} {
		if download, ok := settings["downloadSettings"].(map[string]any); ok && useCanonicalStreamNames(download) {
			changed = true
		}
	}
	return changed
}
