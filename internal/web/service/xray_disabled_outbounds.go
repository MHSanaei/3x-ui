package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	coreconf "github.com/xtls/xray-core/infra/conf"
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

func (u unavailableTargets) pinLost(tag string, balancers map[string]bool) bool {
	if balancers[tag] {
		return u.balancers[tag]
	}
	return u.outbounds[tag]
}

func (u unavailableTargets) lostPins(balancers map[string]bool) map[string]bool {
	tags := maps.Clone(u.balancers)
	for tag := range u.outbounds {
		if u.pinLost(tag, balancers) {
			tags[tag] = true
		}
	}
	return tags
}

type outboundTarget struct {
	Tag     string `json:"tag"`
	Enabled *bool  `json:"enabled"`
}

func readOutboundTargets(raw []byte) []outboundTarget {
	var outbounds []json.RawMessage
	if json.Unmarshal(raw, &outbounds) != nil {
		return nil
	}
	targets := make([]outboundTarget, len(outbounds))
	for i, item := range outbounds {
		_ = json.Unmarshal(item, &targets[i])
	}
	return targets
}

// dropDisabledOutbounds removes the panel switch while keeping nested settings
// and unchanged outbounds as raw JSON.
func dropDisabledOutbounds(cfg *xray.Config) map[string]bool {
	var outbounds []json.RawMessage
	if json.Unmarshal(cfg.OutboundConfigs, &outbounds) != nil {
		return nil
	}
	disabled := map[string]bool{}
	kept := outbounds[:0]
	changed := false
	for _, item := range outbounds {
		var target outboundTarget
		if json.Unmarshal(item, &target) != nil {
			kept = append(kept, item)
			continue
		}
		if target.Enabled != nil && !*target.Enabled && !strings.HasPrefix(target.Tag, balancerLoopbackPrefix) {
			if target.Tag != "" {
				disabled[target.Tag] = true
			}
			changed = true
			continue
		}
		var object map[string]json.RawMessage
		_ = json.Unmarshal(item, &object)
		edited := normalizeTargetField(object, "tag", target.Tag)
		for key := range object {
			if strings.EqualFold(key, "enabled") {
				delete(object, key)
				edited = true
			}
		}
		if edited {
			item, _ = json.Marshal(object)
			changed = true
		}
		kept = append(kept, item)
	}
	if !changed {
		return nil
	}
	cfg.OutboundConfigs, _ = json.Marshal(kept)
	return disabled
}

type routingTargetRule struct {
	coreconf.RouterRule
	InboundTag coreconf.StringList `json:"inboundTag"`
}

type routingTargets struct {
	Rules     []json.RawMessage `json:"rules"`
	Balancers []json.RawMessage `json:"balancers"`
}

// Normalize recognized keys before map-based routing transforms, using Go's
// typed decoder for case folding and last-member precedence.
func normalizeTargetField(object map[string]json.RawMessage, name string, value any) bool {
	var alias bool
	for key := range object {
		if key != name && strings.EqualFold(key, name) {
			delete(object, key)
			alias = true
		}
	}
	raw := object[name]
	if !alias && !bytes.Equal(raw, []byte("null")) {
		return false
	}
	encoded, _ := json.Marshal(value)
	if !alias && bytes.Equal(encoded, raw) {
		return false
	}
	object[name] = encoded
	return true
}

