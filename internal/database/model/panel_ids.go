package model

import (
	"encoding/json"
	"strings"
)

const (
	hostRuleIdsKey       = "clientHostRuleIds"
	addressesByInboundID = "allowedIPsByInbound"
)

// ForOtherPanel leaves out what names a client's inbounds and host rules by the row ids of this panel,
// which are those of something else on another one.
func (c Client) ForOtherPanel() Client {
	c.ClientHostRuleIds, c.AllowedIPsByInbound = nil, nil
	return c
}

// SettingsForOtherPanel is Client.ForOtherPanel for the client entries of settings, and tells which host rules
// they named, by email.
func SettingsForOtherPanel(settings string) (string, map[string][]int) {
	if !strings.Contains(settings, hostRuleIdsKey) && !strings.Contains(settings, addressesByInboundID) {
		return settings, nil
	}
	var fields map[string]json.RawMessage
	var clients []map[string]json.RawMessage
	if json.Unmarshal([]byte(settings), &fields) != nil || json.Unmarshal(fields["clients"], &clients) != nil {
		return settings, nil
	}
	var hostRules map[string][]int
	named := false
	for _, client := range clients {
		if raw, ok := client[hostRuleIdsKey]; ok {
			var ids []int
			var email string
			if json.Unmarshal(raw, &ids) == nil && json.Unmarshal(client["email"], &email) == nil && len(ids) > 0 {
				if hostRules == nil {
					hostRules = make(map[string][]int)
				}
				hostRules[email] = ids
			}
			delete(client, hostRuleIdsKey)
			named = true
		}
		if _, ok := client[addressesByInboundID]; ok {
			delete(client, addressesByInboundID)
			named = true
		}
	}
	if !named {
		return settings, nil
	}
	entries, err := json.Marshal(clients)
	if err != nil {
		return settings, nil
	}
	fields["clients"] = entries
	rest, err := json.Marshal(fields)
	if err != nil {
		return settings, nil
	}
	return string(rest), hostRules
}
