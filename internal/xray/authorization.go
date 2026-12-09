package xray

import "encoding/json"

// authorizationKeys lists the access identities a handler grants. A credential
// rotation or peer rekey replaces the key, so the old one must not survive.
func authorizationKeys(inbound *InboundConfig) []string {
	if inbound == nil || inbound.Tag == "" {
		return nil
	}
	var settings struct {
		Clients  []map[string]any `json:"clients"`
		Peers    []map[string]any `json:"peers"`
		Accounts []map[string]any `json:"accounts"`
	}
	if json.Unmarshal(inbound.Settings, &settings) != nil {
		return nil
	}
	keys := make([]string, 0, len(settings.Clients)+len(settings.Peers))
	for _, client := range settings.Clients {
		keys = append(keys, clientAuthorizationKeys(inbound, client)...)
	}
	for _, peer := range settings.Peers {
		keys = append(keys, peerAuthorizationKeys(inbound, peer)...)
	}
	for _, account := range settings.Accounts {
		if key := accountAuthorizationKey(inbound, account); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// authorizationKeysForEmail returns only the keys an email owns on one handler.
func authorizationKeysForEmail(inbound *InboundConfig, email string) []string {
	if inbound == nil || email == "" {
		return nil
	}
	var settings struct {
		Clients  []map[string]any `json:"clients"`
		Peers    []map[string]any `json:"peers"`
		Accounts []map[string]any `json:"accounts"`
	}
	if json.Unmarshal(inbound.Settings, &settings) != nil {
		return nil
	}
	var keys []string
	for _, client := range settings.Clients {
		if clientEmail(client) != email {
			continue
		}
		keys = append(keys, clientAuthorizationKeys(inbound, client)...)
	}
	for _, peer := range settings.Peers {
		if clientEmail(peer) != email {
			continue
		}
		keys = append(keys, peerAuthorizationKeys(inbound, peer)...)
	}
	for _, account := range settings.Accounts {
		if clientEmail(account) != email {
			continue
		}
		if key := accountAuthorizationKey(inbound, account); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

func clientAuthorizationKeys(inbound *InboundConfig, client map[string]any) []string {
	// Every protocol authenticates with one of these fields, not with the email.
	var keys []string
	for _, field := range []string{"id", "password", "auth", "uuid"} {
		value, _ := client[field].(string)
		if value == "" {
			continue
		}
		keys = append(keys, accessKey(inbound, field, value))
	}
	return keys
}

func peerAuthorizationKeys(inbound *InboundConfig, peer map[string]any) []string {
	publicKey, _ := peer["publicKey"].(string)
	if publicKey == "" {
		return nil
	}
	// A changed pre-shared key makes the old key plus PSK pair unusable.
	preSharedKey, _ := peer["preSharedKey"].(string)
	return []string{accessKey(inbound, "peer", publicKey+"\x00"+preSharedKey)}
}

func accountAuthorizationKey(inbound *InboundConfig, account map[string]any) string {
	user, _ := account["user"].(string)
	pass, _ := account["pass"].(string)
	if user == "" && pass == "" {
		return ""
	}
	return accessKey(inbound, "account", user+"\x00"+pass)
}

func clientEmail(entry map[string]any) string {
	email, _ := entry["email"].(string)
	return email
}

func accessKey(inbound *InboundConfig, kind, value string) string {
	return inbound.Tag + "\x00" + inbound.Protocol + "\x00" + kind + "\x00" + value
}

func configAuthorizationKeys(cfg *Config) map[string]struct{} {
	keys := make(map[string]struct{})
	if cfg == nil {
		return keys
	}
	for i := range cfg.InboundConfigs {
		for _, key := range authorizationKeys(&cfg.InboundConfigs[i]) {
			keys[key] = struct{}{}
		}
	}
	return keys
}

// AuthorizationLost reports credentials oldCfg granted that newCfg no longer
// grants, excluding keys the process already confirmed it removed. An email
// that keeps its label but changes its credential is still a loss.
func AuthorizationLost(oldCfg, newCfg *Config, revoked func(string) bool) bool {
	if oldCfg == nil || newCfg == nil {
		return false
	}
	desired := configAuthorizationKeys(newCfg)
	for i := range oldCfg.InboundConfigs {
		for _, key := range authorizationKeys(&oldCfg.InboundConfigs[i]) {
			if _, still := desired[key]; still {
				continue
			}
			if revoked == nil || !revoked(key) {
				return true
			}
		}
	}
	return false
}
