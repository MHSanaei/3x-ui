package xray

import (
	"bytes"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/xtls/xray-core/infra/conf"
)

const ScopedRoutingProbeTag = "~3xui-routing-probe"

// ScopeTrafficRouting rewrites routing for the running core and records the tags
// used to test original user names against it.
func (c *Config) ScopeTrafficRouting(template []byte) {
	routing, hasRegexp, probes := scopeRoutingUsers(template, c.OutboundConfigs, c.InboundConfigs)
	c.RouterConfig, c.TrafficRoutingProbes = routing, probes
	c.TrafficRoutingTemplate = nil
	if hasRegexp {
		c.TrafficRoutingTemplate = template
	}
}

// NormalizeRoutingRuleKeys resolves case variants before the panel edits routing rules.
func (c *Config) NormalizeRoutingRuleKeys() {
	routing, rules, changed := decodeTrafficRouting(c.RouterConfig)
	if changed {
		c.RouterConfig = encodeTrafficRouting(routing, rules)
	}
}

// WithRetainedTrafficRoutingUsers keeps identities admitted by the same live
// inbound. Removing a credential can leave a Mux connection in the core. The
// routing-only identities are discarded when a fresh core starts.
func (c *Config) WithRetainedTrafficRoutingUsers(previous *Config) *Config {
	before := make(map[string]*InboundConfig, len(previous.InboundConfigs))
	for i := range previous.InboundConfigs {
		inbound := &previous.InboundConfigs[i]
		if inbound.TrafficInboundID > 0 {
			before[inbound.Tag] = inbound
		}
	}
	result := c
	for i := range c.InboundConfigs {
		inbound := &c.InboundConfigs[i]
		old := before[inbound.Tag]
		if old == nil || old.TrafficInboundID != inbound.TrafficInboundID ||
			(len(old.TrafficRoutingUsers) == 0 && bytes.Equal(old.Settings, inbound.Settings)) {
			continue
		}
		known := make(map[string]bool)
		for _, user := range inboundRoutingUsers(inbound) {
			known[user] = true
		}
		var retained []string
		for _, user := range inboundRoutingUsers(old) {
			if id, _ := SplitScopedClientEmail(user); id == inbound.TrafficInboundID && !known[user] {
				retained = append(retained, user)
				known[user] = true
			}
		}
		if len(retained) == 0 {
			continue
		}
		if result == c {
			copy := *c
			copy.InboundConfigs = slices.Clone(c.InboundConfigs)
			result = &copy
		}
		result.InboundConfigs[i].TrafficRoutingUsers = append(slices.Clone(inbound.TrafficRoutingUsers), retained...)
	}
	if result != c && len(result.TrafficRoutingTemplate) > 0 {
		result.ScopeTrafficRouting(result.TrafficRoutingTemplate)
	}
	return result
}

func scopeRoutingUsers(config, outbounds []byte, inbounds []InboundConfig) ([]byte, bool, map[string]string) {
	routing, rules, changed := decodeTrafficRouting(config)
	if routing == nil {
		return config, false, nil
	}
	var scoped map[string][]string
	var whole []string
	var loopbackUsers []string
	var projected []map[string]json.RawMessage
	var regexpRules bool
	usedTags := make(map[string]bool)
	for _, rule := range rules {
		var tag string
		if json.Unmarshal(rule["ruleTag"], &tag) == nil && tag != "" {
			usedTags[tag] = true
		}
		regexpRules = regexpRules || hasRegexpRoutingUser(routingStringList(rule["user"]))
	}
	loopbacks := routingLoopbackTags(outbounds)
	var probes map[string]string
	if regexpRules {
		tagUntaggedRoutingInbounds(inbounds)
		probes = scopedRoutingProbes(inbounds, loopbacks, rules)
	}
	for _, rule := range rules {
		tags := routingStringList(rule["inboundTag"])
		originalCount := len(tags)
		for _, tag := range tags {
			if probe := probes[tag]; probe != "" {
				tags = append(tags, probe)
			}
		}
		if len(tags) > originalCount {
			rule["inboundTag"], _ = json.Marshal(tags)
			changed = true
		}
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
				if probe := probes[inbound.Tag]; probe != "" {
					whole = append(whole, probe)
				}
				if inbound.TrafficInboundID > 0 {
					scoped[inbound.Tag] = inboundRoutingUsers(inbound)
				}
				if len(loopbacks) > 0 {
					if aliases, ok := scoped[inbound.Tag]; ok {
						loopbackUsers = append(loopbackUsers, aliases...)
					} else {
						loopbackUsers = append(loopbackUsers, inboundRoutingUsers(inbound)...)
					}
				}
			}
		}
		if hasRegexpRoutingUser(users) {
			if len(scoped) == 0 {
				projected = append(projected, rule)
				continue
			}
			changed = true
			projected = append(projected, scopeRegexpRoutingRule(rule, users, whole, scoped, loopbacks, loopbackUsers, usedTags)...)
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
		return config, regexpRules, probes
	}
	if projected == nil {
		projected = []map[string]json.RawMessage{}
	}
	return encodeTrafficRouting(routing, projected), regexpRules, probes
}