func normalizeRoutingTargets(raw []byte) json_util.RawMessage {
	var targets routingTargets
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &targets) != nil || json.Unmarshal(raw, &object) != nil || object == nil {
		return raw
	}
	rulesChanged, balancersChanged := false, false
	for i, rule := range targets.Rules {
		var fields map[string]json.RawMessage
		var target routingTargetRule
		if json.Unmarshal(rule, &target) != nil || json.Unmarshal(rule, &fields) != nil || fields == nil {
			continue
		}
		outbound := normalizeTargetField(fields, "outboundTag", target.OutboundTag)
		balancer := normalizeTargetField(fields, "balancerTag", target.BalancerTag)
		inbound := normalizeTargetField(fields, "inboundTag", target.InboundTag)
		if outbound || balancer || inbound {
			targets.Rules[i], _ = json.Marshal(fields)
			rulesChanged = true
		}
	}
	for i, balancer := range targets.Balancers {
		var fields map[string]json.RawMessage
		var target coreconf.BalancingRule
		if json.Unmarshal(balancer, &target) != nil || json.Unmarshal(balancer, &fields) != nil || fields == nil {
			continue
		}
		tag := normalizeTargetField(fields, "tag", target.Tag)
		fallback := normalizeTargetField(fields, "fallbackTag", target.FallbackTag)
		selector := normalizeTargetField(fields, "selector", target.Selectors)
		if raw := fields["selector"]; len(raw) > 0 && raw[0] == '"' {
			fields["selector"], _ = json.Marshal(target.Selectors)
			selector = true
		}
		if tag || fallback || selector {
			targets.Balancers[i], _ = json.Marshal(fields)
			balancersChanged = true
		}
	}
	rules := normalizeTargetField(object, "rules", targets.Rules)
	balancers := normalizeTargetField(object, "balancers", targets.Balancers)
	if !rules && !balancers && !rulesChanged && !balancersChanged {
		return raw
	}
	if rulesChanged {
		object["rules"], _ = json.Marshal(targets.Rules)
	}
	if balancersChanged {
		object["balancers"], _ = json.Marshal(targets.Balancers)
	}
	encoded, _ := json.Marshal(object)
	return json_util.RawMessage(encoded)
}

func balancerTargetTags(routing []byte) map[string]bool {
	var targets routingTargets
	_ = json.Unmarshal(routing, &targets)
	tags := make(map[string]bool, len(targets.Balancers))
	for _, raw := range targets.Balancers {
		var target outboundTarget
		if json.Unmarshal(raw, &target) == nil && target.Tag != "" {
			tags[target.Tag] = true
		}
	}
	return tags
}

