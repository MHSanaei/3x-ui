package xray

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

func ScopeRoutingUsers(config []byte, inbounds []InboundConfig) []byte {
	var routing map[string]json.RawMessage
	var rules []map[string]json.RawMessage
	if json.Unmarshal(config, &routing) != nil || json.Unmarshal(routing["rules"], &rules) != nil {
		return config
	}
	var aliases map[string]string
	changed := false
	for _, rule := range rules {
		var users []string
		if json.Unmarshal(rule["user"], &users) != nil || len(users) == 0 {
			continue
		}
		if aliases == nil {
			aliases = scopedRoutingAliases(inbounds)
		}
		expanded := slices.Clone(users)
		for _, user := range users {
			if user == "" {
				continue
			}
			if pattern, ok := strings.CutPrefix(user, "regexp:"); ok && pattern != "" {
				if compiled, err := regexp.Compile(pattern); err == nil {
					for alias, email := range aliases {
						if compiled.MatchString(email) {
							expanded = append(expanded, alias)
						}
					}
				}
				continue
			}
			expanded = append(expanded, "regexp:^"+regexp.QuoteMeta(clientTrafficPrefix)+`[1-9][0-9]*:`+regexp.QuoteMeta(user)+"$")
			for alias, email := range aliases {
				if email == user && !strings.Contains(alias, ":") {
					expanded = append(expanded, alias)
				}
			}
		}
		if len(expanded) != len(users) {
			slices.Sort(expanded)
			rule["user"], _ = json.Marshal(slices.Compact(expanded))
			changed = true
		}
	}
	if !changed {
		return config
	}
	routing["rules"], _ = json.Marshal(rules)
	result, _ := json.Marshal(routing)
	return result
}

func scopedRoutingAliases(inbounds []InboundConfig) map[string]string {
	aliases := make(map[string]string)
	for _, inbound := range inbounds {
		var settings map[string]json.RawMessage
		if json.Unmarshal(inbound.Settings, &settings) != nil {
			continue
		}
		for _, key := range []string{"clients", "peers", "accounts"} {
			var entries []struct {
				Email string `json:"email"`
				User  string `json:"user"`
			}
			if json.Unmarshal(settings[key], &entries) != nil {
				continue
			}
			for _, entry := range entries {
				alias := entry.Email
				if key == "accounts" {
					alias = entry.User
				}
				if id, email := SplitScopedClientEmail(alias); id > 0 {
					aliases[alias] = email
				}
			}
		}
	}
	return aliases
}
