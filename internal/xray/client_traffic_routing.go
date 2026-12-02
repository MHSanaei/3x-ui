package xray

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/xtls/xray-core/infra/conf"
)

const ScopedRoutingProbeTag = "~3xui-routing-probe"

// ScopeRoutingUsers rewrites routing for the running config. It assigns private tags
// to untagged template inbounds when Xray needs to distinguish raw and scoped users.
func ScopeRoutingUsers(config []byte, inbounds []InboundConfig) ([]byte, bool) {
	var routing map[string]json.RawMessage
	var rules []map[string]json.RawMessage
	if json.Unmarshal(config, &routing) != nil || json.Unmarshal(routing["rules"], &rules) != nil {
		return config, false
	}
	var scoped map[string][]string
	var whole []string
	var projected []map[string]json.RawMessage
	var changed, regexpRules bool
	usedTags := make(map[string]bool)
	for _, rule := range rules {
		var tag string
		if json.Unmarshal(rule["ruleTag"], &tag) == nil && tag != "" {
			usedTags[tag] = true
		}
		regexpRules = regexpRules || hasRegexpRoutingUser(routingStringList(rule["user"]))
	}
	if regexpRules {
		tagUntaggedRoutingInbounds(inbounds)
	}
	for _, rule := range rules {
		users := routingStringList(rule["user"])
		if len(users) == 0 {
			projected = append(projected, rule)
			continue
		}
		if scoped == nil {
			scoped = make(map[string][]string)
			for i := range inbounds {
				inbound := &inbounds[i]
				whole = append(whole, inbound.Tag)
				if inbound.TrafficInboundID > 0 {
					scoped[inbound.Tag] = inboundRoutingAliases(inbound)
				}
			}
		}
		if hasRegexpRoutingUser(users) {
			if len(scoped) == 0 {
				projected = append(projected, rule)
				continue
			}
			changed = true
			projected = append(projected, scopeRegexpRoutingRule(rule, users, whole, scoped, usedTags)...)
			continue
		}
		expanded := slices.Clone(users)
		for _, user := range users {
			if user == "" {
				continue
			}
			expanded = append(expanded, "regexp:^"+regexp.QuoteMeta(clientTrafficPrefix)+`[1-9][0-9]*:`+regexp.QuoteMeta(user)+"$")
			for _, aliases := range scoped {
				for _, alias := range aliases {
					_, email := SplitScopedClientEmail(alias)
					if email == user && !strings.Contains(alias, ":") {
						expanded = append(expanded, alias)
					}
				}
			}
		}
		if len(expanded) != len(users) {
			slices.Sort(expanded)
			rule["user"], _ = json.Marshal(slices.Compact(expanded))
			changed = true
		}
		projected = append(projected, rule)
	}
	if !changed {
		return config, regexpRules
	}
	if projected == nil {
		projected = []map[string]json.RawMessage{}
	}
	routing["rules"], _ = json.Marshal(projected)
	result, _ := json.Marshal(routing)
	return result, regexpRules
}

func tagUntaggedRoutingInbounds(inbounds []InboundConfig) {
	usedTags := make(map[string]bool, len(inbounds))
	for _, inbound := range inbounds {
		usedTags[inbound.Tag] = true
	}
	nextID := 0
	for i := range inbounds {
		if inbounds[i].Tag != "" {
			continue
		}
		for {
			nextID++
			tag := "~3xui-untagged-" + strconv.Itoa(nextID)
			if !usedTags[tag] {
				inbounds[i].Tag = tag
				break
			}
		}
	}
}

func routingStringList(raw json.RawMessage) []string {
	var values conf.StringList
	_ = json.Unmarshal(raw, &values)
	return []string(values)
}

func hasRegexpRoutingUser(users []string) bool {
	return slices.ContainsFunc(users, func(user string) bool {
		return len(user) > len("regexp:") && strings.HasPrefix(user, "regexp:")
	})
}

func scopeRegexpRoutingRule(rule map[string]json.RawMessage, users, allTags []string,
	scoped map[string][]string, usedTags map[string]bool,
) []map[string]json.RawMessage {
	tags := routingStringList(rule["inboundTag"])
	var rawTags []string
	if len(tags) == 0 {
		tags = allTags
		rawTags = append(rawTags, ScopedRoutingProbeTag)
	}
	var patterns []*regexp.Regexp
	literals := make(map[string]bool)
	for _, user := range users {
		if pattern, ok := strings.CutPrefix(user, "regexp:"); ok && pattern != "" {
			if compiled, err := regexp.Compile(pattern); err == nil {
				patterns = append(patterns, compiled)
			}
		} else {
			literals[user] = true
		}
	}
	var scopedTags, matched []string
	for _, tag := range tags {
		aliases, isScoped := scoped[tag]
		if !isScoped {
			rawTags = append(rawTags, tag)
			continue
		}
		for _, alias := range aliases {
			_, email := SplitScopedClientEmail(alias)
			if literals[email] || slices.ContainsFunc(patterns, func(p *regexp.Regexp) bool { return p.MatchString(email) }) {
				matched = append(matched, alias)
				scopedTags = append(scopedTags, tag)
			}
		}
	}
	var projected []map[string]json.RawMessage
	if len(rawTags) > 0 {
		raw := maps.Clone(rule)
		raw["inboundTag"], _ = json.Marshal(rawTags)
		projected = append(projected, raw)
	}
	if len(matched) > 0 {
		aliasRule := maps.Clone(rule)
		slices.Sort(matched)
		slices.Sort(scopedTags)
		aliasRule["user"], _ = json.Marshal(slices.Compact(matched))
		aliasRule["inboundTag"], _ = json.Marshal(slices.Compact(scopedTags))
		var tag string
		if len(rawTags) > 0 && json.Unmarshal(aliasRule["ruleTag"], &tag) == nil && tag != "" {
			tag += "-scoped"
			for usedTags[tag] {
				tag += "-scoped"
			}
			usedTags[tag] = true
			aliasRule["ruleTag"], _ = json.Marshal(tag)
		}
		projected = append(projected, aliasRule)
	}
	return projected
}

func inboundRoutingAliases(inbound *InboundConfig) []string {
	aliases := slices.Clone(inbound.TrafficRoutingUsers)
	var settings map[string]json.RawMessage
	if json.Unmarshal(inbound.Settings, &settings) != nil {
		return aliases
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
			if id, _ := SplitScopedClientEmail(alias); id == inbound.TrafficInboundID {
				aliases = append(aliases, alias)
			}
		}
	}
	return aliases
}
