package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const balancerLoopbackPrefix = "_bl_"

// unavailableTargets names what a disabled outbound takes out of the generated config:
// itself, the chains dialing through it, and the balancers it leaves without a member.
type unavailableTargets struct {
	outbounds map[string]bool
	balancers map[string]bool
}

// IsOutboundDisabled reports the panel-only `enabled: false` switch. A generated balancer
// loopback has no switch: its balancer's fallback depends on it.
func IsOutboundDisabled(raw json.RawMessage) bool {
	var outbound map[string]any
	return json.Unmarshal(raw, &outbound) == nil && outboundDisabled(outbound)
}

func outboundDisabled(outbound map[string]any) bool {
	enabled, isBool := outbound["enabled"].(bool)
	tag, _ := outbound["tag"].(string)
	return isBool && !enabled && !strings.HasPrefix(tag, balancerLoopbackPrefix)
}

// dropDisabledOutbounds removes the disabled outbounds and the `enabled` key, which the core does
// not know, and returns the removed tags. The stored template keeps both.
func dropDisabledOutbounds(cfg *xray.Config) map[string]bool {
	var outbounds []any
	if json.Unmarshal(cfg.OutboundConfigs, &outbounds) != nil {
		return nil
	}
	disabled := map[string]bool{}
	kept := make([]any, 0, len(outbounds))
	changed := false
	for _, item := range outbounds {
		outbound, ok := item.(map[string]any)
		if !ok {
			kept = append(kept, item)
			continue
		}
		if outboundDisabled(outbound) {
			if tag, _ := outbound["tag"].(string); tag != "" {
				disabled[tag] = true
			}
			changed = true
			continue
		}
		if _, exists := outbound["enabled"]; exists {
			delete(outbound, "enabled")
			changed = true
		}
		kept = append(kept, outbound)
	}
	if !changed {
		return nil
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil
	}
	cfg.OutboundConfigs = json_util.RawMessage(encoded)
	return disabled
}

// suppressUnavailableTargets takes everything that depends on a disabled outbound out of cfg, as
// if each dependent rule were disabled too. It runs once the outbound list is complete.
func suppressUnavailableTargets(cfg *xray.Config, disabled map[string]bool, reverseTags []string) (unavailableTargets, error) {
	gone := unavailableTargets{outbounds: map[string]bool{}, balancers: map[string]bool{}}
	if len(disabled) == 0 {
		return gone, nil
	}
	var outbounds []any
	if len(cfg.OutboundConfigs) > 0 {
		if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
			return gone, err
		}
	}
	routing := map[string]any{}
	if len(cfg.RouterConfig) > 0 {
		if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
			return gone, err
		}
	}
	rules, _ := routing["rules"].([]any)
	balancers, _ := routing["balancers"].([]any)

	available := map[string]bool{}
	for _, tag := range reverseTags {
		available[tag] = true
	}
	for _, item := range outbounds {
		if tag := stringField(item, "tag"); tag != "" {
			available[tag] = true
		}
	}
	for tag := range disabled {
		// A tag another enabled outbound carries is still served.
		if !available[tag] {
			gone.outbounds[tag] = true
		}
	}

	// A lost chain can empty a balancer whose loopback is another balancer's fallback.
	for changed := true; changed; {
		changed = false
		for _, item := range outbounds {
			tag := stringField(item, "tag")
			if tag == "" || gone.outbounds[tag] {
				continue
			}
			if dialsThrough(item, gone.outbounds) || feedsLostBalancer(tag, rules, gone.balancers) {
				gone.outbounds[tag] = true
				delete(available, tag)
				changed = true
			}
		}
		for _, item := range balancers {
			tag := stringField(item, "tag")
			if tag != "" && !gone.balancers[tag] && balancerLost(item, available, gone.outbounds) {
				gone.balancers[tag] = true
				changed = true
			}
		}
	}

	keptOutbounds := make([]any, 0, len(outbounds))
	for _, item := range outbounds {
		// An untagged chain has no name to route to, but it could still be the default outbound.
		if !gone.outbounds[stringField(item, "tag")] && !dialsThrough(item, gone.outbounds) {
			keptOutbounds = append(keptOutbounds, item)
		}
	}
	encoded, err := json.Marshal(keptOutbounds)
	if err != nil {
		return gone, err
	}
	cfg.OutboundConfigs = json_util.RawMessage(encoded)
	if len(rules) == 0 && len(balancers) == 0 {
		return gone, nil
	}
	if len(rules) > 0 {
		keptRules := make([]any, 0, len(rules))
		for _, item := range rules {
			if !ruleTargetLost(item, gone) {
				keptRules = append(keptRules, item)
			}
		}
		routing["rules"] = keptRules
	}
	if len(balancers) > 0 {
		keptBalancers := make([]any, 0, len(balancers))
		for _, item := range balancers {
			if !gone.balancers[stringField(item, "tag")] {
				keptBalancers = append(keptBalancers, item)
			}
		}
		routing["balancers"] = keptBalancers
	}
	encoded, err = json.Marshal(routing)
	if err != nil {
		return gone, err
	}
	cfg.RouterConfig = json_util.RawMessage(encoded)
	return gone, nil
}

