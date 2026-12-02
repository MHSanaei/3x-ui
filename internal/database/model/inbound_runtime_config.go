package model

import (
	"encoding/json"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func (i *Inbound) ScopedTrafficEmail(email string) string {
	switch i.Protocol {
	case VLESS, VMESS, Trojan, Shadowsocks, Hysteria, WireGuard:
		return xray.ScopedClientEmail(i.Id, email)
	default:
		// MASQUE uses this value as the HTTP Basic username and rejects colons.
		return email
	}
}

func (i *Inbound) GenXrayRuntimeInboundConfig() *xray.InboundConfig {
	config := i.GenXrayInboundConfig()
	if i.ScopedTrafficEmail("user") == "user" {
		return config
	}
	config.TrafficInboundID = i.Id
	var settings map[string]json.RawMessage
	if json.Unmarshal(config.Settings, &settings) != nil {
		return config
	}
	key := "clients"
	if i.Protocol == WireGuard {
		key = "peers"
	}
	var users []map[string]json.RawMessage
	if json.Unmarshal(settings[key], &users) != nil || len(users) == 0 {
		return config
	}
	for _, user := range users {
		var email string
		if json.Unmarshal(user["email"], &email) == nil && email != "" {
			user["email"], _ = json.Marshal(i.ScopedTrafficEmail(email))
		}
	}
	settings[key], _ = json.Marshal(users)
	config.Settings, _ = json.Marshal(settings)
	return config
}
