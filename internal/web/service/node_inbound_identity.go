package service

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func sameNodeInbound(ours, held *model.Inbound) bool {
	return ours.Port == held.Port && strings.TrimSpace(ours.Listen) == strings.TrimSpace(held.Listen) && sharesInboundIdentity(ours, held)
}

// sharesInboundIdentity recognises an inbound by a client credential both sides hold, or by the rest
// of its config when the node's copy has no client yet.
func sharesInboundIdentity(ours, held *model.Inbound) bool {
	theirs, clientless := inboundKeys(held)
	if len(theirs) == 0 || ours.Protocol != held.Protocol {
		return false
	}
	if clientless {
		return theirs[0] == inboundConfigKey(ours)
	}
	mine, _ := inboundKeys(ours)
	return sharesKey(mine, theirs)
}

func sharesKey(mine, theirs []string) bool {
	known := make(map[string]struct{}, len(mine))
	for _, key := range mine {
		known[key] = struct{}{}
	}
	return slices.ContainsFunc(theirs, func(key string) bool { _, shared := known[key]; return shared })
}

// inboundKeys are what a copy of an inbound is known by: its clients' credentials, or its config while it
// has no client. There are none when it cannot be read.
func inboundKeys(ib *model.Inbound) (keys []string, clientless bool) {
	clients, err := ParseInboundSettingsClients(ib.Settings)
	if err != nil {
		return nil, false
	}
	if len(clients) == 0 {
		if config := inboundConfigKey(ib); config != "" {
			keys = append(keys, config)
		}
		return keys, true
	}
	for _, c := range clients {
		if credential := rosterCredential(ib.Protocol, c); credential != "" {
			keys = append(keys, credential)
		}
	}
	return keys, false
}

// inboundConfigKey is the config a panel and its node share, empty when it has none. A protocol may have no
// stream settings, and whoever runs an MTProto inbound picks the port it is routed through.
func inboundConfigKey(ib *model.Inbound) string {
	if strings.TrimSpace(ib.Settings) == "" {
		return ""
	}
	config := make([]map[string]any, 0, 2)
	for _, raw := range []string{ib.Settings, ib.StreamSettings} {
		parsed := make(map[string]any)
		if strings.TrimSpace(raw) != "" && json.Unmarshal([]byte(raw), &parsed) != nil {
			return ""
		}
		config = append(config, parsed)
	}
	delete(config[0], "clients")
	delete(config[0], "routeXrayPort")
	key, _ := json.Marshal(config)
	return string(key)
}

// inboundIdentity is every key of ib as a digest: enough to know a copy of it by when ib itself is gone,
// without keeping its secrets.
func inboundIdentity(ib *model.Inbound) string {
	keys, clientless := inboundKeys(ib)
	if config := inboundConfigKey(ib); config != "" && !clientless {
		keys = append(keys, config)
	}
	return strings.Join(keyDigests(ib.Protocol, keys), " ")
}

func hasInboundIdentity(identity string, held *model.Inbound) bool {
	keys, _ := inboundKeys(held)
	return sharesKey(strings.Fields(identity), keyDigests(held.Protocol, keys))
}

func keyDigests(protocol model.Protocol, keys []string) []string {
	digests := make([]string, 0, len(keys))
	for _, key := range keys {
		sum := sha256.Sum256([]byte(string(protocol) + "\n" + key))
		digests = append(digests, base64.RawURLEncoding.EncodeToString(sum[:12]))
	}
	return digests
}