func decodeTrafficRouting(config []byte) (routing map[string]json.RawMessage, rules []map[string]json.RawMessage, changed bool) {
	var fields struct {
		Rules []json.RawMessage `json:"rules"`
	}
	if json.Unmarshal(config, &routing) != nil || json.Unmarshal(config, &fields) != nil {
		return nil, nil, false
	}
	for key := range routing {
		if key != "rules" && strings.EqualFold(key, "rules") {
			delete(routing, key)
			changed = true
		}
	}
	if fields.Rules != nil {
		rules = make([]map[string]json.RawMessage, 0, len(fields.Rules))
	}
	for _, raw := range fields.Rules {
		rule, normalized, err := decodeTrafficRoutingRule(raw)
		if err != nil {
			return nil, nil, false
		}
		rules = append(rules, rule)
		changed = changed || normalized
	}
	return routing, rules, changed
}

func encodeTrafficRouting(routing map[string]json.RawMessage, rules []map[string]json.RawMessage) []byte {
	routing["rules"], _ = json.Marshal(rules)
	result, _ := json.Marshal(routing)
	return result
}

func decodeTrafficRoutingRule(raw json.RawMessage) (map[string]json.RawMessage, bool, error) {
	var rule map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rule); err != nil {
		return nil, false, err
	}
	keys := []string{"user", "inboundTag", "ruleTag"}
	var changed bool
	for key := range rule {
		for _, canonical := range keys {
			if key != canonical && strings.EqualFold(key, canonical) {
				delete(rule, key)
				changed = true
				break
			}
		}
	}
	if !changed {
		return rule, false, nil
	}
	// Decode the fields this projection uses with the same Go JSON matching
	// as Xray, including the order of repeated keys.
	var fields struct {
		User       *conf.StringList `json:"user"`
		InboundTag *conf.StringList `json:"inboundTag"`
		conf.RouterRule
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false, err
	}
	for _, canonical := range keys {
		delete(rule, canonical)
	}
	if fields.User != nil {
		rule["user"], _ = json.Marshal(fields.User)
	}
	if fields.InboundTag != nil {
		rule["inboundTag"], _ = json.Marshal(fields.InboundTag)
	}
	if fields.RuleTag != "" {
		rule["ruleTag"], _ = json.Marshal(fields.RuleTag)
	}
	return rule, true, nil
}

// A probe mirrors the physical tag's constraints but takes the original email,
// even if no corresponding scoped user has been added to that inbound yet.
func scopedRoutingProbes(inbounds []InboundConfig, loopbacks map[string]bool, rules []map[string]json.RawMessage) map[string]string {
	usedTags := map[string]bool{ScopedRoutingProbeTag: true}
	maps.Copy(usedTags, loopbacks)
	for _, inbound := range inbounds {
		usedTags[inbound.Tag] = true
	}
	for _, rule := range rules {
		for _, tag := range routingStringList(rule["inboundTag"]) {
			usedTags[tag] = true
		}
	}
	probes := make(map[string]string)
	for _, inbound := range inbounds {
		if inbound.TrafficInboundID == 0 {
			continue
		}
		tag := ScopedRoutingProbeTag + "-" + inbound.Tag
		for usedTags[tag] {
			tag += "-"
		}
		usedTags[tag] = true
		probes[inbound.Tag] = tag
	}
	return probes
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
	return slices.ContainsFunc(users, isRegexpRoutingUser)
}