func stringField(item any, key string) string {
	object, _ := item.(map[string]any)
	value, _ := object[key].(string)
	return value
}

// dialsThrough finds a dialerProxy naming one of tags at any depth (xhttp downloadSettings and
// ECH carry their own sockopt), with the key matched case-folded like the core does.
func dialsThrough(value any, tags map[string]bool) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if tag, ok := child.(string); ok && strings.EqualFold(key, "dialerProxy") && tags[tag] {
				return true
			}
			if dialsThrough(child, tags) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if dialsThrough(child, tags) {
				return true
			}
		}
	}
	return false
}

func feedsLostBalancer(tag string, rules []any, lost map[string]bool) bool {
	if !strings.HasPrefix(tag, balancerLoopbackPrefix) {
		return false
	}
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		inboundTags, _ := rule["inboundTag"].([]any)
		for _, inboundTag := range inboundTags {
			if inboundTag == tag && lost[stringField(rule, "balancerTag")] {
				return true
			}
		}
	}
	return false
}

// balancerLost reports a balancer that a disabled outbound left with nothing to pick: the core
// would hand its traffic to the default outbound instead of refusing it.
func balancerLost(item any, available, gone map[string]bool) bool {
	balancer, _ := item.(map[string]any)
	if fallback := stringField(balancer, "fallbackTag"); fallback != "" && !gone[fallback] {
		return false
	}
	selectors, _ := balancer["selector"].([]any)
	lostMember := false
	for _, raw := range selectors {
		selector, ok := raw.(string)
		if !ok {
			continue
		}
		if anyTagHasPrefix(available, selector) {
			return false
		}
		lostMember = lostMember || anyTagHasPrefix(gone, selector)
	}
	return lostMember
}

func anyTagHasPrefix(tags map[string]bool, prefix string) bool {
	for tag := range tags {
		if strings.HasPrefix(tag, prefix) {
			return true
		}
	}
	return false
}

// The core reads outboundTag first, so a balancerTag beside it is unused.
func ruleTargetLost(item any, gone unavailableTargets) bool {
	if tag := stringField(item, "outboundTag"); tag != "" {
		return gone.outbounds[tag]
	}
	return gone.balancers[stringField(item, "balancerTag")]
}

// reverseTagsOf lists the outbound tags the core registers for VLESS clients with a reverse portal.
func reverseTagsOf(settings []byte) []string {
	var parsed struct {
		Clients []struct {
			Reverse struct {
				Tag string `json:"tag"`
			} `json:"reverse"`
		} `json:"clients"`
	}
	if json.Unmarshal(settings, &parsed) != nil {
		return nil
	}
	var tags []string
	for _, client := range parsed.Clients {
		if tag := strings.TrimSpace(client.Reverse.Tag); tag != "" {
			tags = append(tags, tag)
		}
	}
	return tags
}

