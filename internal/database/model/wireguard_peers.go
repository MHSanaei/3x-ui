package model

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode"

	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
)

// WireguardPeersToClients makes a client of each peer of a WireGuard inbound in the core's own format, as
// the object its settings store and decoded. An unreadable peer is left out; used holds emails in lower case.
func WireguardPeersToClients(remark string, peers []any, used map[string]struct{}) (objects []any, clients []Client) {
	objects = make([]any, 0, len(peers))
	for i, raw := range peers {
		peer, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		email := wireguardPeerEmail(remark, peer, i, used)
		peer["email"] = email
		if sub, _ := peer["subId"].(string); strings.TrimSpace(sub) == "" {
			peer["subId"] = random.NumLower(16)
		}
		if _, ok := peer["enable"]; !ok {
			peer["enable"] = true
		}
		blob, err := json.Marshal(peer)
		if err != nil {
			continue
		}
		var client Client
		if json.Unmarshal(blob, &client) != nil {
			continue
		}
		used[strings.ToLower(email)] = struct{}{}
		objects = append(objects, peer)
		clients = append(clients, client)
	}
	return objects, clients
}

// wireguardPeerEmail keeps the peer's own name, else numbers it after the inbound, in the characters a
// client's email may have.
func wireguardPeerEmail(remark string, peer map[string]any, index int, used map[string]struct{}) string {
	base := strings.TrimSpace(remark)
	if base == "" {
		base = "wg"
	}
	suffix := strconv.Itoa(index + 1)
	if c, ok := peer["comment"].(string); ok && strings.TrimSpace(c) != "" {
		suffix = strings.TrimSpace(c)
	}
	email := base + "-" + suffix
	if own, ok := peer["email"].(string); ok && strings.Trim(own, ". ") != "" {
		email = strings.TrimSpace(own)
	}
	email = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return '-'
		}
		return r
	}, email)
	candidate := email
	for n := 2; ; n++ {
		if _, taken := used[strings.ToLower(candidate)]; !taken {
			return candidate
		}
		candidate = email + "-" + strconv.Itoa(n)
	}
}