func isRegexpRoutingUser(user string) bool {
	return len(user) > len("regexp:") && strings.HasPrefix(user, "regexp:")
}

func routingLoopbackTags(outbounds []byte) map[string]bool {
	var entries []struct {
		Protocol string `json:"protocol"`
		Settings struct {
			InboundTag string `json:"inboundTag"`
		} `json:"settings"`
	}
	if json.Unmarshal(outbounds, &entries) != nil {
		return nil
	}
	tags := make(map[string]bool)
	for _, entry := range entries {
		if strings.EqualFold(entry.Protocol, "loopback") {
			tags[entry.Settings.InboundTag] = true
		}
	}
	return tags
}

func scopeRegexpRoutingRule(rule map[string]json.RawMessage, users, allTags []string,
	scoped map[string][]string, loopbacks map[string]bool, loopbackUsers []string, usedTags map[string]bool,
) []map[string]json.RawMessage {
	tags := routingStringList(rule["inboundTag"])
	explicitTags := len(tags) > 0
	var rawTags []string
	if !explicitTags {
		tags = allTags
		if !loopbacks[ScopedRoutingProbeTag] {
			rawTags = append(rawTags, ScopedRoutingProbeTag)
		}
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
	var matchedTags, matched, loopbackMatchTags []string
	appendMatches := func(names []string) bool {
		before := len(matched)
		for _, name := range names {
			_, email := SplitScopedClientEmail(name)
			if literals[email] || slices.ContainsFunc(patterns, func(p *regexp.Regexp) bool { return p.MatchString(email) }) {
				if isRegexpRoutingUser(name) {
					name = "regexp:^" + regexp.QuoteMeta(name) + "$"
				}
				matched = append(matched, name)
			}
		}
		return len(matched) > before
	}
	for _, tag := range tags {
		if loopbacks[tag] {
			if explicitTags && tag != "" {
				loopbackMatchTags = append(loopbackMatchTags, tag)
			}
			continue
		}
		aliases, isScoped := scoped[tag]
		if !isScoped {
			rawTags = append(rawTags, tag)
			continue
		}
		if appendMatches(aliases) {
			matchedTags = append(matchedTags, tag)
		}
	}
	// A loopback keeps the original user and replaces only the tag. A loopback
	// tag can carry both raw and scoped users, so compare their original names.
	if (!explicitTags && len(loopbacks) > 0) || len(loopbackMatchTags) > 0 {
		if appendMatches(loopbackUsers) {
			matchedTags = append(matchedTags, loopbackMatchTags...)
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
		aliasRule["user"], _ = json.Marshal(slices.Compact(matched))
		if explicitTags {
			slices.Sort(matchedTags)
			aliasRule["inboundTag"], _ = json.Marshal(slices.Compact(matchedTags))
		} else {
			delete(aliasRule, "inboundTag")
		}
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

func inboundRoutingUsers(inbound *InboundConfig) []string {
	type account struct {
		Email string `json:"email"`
		User  string `json:"user"`
	}
	users := slices.Clone(inbound.TrafficRoutingUsers)
	var settings struct {
		Email    string    `json:"email"`
		Accounts []account `json:"accounts"`
		Clients  []account `json:"clients"`
		Peers    []account `json:"peers"`
		Users    []account `json:"users"`
	}
	if json.Unmarshal(inbound.Settings, &settings) != nil {
		return users
	}
	if settings.Email != "" {
		users = append(users, settings.Email)
	}
	for _, entries := range [][]account{settings.Accounts, settings.Clients, settings.Peers, settings.Users} {
		for _, entry := range entries {
			name := entry.Email
			if name == "" {
				name = entry.User
			}
			if name != "" {
				users = append(users, name)
			}
		}
	}
	return users
}