// suppressUnavailableTargets takes everything that depends on a disabled outbound out of cfg, as
// if each dependent rule were disabled too. It runs once the outbound list is complete.
func suppressUnavailableTargets(cfg *xray.Config, disabled map[string]bool, reverseTags []string) (unavailableTargets, error) {
	gone := unavailableTargets{outbounds: map[string]bool{}, balancers: map[string]bool{}}
	if len(disabled) == 0 {
		return gone, nil
	}
	var outbounds []json.RawMessage
	if len(cfg.OutboundConfigs) > 0 {
		if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
			return gone, err
		}
	}
	type entry struct {
		tag     string
		dialers []string
	}
	entries := make([]entry, len(outbounds))
	for i, raw := range outbounds {
		var target outboundTarget
		_ = json.Unmarshal(raw, &target)
		entries[i] = entry{target.Tag, outboundDialerTargets(raw)}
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
	for _, item := range entries {
		if tag := item.tag; tag != "" {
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
		for _, item := range entries {
			tag := item.tag
			if tag == "" || gone.outbounds[tag] {
				continue
			}
			if dialsThrough(item.dialers, gone.outbounds) || feedsLostBalancer(tag, rules, gone.balancers) {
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

	keptOutbounds := outbounds[:0]
	for i, item := range entries {
		// An untagged chain has no name to route to, but it could still be the default outbound.
		if !gone.outbounds[item.tag] && !dialsThrough(item.dialers, gone.outbounds) {
			keptOutbounds = append(keptOutbounds, outbounds[i])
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

// The nested socket options use the core's case-insensitive JSON field matching.
func outboundDialerTargets(raw json.RawMessage) []string {
	if !bytes.ContainsRune(raw, '\\') && !containsFoldASCII(string(raw), "dialerproxy") {
		return nil
	}
	var tags []string
	var visit func(json.RawMessage)
	visit = func(raw json.RawMessage) {
		if len(raw) == 0 {
			return
		}
		switch raw[0] {
		case '{':
			var socket struct {
				DialerProxy string `json:"dialerProxy"`
			}
			var object map[string]json.RawMessage
			_ = json.Unmarshal(raw, &socket)
			if socket.DialerProxy != "" {
				tags = append(tags, socket.DialerProxy)
			}
			_ = json.Unmarshal(raw, &object)
			for _, child := range object {
				visit(child)
			}
		case '[':
			var array []json.RawMessage
			_ = json.Unmarshal(raw, &array)
			for _, child := range array {
				visit(child)
			}
		}
	}
	visit(raw)
	return tags
}

func dialsThrough(dialers []string, tags map[string]bool) bool {
	return slices.ContainsFunc(dialers, func(tag string) bool { return tags[tag] })
}

func feedsLostBalancer(tag string, rules []any, lost map[string]bool) bool {
	if !strings.HasPrefix(tag, balancerLoopbackPrefix) {
		return false
	}
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		if lost[stringField(rule, "balancerTag")] && slices.Contains(readInboundTags(rule["inboundTag"]), tag) {
			return true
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
	owners    map[string]string
	balancers map[string]bool
}

const (
	ownedByTemplate = "outbound"
	ownedByBalancer = "balancer"
)

// tagOwners distinguishes a subscription outbound by content because its
// tag can move when the template claims the same name.
func tagOwners(cfg *xray.Config, subscribed []any) map[string]string {
	owners := map[string]string{}
	for _, item := range subscribed {
		outbound, _ := item.(map[string]any)
		content := maps.Clone(outbound)
		delete(content, "tag")
		encoded, _ := json.Marshal(content)
		owners[stringField(item, "tag")] = "subscription " + string(encoded)
	}
	for _, item := range readOutboundTargets(cfg.OutboundConfigs) {
		owners[item.Tag] = ownedByTemplate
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
	reach.balancers = balancerTargetTags(cfg.RouterConfig)
	cfg.RouterConfig = stripDisabledRules(normalizeRoutingTargets(cfg.RouterConfig))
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
	lost := reach.gone.pinLost(tag, reach.balancers)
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
	return checkPinnedEgress(db, before, after, stored, template)
}

func (r templateReach) pinOwner(tag string) string {
	if r.balancers[tag] {
		return ownedByBalancer
	}
	return r.owners[tag]
}

// lossOf says how a save takes tag from what is pinned to it, or "" when it does not. A tag that
// already named nothing is no loss.
func lossOf(tag, owner, replacement string, wasLost, lost bool) string {
	switch {
	case owner != "" && replacement == "":
		return fmt.Sprintf("this change removes %q", tag)
	case owner != "" && owner != replacement:
		return fmt.Sprintf("this change gives %q to another outbound", tag)
	case lost && !wasLost:
		return fmt.Sprintf("disabling this outbound leaves %q unavailable", tag)
	}
	return ""
}

func pinLoss(before, after templateReach, tag string) string {
	return lossOf(tag, before.pinOwner(tag), after.pinOwner(tag),
		before.gone.pinLost(tag, before.balancers), after.gone.pinLost(tag, after.balancers))
}

func checkPinnedEgress(db *gorm.DB, before, after templateReach, stored, template string) error {
	refuse := func(loss, consumer string) error {
		return common.NewError(fmt.Sprintf("%s, but it carries %s; select another outbound there first", loss, consumer))
	}

	previous := before
	if after.geodata != before.geodata {
		// A pin this save makes must not start on a target that is already lost.
		previous.gone = unavailableTargets{}
	}
	geo := after.geodata
	if loss := lossOf(geo, previous.owners[geo], after.owners[geo], previous.gone.outbounds[geo], after.gone.outbounds[geo]); loss != "" {
		return refuse(loss, "geodata updates")
	}
	panelTag, err := getStringSetting(db, "panelOutbound")
	if err != nil {
		return err
	}
	if loss := pinLoss(before, after, panelTag); loss != "" {
		return refuse(loss, "the panel's own traffic")
	}

	// Switched off, a node or inbound uses nothing now, but its pin must still name the same
	// target when it is switched on again. A disabled outbound refuses it by itself then.
	pinned := func(tag string, enabled bool) string {
		if !enabled && after.pinOwner(tag) == before.pinOwner(tag) {
			return ""
		}
		return pinLoss(before, after, tag)
	}
	var nodes []*model.Node
	if err := db.Where("outbound_tag <> '' OR (traffic_check_interval > 0 AND traffic_probe_tag <> '')").Order("id asc").Find(&nodes).Error; err != nil {
		return err
	}
	var oldProbes, newProbes probeCatalog
	for _, node := range nodes {
		if loss := pinned(node.OutboundTag, node.Enable); loss != "" {
			return refuse(loss, fmt.Sprintf("node %q", node.Name))
		}
		if tag := node.TrafficProbeTag; node.TrafficCheckInterval > 0 && tag != "" {
			// Probes run only through template proxies, including their dialer dependencies.
			if newProbes.byTag == nil {
				oldProbes, newProbes = transferCatalog(stored), transferCatalog(template)
			}
			if len(newProbes.chain(tag)) == 0 && len(oldProbes.chain(tag)) != 0 {
				return common.NewError(fmt.Sprintf("traffic check for node %q requires proxy outbound %q. Select another proxy or turn off the check first", node.Name, tag))
			}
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
