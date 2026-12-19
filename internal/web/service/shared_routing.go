package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The panel reads these rule keys in this spelling only, while the core matches them in
// any letter case: another spelling would slip past the checks and still reach the core.
var panelReadRuleKeys = []string{"inboundTag", "enabled", "comment", "type", "outboundTag", "balancerTag"}

const (
	maxSharedRoutingRules = 200
	maxSharedRoutingBytes = 256 << 10
)

// ActiveSharedRoutingRules validates the rule list a master shares with its nodes and
// returns the rules a node runs: the enabled ones, without the editor's own keys.
func ActiveSharedRoutingRules(raw []byte) ([]map[string]any, error) {
	if len(raw) > maxSharedRoutingBytes {
		return nil, errors.New("shared routing rules are larger than 256 KiB")
	}
	var entries []json.RawMessage
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) || json.Unmarshal(raw, &entries) != nil {
		return nil, errors.New("shared routing rules must be a JSON array")
	}
	if len(entries) > maxSharedRoutingRules {
		return nil, fmt.Errorf("at most %d shared routing rules are allowed", maxSharedRoutingRules)
	}
	active := make([]map[string]any, 0, len(entries))
	for i, entry := range entries {
		var rule map[string]any
		if json.Unmarshal(entry, &rule) != nil || rule == nil {
			return nil, fmt.Errorf("rule %d must be an object", i+1)
		}
		for key := range rule {
			for _, canonical := range panelReadRuleKeys {
				if key != canonical && strings.EqualFold(key, canonical) {
					return nil, fmt.Errorf("rule %d: write %q as %q", i+1, key, canonical)
				}
			}
		}
		if _, tagged := rule["inboundTag"]; tagged {
			return nil, fmt.Errorf("rule %d: inboundTag cannot be used, inbound tags differ on every node", i+1)
		}
		if kind, typed := rule["type"]; typed && kind != "field" {
			return nil, fmt.Errorf(`rule %d: "type" must be "field"`, i+1)
		}
		enabled := true
		if value, set := rule["enabled"]; set {
			flag, ok := value.(bool)
			if !ok {
				return nil, fmt.Errorf(`rule %d: "enabled" must be true or false`, i+1)
			}
			enabled = flag
		}
		if !enabled {
			continue
		}
		outbound, _ := rule["outboundTag"].(string)
		balancer, _ := rule["balancerTag"].(string)
		if outbound == "" && balancer == "" {
			return nil, fmt.Errorf("rule %d needs an outboundTag or a balancerTag", i+1)
		}
		delete(rule, "enabled")
		delete(rule, "comment")
		active = append(active, rule)
	}
	return active, nil
}

// SharedRoutingHash names one set of active rules; no rules is the empty hash, so
// "nothing to run" compares equal to a node that holds nothing.
func SharedRoutingHash(rules []map[string]any) string {
	if len(rules) == 0 {
		return ""
	}
	canonical, err := json.Marshal(rules)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}