func generatedReverseTags(inbounds []xray.InboundConfig) []string {
	var tags []string
	for i := range inbounds {
		if inbounds[i].Protocol == string(model.VLESS) {
			tags = append(tags, reverseTagsOf(inbounds[i].Settings)...)
		}
	}
	return tags
}

// checkDisabledOutbounds refuses a template whose disabled outbounds leave the core without an
// outbound, or a pinned egress without its target, which the panel would then dial directly.
func checkDisabledOutbounds(db *gorm.DB, template string) error {
	cfg := &xray.Config{}
	if err := json.Unmarshal([]byte(template), cfg); err != nil {
		return err
	}
	disabled := dropDisabledOutbounds(cfg)
	if len(disabled) == 0 {
		return nil
	}
	prepend, appendList, err := activeOutboundsSplitOn(db, template)
	if err != nil {
		return err
	}
	mergeSubscriptionOutbounds(cfg, prepend, appendList)

	var inbounds []*model.Inbound
	if err := db.Where("enable = ? AND node_id IS NULL AND protocol IN ?", true, []model.Protocol{model.VLESS, model.MTProto}).
		Order("id asc").Find(&inbounds).Error; err != nil {
		return err
	}
	var reverseTags []string
	for _, inbound := range inbounds {
		if inbound.Protocol == model.VLESS {
			reverseTags = append(reverseTags, reverseTagsOf([]byte(inbound.Settings))...)
		}
	}
	gone, err := suppressUnavailableTargets(cfg, disabled, reverseTags)
	if err != nil {
		return err
	}

	var left []json.RawMessage
	if err := json.Unmarshal(cfg.OutboundConfigs, &left); err != nil {
		return err
	}
	if len(left) == 0 {
		return common.NewError("xray template config invalid: at least one outbound must stay enabled")
	}
	return checkPinnedEgress(db, cfg, inbounds, gone)
}

func checkPinnedEgress(db *gorm.DB, cfg *xray.Config, inbounds []*model.Inbound, gone unavailableTargets) error {
	refuse := func(tag, consumer string) error {
		if !gone.outbounds[tag] && !gone.balancers[tag] {
			return nil
		}
		return common.NewError(fmt.Sprintf("disabling this outbound leaves %q unavailable, but it carries %s; select another outbound there first", tag, consumer))
	}
	panelTag, err := getStringSetting(db, "panelOutbound")
	if err != nil {
		return err
	}
	if err := refuse(panelTag, "the panel's own traffic"); err != nil {
		return err
	}
	var geodata struct {
		Outbound string `json:"outbound"`
	}
	_ = json.Unmarshal(cfg.Geodata, &geodata)
	if err := refuse(geodata.Outbound, "geodata updates"); err != nil {
		return err
	}
	var nodes []*model.Node
	if err := db.Where("enable = ? AND outbound_tag <> ''", true).Order("id asc").Find(&nodes).Error; err != nil {
		return err
	}
	for _, node := range nodes {
		if err := refuse(node.OutboundTag, fmt.Sprintf("node %q", node.Name)); err != nil {
			return err
		}
	}
	for _, inbound := range inbounds {
		if inbound.Protocol != model.MTProto {
			continue
		}
		var settings struct {
			RouteThroughXray bool   `json:"routeThroughXray"`
			OutboundTag      string `json:"outboundTag"`
		}
		if json.Unmarshal([]byte(inbound.Settings), &settings) != nil || !settings.RouteThroughXray {
			continue
		}
		if err := refuse(settings.OutboundTag, fmt.Sprintf("inbound %q", inbound.Tag)); err != nil {
			return err
		}
	}
	return nil
}
