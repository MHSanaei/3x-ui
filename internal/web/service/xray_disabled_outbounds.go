package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const balancerLoopbackPrefix = "_bl_"

var errNoOutboundLeft = common.NewError("xray template config invalid: at least one outbound must stay enabled")

// unavailableTargets names what a disabled outbound takes out of the generated config:
// itself, the chains dialing through it, and the balancers it leaves without a member.
type unavailableTargets struct {
	outbounds map[string]bool
	balancers map[string]bool
}

func (u unavailableTargets) has(tag string) bool {
	return u.outbounds[tag] || u.balancers[tag]
}

func (u unavailableTargets) tags() map[string]bool {
	tags := maps.Clone(u.outbounds)
	maps.Copy(tags, u.balancers)
	return tags
}

// outboundDisabled reports the panel-only `enabled: false` switch. A generated balancer
// loopback has no switch: its balancer's fallback depends on it.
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

// balancerLost reports a balancer that a disabled outbound left with nothing to pick. One that
// lost neither a member nor its fallback is the operator's own config and stays as it is.
func balancerLost(item any, available, gone map[string]bool) bool {
	balancer, _ := item.(map[string]any)
	fallback := stringField(balancer, "fallbackTag")
	if available[fallback] {
		return false
	}
	lostMember := gone[fallback]
	selectors, _ := balancer["selector"].([]any)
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
			Enable  *bool `json:"enable"`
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
		if tag := strings.TrimSpace(client.Reverse.Tag); tag != "" && (client.Enable == nil || *client.Enable) {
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

func runningReverseTags(db *gorm.DB) ([]string, error) {
	var settings []string
	if err := db.Model(&model.Inbound{}).
		Where("enable = ? AND node_id IS NULL AND protocol = ?", true, model.VLESS).
		Order("id asc").Pluck("settings", &settings).Error; err != nil {
		return nil, err
	}
	tags := []string{}
	for _, raw := range settings {
		tags = append(tags, reverseTagsOf([]byte(raw))...)
	}
	return tags, nil
}

// GetRunningReverseTags lists the reverse portal tags of the clients this panel's own core serves.
func (s *InboundService) GetRunningReverseTags() ([]string, error) {
	return runningReverseTags(database.GetDB())
}

// templateReach is what a template's disabled outbounds leave of it, before the protocol bridges.
type templateReach struct {
	gone      unavailableTargets
	geodata   string
	outbounds json_util.RawMessage
	noneLeft  bool
	// owners says what each tag a pin can name stands for, switched off or not.
	owners map[string]string
}

const (
	ownedByTemplate = "outbound"
	ownedByBalancer = "balancer"
)

// tagOwners has the balancer win a shared tag, as the egress bridges do. A subscription outbound is
// told apart by its content, because its tag moves when the template takes the same one.
func tagOwners(cfg *xray.Config, subscribed []any) map[string]string {
	owners := map[string]string{}
	for _, item := range subscribed {
		outbound, _ := item.(map[string]any)
		content := maps.Clone(outbound)
		delete(content, "tag")
		encoded, _ := json.Marshal(content)
		owners[stringField(item, "tag")] = "subscription " + string(encoded)
	}
	// A section the core could not parse either names nothing.
	var outbounds []any
	_ = json.Unmarshal(cfg.OutboundConfigs, &outbounds)
	for _, item := range outbounds {
		owners[stringField(item, "tag")] = ownedByTemplate
	}
	var routing map[string]any
	_ = json.Unmarshal(cfg.RouterConfig, &routing)
	balancers, _ := routing["balancers"].([]any)
	for _, item := range balancers {
		owners[stringField(item, "tag")] = ownedByBalancer
	}
	delete(owners, "")
	return owners
}

func reachOfTemplate(db *gorm.DB, template string) (templateReach, error) {
	var reach templateReach
	cfg := &xray.Config{}
	if err := json.Unmarshal([]byte(template), cfg); err != nil {
		return reach, err
	}
	var geodata struct {
		Outbound string `json:"outbound"`
	}
	_ = json.Unmarshal(cfg.Geodata, &geodata)
	reach.geodata = geodata.Outbound
	prepend, appendList, err := activeOutboundsSplitOn(db, template)
	if err != nil {
		return reach, err
	}
	reach.owners = tagOwners(cfg, slices.Concat(prepend, appendList))
	cfg.RouterConfig = stripDisabledRules(cfg.RouterConfig)
	disabled := dropDisabledOutbounds(cfg)
	mergeSubscriptionOutbounds(cfg, prepend, appendList)
	if disabled != nil {
		reverseTags, err := runningReverseTags(db)
		if err != nil {
			return reach, err
		}
		if reach.gone, err = suppressUnavailableTargets(cfg, disabled, reverseTags); err != nil {
			return reach, err
		}
		reach.noneLeft = !hasOutbound(cfg.OutboundConfigs)
	}
	reach.outbounds = cfg.OutboundConfigs
	return reach, nil
}

func hasOutbound(outbounds json_util.RawMessage) bool {
	var left []json.RawMessage
	return json.Unmarshal(outbounds, &left) != nil || len(left) > 0
}

// outboundReachEpoch moves with everything that asks for a new core config, so the kept answer is
// never older than the config the core would get.
var (
	outboundReachEpoch atomic.Uint64
	outboundReach      atomic.Pointer[storedReach]
)

type storedReach struct {
	epoch, connection uint64
	template          string
	reach             templateReach
}

func forgetOutboundReach() { outboundReachEpoch.Add(1) }

// currentOutboundReach is reachOfTemplate for the stored template, computed once per change.
func currentOutboundReach() (templateReach, error) {
	epoch, connection := outboundReachEpoch.Load(), database.ConnectionGeneration()
	template, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		return templateReach{}, err
	}
	if kept := outboundReach.Load(); kept != nil && kept.epoch == epoch && kept.connection == connection && kept.template == template {
		return kept.reach, nil
	}
	reach, err := reachOfTemplate(database.GetDB(), template)
	if err != nil {
		return templateReach{}, err
	}
	outboundReach.Store(&storedReach{epoch: epoch, connection: connection, template: template, reach: reach})
	return reach, nil
}

// refuseLostEgress fails a request pinned to a target a disabled outbound takes away, in the
// stored template or in the running core. Dialing directly would expose this server's address.
func refuseLostEgress(tag string) error {
	if tag == "" {
		return nil
	}
	reach, err := currentOutboundReach()
	if err != nil {
		return fmt.Errorf("cannot tell whether outbound %q is enabled: %w", tag, err)
	}
	lost := reach.gone.has(tag)
	if proc := XrayProcess(); !lost && proc != nil && proc.IsRunning() {
		cfg := proc.GetConfig()
		lost = cfg != nil && cfg.LostTargets[tag]
	}
	if lost {
		return fmt.Errorf("outbound %q is disabled or unavailable, so the connection pinned to it is refused", tag)
	}
	return nil
}

// checkOutboundChange refuses a save that leaves the core without an outbound or takes the target
// of a pinned egress away. What the stored template already lost does not block other edits.
func checkOutboundChange(db *gorm.DB, template string) error {
	after, err := reachOfTemplate(db, template)
	if err != nil {
		return err
	}
	stored, err := getStringSetting(db, "xrayTemplateConfig")
	if err != nil {
		return err
	}
	before, err := reachOfTemplate(db, stored)
	if err != nil {
		logger.Warning("the stored xray template is unreadable, checking the new one in full:", err)
		before = templateReach{}
	}
	if after.noneLeft && !before.noneLeft {
		return errNoOutboundLeft
	}
	return checkPinnedEgress(db, before, after)
}

// lossOf says how a save takes tag from what is pinned to it, or "" when it does not. A tag that
// already named nothing is no loss.
func lossOf(before, after templateReach, tag string) string {
	owner, known := before.owners[tag]
	switch now, kept := after.owners[tag]; {
	case known && !kept:
		return fmt.Sprintf("this change removes %q", tag)
	case known && now != owner:
		return fmt.Sprintf("this change gives %q to another outbound", tag)
	case after.gone.has(tag) && !before.gone.has(tag):
		return fmt.Sprintf("disabling this outbound leaves %q unavailable", tag)
	}
	return ""
}

func checkPinnedEgress(db *gorm.DB, before, after templateReach) error {
	refuse := func(loss, consumer string) error {
		return common.NewError(fmt.Sprintf("%s, but it carries %s; select another outbound there first", loss, consumer))
	}

	previous := before
	if after.geodata != before.geodata {
		// A pin this save makes must not start on a target that is already lost.
		previous.gone = unavailableTargets{}
	}
	if loss := lossOf(previous, after, after.geodata); loss != "" {
		return refuse(loss, "geodata updates")
	}
	panelTag, err := getStringSetting(db, "panelOutbound")
	if err != nil {
		return err
	}
	if loss := lossOf(before, after, panelTag); loss != "" {
		return refuse(loss, "the panel's own traffic")
	}

	// Switched off, a node or inbound uses nothing now, but its pin must still name the same
	// target when it is switched on again. A disabled outbound refuses it by itself then.
	pinned := func(tag string, enabled bool) string {
		if !enabled && after.owners[tag] == before.owners[tag] {
			return ""
		}
		return lossOf(before, after, tag)
	}
	var nodes []*model.Node
	if err := db.Where("outbound_tag <> ''").Order("id asc").Find(&nodes).Error; err != nil {
		return err
	}
	for _, node := range nodes {
		if loss := pinned(node.OutboundTag, node.Enable); loss != "" {
			return refuse(loss, fmt.Sprintf("node %q", node.Name))
		}
	}
	var inbounds []*model.Inbound
	if err := db.Where("node_id IS NULL AND protocol = ?", model.MTProto).Order("id asc").Find(&inbounds).Error; err != nil {
		return err
	}
	for _, inbound := range inbounds {
		if loss := pinned(mtprotoEgressTag(inbound), inbound.Enable); loss != "" {
			return refuse(loss, fmt.Sprintf("inbound %q", inbound.Tag))
		}
	}
	return nil
}
