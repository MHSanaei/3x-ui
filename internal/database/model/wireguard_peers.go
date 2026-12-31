package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"unicode"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
)

// dropUnreadableWireguardPeers leaves out the peers the core cannot read, since one of them makes it refuse
// its whole config, and gives a bare address its prefix. Saves check new peers; stored rows predate that.
func dropUnreadableWireguardPeers(tag, settings string) (string, bool) {
	var parsed map[string]any
	if json.Unmarshal([]byte(settings), &parsed) != nil {
		return settings, false
	}
	peers, _ := parsed["peers"].([]any)
	kept := make([]any, 0, len(peers))
	changed := false
	for _, raw := range peers {
		// Anything but an object is left for the save check to name.
		if peer, ok := raw.(map[string]any); ok {
			completed, err := completeWireguardPeer(peer)
			if err != nil {
				if tag != "" {
					logger.Warningf("Inbound %q: leaving out WireGuard peer %v, which Xray-core cannot read: %v", tag, peer["email"], err)
				}
				changed = true
				continue
			}
			changed = changed || completed
		}
		kept = append(kept, raw)
	}
	if !changed {
		return settings, false
	}
	parsed["peers"] = kept
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return settings, false
	}
	return string(out), true
}

func completeWireguardPeer(peer map[string]any) (completed bool, err error) {
	publicKey, _ := peer["publicKey"].(string)
	if publicKey == "" {
		return false, errors.New("no public key")
	}
	if _, err := wireguard.KeyToHex(publicKey); err != nil {
		return false, fmt.Errorf("public key: %w", err)
	}
	presharedKey, _ := peer["preSharedKey"].(string)
	if _, err := wireguard.KeyToHex(presharedKey); err != nil {
		return false, fmt.Errorf("preshared key: %w", err)
	}
	addresses, _ := peer["allowedIPs"].([]any)
	for i, raw := range addresses {
		entry, _ := raw.(string)
		if _, err := netip.ParsePrefix(entry); err == nil {
			continue
		}
		address, err := netip.ParseAddr(strings.TrimSpace(entry))
		if err != nil {
			return false, fmt.Errorf("allowedIPs: %w", err)
		}
		addresses[i] = netip.PrefixFrom(address, address.BitLen()).String()
		completed = true
	}
	return completed, nil
}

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
