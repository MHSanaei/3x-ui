package sub

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/maskcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

//go:embed default.json
var defaultJson string

// SubJsonService handles JSON subscription configuration generation and management.
type SubJsonService struct {
	configJson       map[string]any
	defaultOutbounds []json_util.RawMessage
	finalMask        string
	mux              string
	observatory      subBalancerObservatoryConfig

	// bakedRouting is re-resolved per request: a remote URL may be cold at
	// construction time and warm up later via the cron job.
	routingRules   string
	bakedRoutingMu sync.Mutex
	bakedRouting   *bakedRoutingState

	// dnsBlock is the panel DNS override, fixed for the service's lifetime.
	dnsBlock map[string]any

	SubService *SubService
}

type bakedRoutingState struct {
	spec       jsonRoutingSpec
	configJson map[string]any
}

// NewSubJsonService creates a new JSON subscription service with the given configuration.
func NewSubJsonService(mux string, rules string, finalMask string, routingRules string, subService *SubService) *SubJsonService {
	var configJson map[string]any
	var defaultOutbounds []json_util.RawMessage
	_ = json.Unmarshal([]byte(defaultJson), &configJson)
	if outboundSlices, ok := configJson["outbounds"].([]any); ok {
		for _, defaultOutbound := range outboundSlices {
			jsonBytes, _ := json.Marshal(defaultOutbound)
			defaultOutbounds = append(defaultOutbounds, jsonBytes)
		}
	}

	// A baked routing profile replaces the template's dns and routing subtrees
	// outright; the legacy simple-rules setting only applies without a profile.
	if routingRules == "" && rules != "" {
		var newRules []any
		routing, _ := configJson["routing"].(map[string]any)
		defaultRules, _ := routing["rules"].([]any)
		_ = json.Unmarshal([]byte(rules), &newRules)
		defaultRules = append(newRules, defaultRules...)
		routing["rules"] = defaultRules
		configJson["routing"] = routing
	}

	return &SubJsonService{
		configJson:       configJson,
		defaultOutbounds: defaultOutbounds,
		finalMask:        finalMask,
		mux:              mux,
		routingRules:     routingRules,
		observatory:      defaultSubBalancerObservatoryConfig(),
		SubService:       subService,
	}
}

// Re-resolved per call so an upstream edit reaches the documents without a
// restart; a failed resolve keeps the last good template.
func (s *SubJsonService) bakedTemplate() map[string]any {
	if s.routingRules == "" && s.dnsBlock == nil {
		return s.configJson
	}
	spec := resolveJsonRoutingSpec(s.routingRules)
	s.bakedRoutingMu.Lock()
	defer s.bakedRoutingMu.Unlock()
	if s.bakedRouting != nil {
		if spec.empty() || spec.equal(s.bakedRouting.spec) {
			return s.bakedRouting.configJson
		}
	} else if spec.empty() && s.dnsBlock == nil {
		return s.configJson
	}
	template := make(map[string]any, len(s.configJson)+2)
	maps.Copy(template, s.configJson)
	if !spec.empty() {
		applyJsonRouting(template, spec)
	}
	// The panel-level DNS block is an explicit choice, so it also replaces the
	// dns subtree a routing profile would otherwise bake in.
	if s.dnsBlock != nil {
		template["dns"] = s.dnsBlock
	}
	s.bakedRouting = &bakedRoutingState{spec: spec, configJson: template}
	return template
}

// GetJson generates a JSON subscription configuration for the given subscription ID and host.
func (s *SubJsonService) GetJson(subId string, host string, alwaysReturnArray bool, wireguardDevice ...string) (string, string, error) {
	return s.getJSON(subId, host, alwaysReturnArray, nil, wireguardDevice...)
}

func (s *SubJsonService) getJSON(subId, host string, alwaysReturnArray bool, observation *subscriptionFetchObservation, wireguardDevice ...string) (string, string, error) {
	subReq := s.SubService.ForRequest(host)
	subReq.fetchObservation = observation
	if len(wireguardDevice) > 0 {
		subReq.wireguardDevice = wireguardDevice[0]
	}
	subReq.subscriptionBody = true
	inbounds, err := subReq.getInboundsBySubId(subId)
	if err != nil {
		return "", "", err
	}
	externalLinks, err := subReq.getClientExternalLinksBySubId(subId)
	if err != nil {
		return "", "", err
	}
	if len(inbounds) == 0 && len(externalLinks) == 0 {
		return "", "", nil
	}

	var header string
	var hasInactiveExternal bool
	var hasBoundClosed bool
	var hasEnabledClient bool

	seenEmails := make(map[string]struct{})
	entries := make([]subConfigEntry, 0, len(inbounds))
	var ordered []orderedSubEntry[func() subConfigEntry]
	balancers := getEnabledSubBalancers()
	balancerInbounds := balancerInboundIds(balancers)
	// Hidden inbounds that a balancer selects: their configs only feed balancer members.
	var hidden []subConfigEntry
	// Prepare Inbounds
	for _, inbound := range inbounds {
		clients := subReq.matchingWireguardDeviceClients(inbound, subId)
		if len(clients) == 0 {
			continue
		}
		hiddenMember := false
		if inbound.ExcludeFromSub {
			if countHiddenClients(clients, seenEmails) {
				hasEnabledClient = true
			}
			if !balancerInbounds[inbound.Id] {
				continue
			}
			hiddenMember = true
		}
		renderConfigs := func(inbound *model.Inbound, client model.Client) []json_util.RawMessage {
			if hiddenMember {
				return s.hiddenMemberConfig(subReq, inbound, client, host)
			}
			return s.budgetedConfig(subReq, inbound, client, host)
		}
		subReq.projectThroughFallbackMaster(inbound)
		var baseEps []map[string]any
		var hostsClosed bool
		baseStream := inbound.StreamSettings
		// getConfig rewrites inbound.Listen/Port per endpoint while rendering a client, so bound
		// endpoints resolve against this pre-loop snapshot.
		baseInbound := *inbound
		if !subReq.hostsFirst {
			if baseEps, hostsClosed = subReq.hostEndpoints(inbound, "json"); len(baseEps) > 0 {
				injectExternalProxy(inbound, baseEps)
			}
		}

		var inboundConfigs []json_util.RawMessage
		for _, client := range clients {
			if client.Enable {
				hasEnabledClient = true
			}
			seenEmails[client.Email] = struct{}{}
			if hostsClosed {
				hasBoundClosed = true
				continue
			}
			if subReq.hostsFirst {
				variants, closed := subReq.selectHostVariants(&baseInbound, client, "json")
				hasBoundClosed = hasBoundClosed || (closed && !hiddenMember)
				for _, variant := range variants {
					render := func() subConfigEntry {
						configs := renderConfigs(variant.inbound(subReq, inbound), client)
						return subConfigEntry{sortIndex: inbound.SubSortIndex, id: inbound.Id, configs: configs, hostOrder: variant.order}
					}
					if hiddenMember {
						if entry := render(); len(entry.configs) > 0 {
							hidden = append(hidden, entry)
						}
						continue
					}
					ordered = append(ordered, orderedSubEntry[func() subConfigEntry]{variant.order, render})
				}
				continue
			}
			effective := inbound
			if effectiveEps, bound := subReq.selectHostEndpoints(&baseInbound, client, "json", baseEps); bound {
				if len(effectiveEps) == 0 {
					hasBoundClosed = hasBoundClosed || !hiddenMember
					continue
				}
				clone := baseInbound
				clone.StreamSettings = baseStream
				injectExternalProxy(&clone, effectiveEps)
				effective = &clone
			}
			inboundConfigs = append(inboundConfigs, renderConfigs(effective, client)...)
		}
		if len(inboundConfigs) > 0 {
			entry := subConfigEntry{
				sortIndex: inbound.SubSortIndex,
				id:        inbound.Id,
				configs:   inboundConfigs,
			}
			if hiddenMember {
				hidden = append(hidden, entry)
			} else {
				entries = append(entries, entry)
			}
		}
	}
	if subReq.hostsFirst {
		// Render in final endpoint order so first-link usage remarks stay first.
		for _, render := range orderedSubValues(ordered) {
			if entry := render(); len(entry.configs) > 0 {
				entries = append(entries, entry)
			}
		}
	}
	if err := subReq.validateWireguardDevice(); err != nil {
		return "", "", err
	}
	entries = s.appendBalancerEntries(entries, hidden, balancers)

	// Inbounds arrive sorted by (sub_sort_index, id); balancers interleave by
	// the same key and, on an equal number, follow the inbound group.
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].sortIndex != entries[j].sortIndex {
			return entries[i].sortIndex < entries[j].sortIndex
		}
		if entries[i].kind != entries[j].kind {
			return entries[i].kind < entries[j].kind
		}
		return entries[i].id < entries[j].id
	})
	var configArray []json_util.RawMessage
	if subReq.hostsFirst {
		// Preserve balancer slots from the legacy sort; reorder endpoint slots only.
		var endpoints []subConfigEntry
		for _, entry := range entries {
			if entry.kind == 0 {
				endpoints = append(endpoints, entry)
			}
		}
		sort.SliceStable(endpoints, func(i, j int) bool { return hostOrderLess(endpoints[i].hostOrder, endpoints[j].hostOrder) })
		next := 0
		for i := range entries {
			if entries[i].kind == 0 {
				entries[i] = endpoints[next]
				next++
			}
		}
	}
	for _, entry := range entries {
		configArray = append(configArray, entry.configs...)
	}
	for _, ext := range externalLinks {
		if ext.Enable {
			hasEnabledClient = true
		}
		if !ext.Active {
			seenEmails[ext.Email] = struct{}{}
			hasInactiveExternal = true
			continue
		}
		for _, el := range expandEntry(ext) {
			outbound := parsedExternalOutbound(el.Link)
			if outbound == nil {
				continue
			}
			seenEmails[ext.Email] = struct{}{}
			remark := el.Name
			if remark == "" {
				remark = ext.Email
			}
			newOutbounds := []json_util.RawMessage{outbound}
			newOutbounds = append(newOutbounds, s.defaultOutbounds...)
			newConfigJson := make(map[string]any)
			maps.Copy(newConfigJson, s.bakedTemplate())
			newConfigJson["outbounds"] = newOutbounds
			newConfigJson["remarks"] = remark
			newConfig, _ := json.Marshal(newConfigJson)
			configArray = append(configArray, newConfig)
		}
	}

	if len(configArray) == 0 && !hasInactiveExternal && !hasBoundClosed {
		return "", "", nil
	}

	emails := make([]string, 0, len(seenEmails))
	for e := range seenEmails {
		emails = append(emails, e)
	}
	slices.Sort(emails)
	traffic, _ := subReq.AggregateTrafficByEmails(emails)
	traffic.Enable = hasEnabledClient
	header = subReq.subscriptionUserinfo(traffic)

	if mode, remark := subReq.resolveInfoNodeRemark(subId, emails, traffic, len(configArray) > 0); mode != infoNodeNone {
		dummyConfig := s.genStatusNodeConfig(statusNode{remark: remark})
		if mode == infoNodeExpired || mode == infoNodeDepleted {
			configArray = []json_util.RawMessage{dummyConfig}
		} else {
			configArray = append([]json_util.RawMessage{dummyConfig}, configArray...)
		}
	}

	if len(configArray) == 0 {
		return "", header, nil
	}

	var finalJson []byte
	if len(configArray) == 1 && !alwaysReturnArray {
		finalJson, _ = json.MarshalIndent(configArray[0], "", "  ")
	} else {
		finalJson, _ = json.MarshalIndent(configArray, "", "  ")
	}

	return string(finalJson), header, nil
}

// subConfigEntry is one ordered block of the JSON subscription: an inbound's
// configs (kind 0) or a balancer config (kind 1).
type subConfigEntry struct {
	hostOrder *hostEntryOrder
	sortIndex int
	kind      int
	id        int
	configs   []json_util.RawMessage
}

const (
	subBalancerTag      = "balancer"
	subBalancerProbeURL = "https://www.google.com/generate_204"
)

// subBalancerObservatoryConfig is the panel-wide burstObservatory ping config
// emitted into every client-side balancer doc (subJsonObservatory setting).
type subBalancerObservatoryConfig struct {
	observatoryProbe
	Connectivity string `json:"connectivity"`
	Timeout      string `json:"timeout"`
	HTTPMethod   string `json:"httpMethod"`
}

// observatoryProbe is the per-balancer override subset of the ping config; an
// empty member keeps the value of the layer below it.
type observatoryProbe struct {
	Destination string `json:"destination"`
	Interval    string `json:"interval"`
	Sampling    int    `json:"sampling"`
}

func defaultSubBalancerObservatoryConfig() subBalancerObservatoryConfig {
	return subBalancerObservatoryConfig{
		observatoryProbe: observatoryProbe{
			Destination: subBalancerProbeURL,
			Interval:    "1m",
			Sampling:    2,
		},
		Connectivity: "",
		Timeout:      "5s",
		HTTPMethod:   "HEAD",
	}
}

// SetObservatoryConfig overrides defaults from the panel JSON setting: empty
// keeps defaults, invalid values fall back, with the historical lax checks.
func (s *SubJsonService) SetObservatoryConfig(cfg string) {
	s.observatory = defaultSubBalancerObservatoryConfig()
	if cfg == "" {
		return
	}
	var parsed subBalancerObservatoryConfig
	if err := json.Unmarshal([]byte(cfg), &parsed); err != nil {
		logger.Warningf("subJsonObservatory: invalid JSON %q, using defaults: %v", cfg, err)
		return
	}
	if parsed.Destination != "" {
		if service.ValidProbeURL(parsed.Destination, false) {
			s.observatory.Destination = parsed.Destination
		} else {
			logger.Warningf("subJsonObservatory: invalid destination %q, keeping default %q", parsed.Destination, s.observatory.Destination)
		}
	}
	if parsed.Connectivity != "" {
		if service.ValidProbeURL(parsed.Connectivity, false) {
			s.observatory.Connectivity = parsed.Connectivity
		} else {
			logger.Warningf("subJsonObservatory: invalid connectivity %q, keeping default (skip)", parsed.Connectivity)
		}
	}
	if parsed.Interval != "" {
		if _, err := time.ParseDuration(parsed.Interval); err == nil {
			s.observatory.Interval = parsed.Interval
		} else {
			logger.Warningf("subJsonObservatory: invalid interval %q, keeping default %q", parsed.Interval, s.observatory.Interval)
		}
	}
	if parsed.Sampling > 0 {
		s.observatory.Sampling = parsed.Sampling
	}
	if parsed.Timeout != "" {
		if _, err := time.ParseDuration(parsed.Timeout); err == nil {
			s.observatory.Timeout = parsed.Timeout
		} else {
			logger.Warningf("subJsonObservatory: invalid timeout %q, keeping default %q", parsed.Timeout, s.observatory.Timeout)
		}
	}
	if parsed.HTTPMethod == "HEAD" || parsed.HTTPMethod == "GET" {
		s.observatory.HTTPMethod = parsed.HTTPMethod
	}
}

// applyObservatoryOverride writes every valid non-empty field of probe over
// base; a stored invalid field keeps the panel value and warns once.
func applyObservatoryOverride(base *subBalancerObservatoryConfig, probe observatoryProbe, source string, warn func(string, ...any)) {
	if probe.Destination != "" {
		if service.ValidProbeURL(probe.Destination, true) {
			base.Destination = probe.Destination
		} else {
			warn("%s: invalid destination %q, keeping %q", source, probe.Destination, base.Destination)
		}
	}
	if probe.Interval != "" {
		if service.ValidSubBalancerObservatoryInterval(probe.Interval) {
			base.Interval = probe.Interval
		} else {
			warn("%s: invalid interval %q, keeping %q", source, probe.Interval, base.Interval)
		}
	}
	if probe.Sampling != 0 && !service.ValidSubBalancerObservatorySampling(probe.Sampling) {
		warn("%s: invalid sampling %d, keeping %d", source, probe.Sampling, base.Sampling)
	} else if probe.Sampling > 0 {
		base.Sampling = probe.Sampling
	}
}

// Warning lines already logged per balancer, so a subscription fetch does not
// repeat them; a balancer whose override renders clean drops out.
var invalidOverrideWarned = struct {
	sync.Mutex
	seen map[int]map[string]struct{}
}{seen: map[int]map[string]struct{}{}}

func warnInvalidOverride(balancer *model.SubBalancer) func(string, ...any) {
	return func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		invalidOverrideWarned.Lock()
		if invalidOverrideWarned.seen[balancer.Id] == nil {
			invalidOverrideWarned.seen[balancer.Id] = map[string]struct{}{}
		}
		_, already := invalidOverrideWarned.seen[balancer.Id][line]
		invalidOverrideWarned.seen[balancer.Id][line] = struct{}{}
		invalidOverrideWarned.Unlock()
		if !already {
			logger.Warning(line)
		}
	}
}

// forgetInvalidOverrideWarnings lets a balancer whose override renders clean
// warn again if it is later stored broken once more.
func forgetInvalidOverrideWarnings(balancer *model.SubBalancer) {
	invalidOverrideWarned.Lock()
	delete(invalidOverrideWarned.seen, balancer.Id)
	invalidOverrideWarned.Unlock()
}

// balancerObservatory is the burst observatory of one balancer: the panel
// config under its override; a stored invalid field keeps the panel value.
func (s *SubJsonService) balancerObservatory(prefix string, balancer *model.SubBalancer) map[string]any {
	o := s.observatory
	override := balancer.Observatory
	if override == nil {
		forgetInvalidOverrideWarnings(balancer)
	} else {
		applyObservatoryOverride(&o, observatoryProbe{
			Destination: override.Destination,
			Interval:    override.Interval,
			Sampling:    override.Sampling,
		}, fmt.Sprintf("balancer %q (#%d) observatory", balancer.Remark, balancer.Id),
			warnInvalidOverride(balancer))
	}
	return map[string]any{
		"subjectSelector": []string{prefix},
		"pingConfig": map[string]any{
			"destination":  o.Destination,
			"connectivity": o.Connectivity,
			"interval":     o.Interval,
			"sampling":     o.Sampling,
			"timeout":      o.Timeout,
			"httpMethod":   o.HTTPMethod,
		},
	}
}

// balancerInboundIds is the set of inbound ids any of the balancers selects.
func balancerInboundIds(balancers []model.SubBalancer) map[int]bool {
	ids := make(map[int]bool)
	for _, balancer := range balancers {
		for _, id := range balancer.InboundIds {
			ids[id] = true
		}
	}
	return ids
}

// hiddenMemberConfig renders a hidden inbound's configs for balancer members only: none of it
// reaches the response, so it neither spends the render budget nor the first-link remark tokens.
func (s *SubJsonService) hiddenMemberConfig(subReq *SubService, inbound *model.Inbound, client model.Client, host string) []json_util.RawMessage {
	if subReq.rendered.spent() {
		return nil
	}
	usageShown := maps.Clone(subReq.usageShown)
	defer func() { subReq.usageShown = usageShown }()
	return s.getConfig(subReq, inbound, client, host)
}

// omittedBalancerWarned remembers which balancers already warned, so a subscription
// fetched once per client device does not repeat the same line on every request.
var omittedBalancerWarned = struct {
	sync.Mutex
	seen map[int]bool
}{seen: map[int]bool{}}

func warnOmittedBalancer(balancer *model.SubBalancer) {
	omittedBalancerWarned.Lock()
	already := omittedBalancerWarned.seen[balancer.Id]
	omittedBalancerWarned.seen[balancer.Id] = true
	omittedBalancerWarned.Unlock()
	if already {
		return
	}
	logger.Warningf("SubJsonService: balancer %q (#%d) omitted, its inbounds are in this subscription but produced no member",
		balancer.Remark, balancer.Id)
}

// selectsPresentBalancer is true when an inbound the balancer selects is among this
// subscriber's entries: the only case where an empty member list signals a fault.
func selectsPresentBalancer(inboundIds []int, sources []subConfigEntry) bool {
	for _, entry := range sources {
		if entry.kind == 0 && slices.Contains(inboundIds, entry.id) {
			return true
		}
	}
	return false
}

// appendBalancerEntries appends one entry per balancer that has at least one member outbound
// among the inbound entries; hidden inbounds' entries are members but never output themselves.
func (s *SubJsonService) appendBalancerEntries(entries, hidden []subConfigEntry, balancers []model.SubBalancer) []subConfigEntry {
	if len(balancers) == 0 {
		return entries
	}
	sources := append(slices.Clip(entries), hidden...)
	// Pre-pass: pull each inbound doc's proxy outbound once so every balancer
	// reuses it instead of re-unmarshalling the whole document per balancer.
	entryProxies := make([][]map[string]any, len(sources))
	for i, entry := range sources {
		if entry.kind != 0 {
			continue
		}
		for _, config := range entry.configs {
			if proxy := extractProxyOutbound(config); proxy != nil {
				entryProxies[i] = append(entryProxies[i], proxy)
			}
		}
	}
	for i := range balancers {
		config := s.buildBalancerConfig(&balancers[i], sources, entryProxies)
		if config == nil {
			// Balancers are global, sources are this subscriber's: an empty
			// intersection is normal, only a present-but-memberless one warns.
			if selectsPresentBalancer(balancers[i].InboundIds, sources) {
				warnOmittedBalancer(&balancers[i])
			}
			continue
		}
		entries = append(entries, subConfigEntry{
			sortIndex: balancers[i].SortOrder,
			kind:      1,
			id:        balancers[i].Id,
			configs:   []json_util.RawMessage{config},
		})
	}
	return entries
}

// extractProxyOutbound returns the first outbound of a document when it is the
// proxy (tag == "proxy"), else nil — the only member shape a balancer retags.
func extractProxyOutbound(config json_util.RawMessage) map[string]any {
	var doc map[string]any
	if json.Unmarshal(config, &doc) != nil {
		return nil
	}
	outbounds, _ := doc["outbounds"].([]any)
	if len(outbounds) == 0 {
		return nil
	}
	outbound, _ := outbounds[0].(map[string]any)
	if outbound == nil || outbound["tag"] != "proxy" {
		return nil
	}
	return outbound
}

func getEnabledSubBalancers() []model.SubBalancer {
	var balancers []model.SubBalancer
	if err := database.GetDB().Model(&model.SubBalancer{}).
		Where("enabled = ?", true).
		Order("sort_order asc, id asc").Find(&balancers).Error; err != nil {
		logger.Error("SubJsonService - getEnabledSubBalancers:", err)
		return nil
	}
	return balancers
}

// Suffix by proxy protocol, not transport network — a vmess/tcp member used to
// be mislabelled "vless".
func balancerMemberSuffix(protocol string) string {
	if protocol == "" {
		return "other"
	}
	return protocol
}

// balMember is one retagged member outbound and the inbound it came from.
type balMember struct {
	tag       string
	inboundId int
}

// leastLoadCosts builds xray's static strategy costs: higher value = picked
// less often; nil unless a member carries an explicit weight (all-1.0 bloat).
func leastLoadCosts(balancer *model.SubBalancer, members []balMember) []any {
	if balancer.Strategy != "leastLoad" || len(members) == 0 || len(balancer.MemberWeights) == 0 {
		return nil
	}
	costs := make([]any, 0, len(members))
	configured := false
	for _, m := range members {
		value := 1.0
		if weight, ok := balancer.MemberWeights[m.inboundId]; ok && weight > 0 {
			value = weight
			configured = true
		}
		// Anchored regexp: plain cost matching is substring-based in xray, so
		// an unanchored "bal-1-vless" would also swallow "bal-1-vless-2".
		costs = append(costs, map[string]any{
			"regexp": true,
			"match":  "^" + m.tag + "$",
			"value":  value,
		})
	}
	if !configured {
		return nil
	}
	return costs
}

// buildBalancerConfig assembles the balancer profile: members retagged under a
// per-balancer prefix, a routing.balancers entry, and (for leastPing/leastLoad) an observatory.
func (s *SubJsonService) buildBalancerConfig(balancer *model.SubBalancer, entries []subConfigEntry, entryProxies [][]map[string]any) json_util.RawMessage {
	prefix := fmt.Sprintf("bal-%d-", balancer.Id)
	usedTags := make(map[string]bool)
	// Next suffix to try per base: tags are only ever added, so every lower one
	// is taken and resuming there keeps a node-sized member list linear.
	nextSuffix := make(map[string]int)
	var proxies []json_util.RawMessage
	// Members in emission order with their owning inbound, so costs[] can
	// reference the exact retagged tags assigned here.
	var members []balMember
	var firstTag string
	// entryProxies is the pre-extracted proxy outbounds per entry; kind!=0 rows
	// have none. Clone before retagging so the cached map stays reusable.
	for i, entry := range entries {
		if entry.kind != 0 || !slices.Contains(balancer.InboundIds, entry.id) {
			continue
		}
		for _, outbound := range entryProxies[i] {
			protocol, _ := outbound["protocol"].(string)
			base := prefix + balancerMemberSuffix(protocol)
			tag := base
			suffix := max(nextSuffix[base], 2)
			for ; usedTags[tag]; suffix++ {
				tag = fmt.Sprintf("%s-%d", base, suffix)
			}
			nextSuffix[base] = suffix
			usedTags[tag] = true
			member := maps.Clone(outbound)
			member["tag"] = tag
			if raw, err := json.MarshalIndent(member, "", "  "); err == nil {
				members = append(members, balMember{tag: tag, inboundId: entry.id})
				if firstTag == "" {
					firstTag = tag
				}
				proxies = append(proxies, raw)
			}
		}
	}
	if len(proxies) == 0 {
		return nil
	}

	outbounds := append([]json_util.RawMessage{}, proxies...)
	outbounds = append(outbounds, s.defaultOutbounds...)

	// One template per document: two resolves could straddle a profile refresh
	// and pair this document's dns with the other revision's routing.
	template := s.bakedTemplate()
	// Clone the shared routing subtree (and each rule map) before pointing
	// rules at the balancer.
	baseRouting, _ := template["routing"].(map[string]any)
	routing := make(map[string]any, len(baseRouting)+1)
	maps.Copy(routing, baseRouting)
	baseRules, _ := baseRouting["rules"].([]any)
	rules := make([]any, 0, len(baseRules)+1)
	for _, rule := range baseRules {
		ruleMap, ok := rule.(map[string]any)
		if !ok {
			rules = append(rules, rule)
			continue
		}
		ruleMap = maps.Clone(ruleMap)
		if ruleMap["outboundTag"] == "proxy" {
			delete(ruleMap, "outboundTag")
			ruleMap["balancerTag"] = subBalancerTag
		}
		rules = append(rules, ruleMap)
	}
	routing["rules"] = rules
	isObservatory := balancer.Strategy == "leastPing" || balancer.Strategy == "leastLoad"
	strategyEntry := map[string]any{"type": balancer.Strategy}
	if costs := leastLoadCosts(balancer, members); costs != nil {
		strategyEntry["settings"] = map[string]any{"costs": costs}
	}
	balancerEntry := map[string]any{
		"tag":      subBalancerTag,
		"selector": []string{prefix},
		"strategy": strategyEntry,
	}
	if isObservatory && firstTag != "" {
		// With all probes failing, route to the first member instead of
		// failing dispatch.
		balancerEntry["fallbackTag"] = firstTag
	}
	routing["balancers"] = []any{balancerEntry}

	newConfigJson := make(map[string]any, len(template)+2)
	maps.Copy(newConfigJson, template)
	newConfigJson["outbounds"] = outbounds
	newConfigJson["remarks"] = balancer.Remark
	newConfigJson["routing"] = routing
	// leastPing/leastLoad require a burst observatory (Xray refuses to start
	// them without one); fallbackTag above covers the probe-outage case.
	if isObservatory {
		newConfigJson["burstObservatory"] = s.balancerObservatory(prefix, balancer)
	}

	config, _ := json.MarshalIndent(newConfigJson, "", "  ")
	return config
}

func (s *SubJsonService) getConfig(subReq *SubService, inbound *model.Inbound, client model.Client, host string) []json_util.RawMessage {
	var newJsonArray []json_util.RawMessage
	ssState := service.ShadowsocksRealityInvalid
	if inbound.Protocol == model.Shadowsocks {
		state, err := service.ClassifyShadowsocksReality(inbound)
		if err != nil || (state != service.ShadowsocksRealityOrdinary && state != service.ShadowsocksRealityProtected) {
			return nil
		}
		ssState = state
	}
	stream := s.streamData(inbound.StreamSettings, subKey(client))
	if inbound.Protocol == model.Shadowsocks && ssState == service.ShadowsocksRealityOrdinary {
		dropInactiveShadowsocksReality(stream)
	}

	// When externalProxy is empty the JSON config falls back to a
	// synthetic one whose `dest` is the host the client connects to.
	// For node-managed inbounds we want the node's address — request
	// host won't reach the right xray. resolveInboundAddress already
	// implements the node→subscriber-host fallback chain.
	defaultDest := subReq.resolveInboundAddress(inbound)
	if defaultDest == "" {
		defaultDest = host
	}

	// Per-inbound xmux takes precedence over the global subJsonMux.
	// When xmux is present inside xhttpSettings, XHTTP multiplexing
	// is handled by xmux — don't also set the legacy outbound.Mux.
	mux := s.mux
	if xhttp, ok := stream["xhttpSettings"].(map[string]any); ok {
		if _, hasXmux := xhttp["xmux"]; hasXmux {
			mux = ""
		}
	}

	externalProxies, ok := stream["externalProxy"].([]any)
	hasExternalProxy := ok && len(externalProxies) > 0
	if !hasExternalProxy {
		externalProxies = []any{
			map[string]any{
				"forceTls": "same",
				"dest":     defaultDest,
				"port":     float64(inbound.Port),
				"remark":   "",
			},
		}
	}

	delete(stream, "externalProxy")
	network, _ := stream["network"].(string)
	originalSecurity, _ := stream["security"].(string)

	for _, ep := range externalProxies {
		extPrxy, ok := ep.(map[string]any)
		if !ok {
			continue
		}
		forceTls, _ := extPrxy["forceTls"].(string)
		if inbound.Protocol == model.Shadowsocks && originalSecurity == "reality" && (forceTls == "none" || forceTls == "tls") {
			continue
		}
		// Expand the host's {{VAR}} remark template for this client (no-op for
		// the synthetic/legacy entry) before it's used as the config remark.
		subReq.renderHostRemark(inbound, client, extPrxy, network)
		inbound.Listen, _ = extPrxy["dest"].(string)
		if port, ok := extPrxy["port"].(float64); ok {
			inbound.Port = int(port)
		}
		newStream := cloneStreamForExternalProxy(stream)
		switch forceTls {
		case "tls":
			if newStream["security"] != "tls" {
				newStream["security"] = "tls"
				newStream["tlsSettings"] = map[string]any{}
			}
		case "none":
			if newStream["security"] != "none" {
				newStream["security"] = "none"
				delete(newStream, "tlsSettings")
			}
		}
		security, _ := newStream["security"].(string)
		if hasExternalProxy {
			applyExternalProxyTLSToStream(extPrxy, newStream, security)
			liftHostTLSVerification(newStream)
		}
		applyHostStreamOverrides(extPrxy, newStream)
		if tlsSettings, ok := newStream["tlsSettings"].(map[string]any); ok && security == "tls" {
			cs, _ := tlsSettings["cipherSuites"].(string)
			fp, _ := tlsSettings["fingerprint"].(string)
			if pinned := fingerprintForCipherSuites(fp, cs); pinned != fp {
				tlsSettings["fingerprint"] = pinned
			}
		}
		if finalmask, ok := newStream["finalmask"].(map[string]any); ok {
			newStream["finalmask"] = withLegacyFragmentRanges(finalmask)
		}
		// A host's legacy hop still needs the mask; the last-merged hop, the host's, wins.
		maskcompat.UpgradeLegacyUDPHop(newStream["finalmask"])
		maskcompat.NormalizeUDPHop(newStream["finalmask"])
		streamSettings, _ := json.MarshalIndent(newStream, "", "  ")
		hostMux := hostMuxOverride(extPrxy)

		var newOutbounds []json_util.RawMessage

		switch inbound.Protocol {
		case "vmess":
			newOutbounds = append(newOutbounds, s.genVnext(inbound, streamSettings, client, jsonMux(mux, hostMux)))
		case "vless":
			vc := client
			vc.ID = applyVlessRoute(client.ID, hostVlessRoute(extPrxy))
			// Same gate the raw link and the Clash proxy apply: a flow left
			// over from a transport Vision supported produces an outbound
			// xray refuses to start.
			newNetwork, _ := newStream["network"].(string)
			if vc.Flow != "" && !vlessFlowAllowed(newNetwork, security, subReq.linkSettings(inbound)) {
				vc.Flow = ""
			}
			newOutbounds = append(newOutbounds, s.genVless(subReq, inbound, streamSettings, vc, jsonMux(mux, hostMux)))
		case "trojan", "shadowsocks":
			newOutbounds = append(newOutbounds, s.genServer(subReq, inbound, streamSettings, client, jsonMux(mux, hostMux)))
		case "hysteria":
			newOutbounds = append(newOutbounds, s.genHy(subReq, inbound, newStream, client, jsonMux(mux, hostMux)))
		case "masque":
			newOutbounds = append(newOutbounds, s.genMasque(inbound, newStream, client))
		case "wireguard":
			wgOutbound := s.genWireguard(subReq, inbound, newStream, client)
			if wgOutbound == nil {
				continue
			}
			newOutbounds = append(newOutbounds, wgOutbound)
		case "amneziawg", "tuic":
			continue
		}

		newOutbounds = append(newOutbounds, s.defaultOutbounds...)
		newConfigJson := make(map[string]any)
		maps.Copy(newConfigJson, s.bakedTemplate())

		transport, _ := newStream["network"].(string)
		newConfigJson["outbounds"] = newOutbounds
		newConfigJson["remarks"] = subReq.endpointRemark(inbound, client.Email, extPrxy, transport)

		newConfig, _ := json.MarshalIndent(newConfigJson, "", "  ")
		newJsonArray = append(newJsonArray, newConfig)
	}

	return newJsonArray
}

// dropInactiveShadowsocksReality keeps server-only REALITY blocks out of an
// ordinary SS client stream; protected rows keep their sanitized projection.
func dropInactiveShadowsocksReality(stream map[string]any) {
	for key := range stream {
		if strings.EqualFold(key, "realitySettings") {
			delete(stream, key)
		}
	}
}

func (s *SubJsonService) streamData(stream string, clientKey string) map[string]any {
	streamSettings := unmarshalStreamSettings(stream)
	if streamSettings == nil {
		streamSettings = map[string]any{}
	}
	security, _ := streamSettings["security"].(string)
	switch security {
	case "tls":
		if tlsSettings, ok := streamSettings["tlsSettings"].(map[string]any); ok {
			streamSettings["tlsSettings"] = s.tlsData(tlsSettings)
		} else {
			delete(streamSettings, "tlsSettings")
		}
	case "reality":
		if realitySettings, ok := streamSettings["realitySettings"].(map[string]any); ok {
			streamSettings["realitySettings"] = s.realityData(realitySettings, clientKey)
		} else {
			delete(streamSettings, "realitySettings")
		}
	}
	delete(streamSettings, "sockopt")
	dropServerOnlyFinalMasks(streamSettings["finalmask"])

	// The inbound's own hop range becomes a mask first, so the global default yields to it.
	maskcompat.UpgradeLegacyUDPHop(streamSettings["finalmask"])
	if s.finalMask != "" {
		s.applyGlobalFinalMask(streamSettings)
	}

	// remove proxy protocol
	network, _ := streamSettings["network"].(string)
	switch network {
	case "tcp":
		streamSettings["tcpSettings"] = s.removeAcceptProxy(streamSettings["tcpSettings"])
	case "ws":
		streamSettings["wsSettings"] = s.removeAcceptProxy(streamSettings["wsSettings"])
	case "httpupgrade":
		streamSettings["httpupgradeSettings"] = s.removeAcceptProxy(streamSettings["httpupgradeSettings"])
	case "xhttp":
		streamSettings["xhttpSettings"] = s.removeAcceptProxy(streamSettings["xhttpSettings"])
		if xhttp, ok := streamSettings["xhttpSettings"].(map[string]any); ok {
			delete(xhttp, "noSSEHeader")
			delete(xhttp, "scMaxBufferedPosts")
			delete(xhttp, "scStreamUpServerSecs")
			delete(xhttp, "serverMaxHeaderBytes")
			delete(xhttp, "h2Params")
			// Values matching xray-core's own defaults stay off the wire:
			// old panels seeded them into every stored config and the
			// literal scMinPostsIntervalMs=30 is a DPI fingerprint (#5141).
			if v, _ := xhttp["scMaxEachPostBytes"].(string); v == "" || v == "1000000" {
				delete(xhttp, "scMaxEachPostBytes")
			}
			if v, _ := xhttp["scMinPostsIntervalMs"].(string); v == "" || v == "30" {
				delete(xhttp, "scMinPostsIntervalMs")
			}
		}
	}
	return streamSettings
}

func (s *SubJsonService) applyGlobalFinalMask(streamSettings map[string]any) {
	var fm map[string]any
	if err := json.Unmarshal([]byte(s.finalMask), &fm); err != nil || len(fm) == 0 {
		return
	}
	// The global hop range is a default: an inbound that advertises its own keeps it.
	if maskcompat.HasUDPHopMask(streamSettings["finalmask"]) {
		fm = maskcompat.WithoutUDPHop(fm)
	}
	merged := mergeFinalMask(streamSettings["finalmask"], fm)
	if len(merged) > 0 {
		streamSettings["finalmask"] = merged
	}
}

func (s *SubJsonService) removeAcceptProxy(setting any) map[string]any {
	netSettings, ok := setting.(map[string]any)
	if ok {
		delete(netSettings, "acceptProxyProtocol")
	}
	return netSettings
}

func (s *SubJsonService) tlsData(tData map[string]any) map[string]any {
	tlsData := make(map[string]any, 1)
	tlsClientSettings, _ := tData["settings"].(map[string]any)

	tlsData["serverName"] = tData["serverName"]
	tlsData["alpn"] = tData["alpn"]
	if fingerprint, ok := tlsClientSettings["fingerprint"].(string); ok {
		tlsData["fingerprint"] = fingerprint
	}
	if cs, ok := tData["cipherSuites"].(string); ok && cs != "" {
		tlsData["cipherSuites"] = cs
	}
	putClientTLSVerification(tlsData, tlsClientSettings)
	return tlsData
}

// liftHostTLSVerification moves the host overrides applyExternalProxyTLSToStream
// wrote into the panel-shaped tlsSettings.settings up to where xray reads them.
func liftHostTLSVerification(stream map[string]any) {
	tlsSettings, _ := stream["tlsSettings"].(map[string]any)
	inner, ok := tlsSettings["settings"].(map[string]any)
	if !ok {
		return
	}
	delete(tlsSettings, "settings")
	putClientTLSVerification(tlsSettings, inner)
}

func putClientTLSVerification(tlsData map[string]any, tlsClientSettings map[string]any) {
	if ech, ok := tlsClientSettings["echConfigList"].(string); ok && ech != "" {
		tlsData["echConfigList"] = ech
	}
	if vcn, ok := verifyPeerCertByNameValue(tlsClientSettings); ok {
		tlsData["verifyPeerCertByName"] = vcn
	}
	// xray-core now parses pinnedPeerCertSha256 as a comma-separated string, not
	// an array; emit the joined form so v2ray clients can import the config (#5401).
	if pins, ok := pinnedSha256List(tlsClientSettings); ok {
		tlsData["pinnedPeerCertSha256"] = strings.Join(pins, ",")
	}
}

func (s *SubJsonService) realityData(rData map[string]any, clientKey string) map[string]any {
	rltyData := make(map[string]any, 1)
	rltyClientSettings, _ := rData["settings"].(map[string]any)

	rltyData["show"] = false
	rltyData["publicKey"] = rltyClientSettings["publicKey"]
	rltyData["fingerprint"] = rltyClientSettings["fingerprint"]
	rltyData["mldsa65Verify"] = rltyClientSettings["mldsa65Verify"]

	seed, _ := rltyClientSettings["spiderX"].(string)
	rltyData["spiderX"] = deriveSpiderX(seed, clientKey)
	shortIds, ok := rData["shortIds"].([]any)
	if ok && len(shortIds) > 0 {
		rltyData["shortId"], _ = shortIds[random.Num(len(shortIds))].(string)
	} else {
		rltyData["shortId"] = ""
	}
	serverNames, ok := rData["serverNames"].([]any)
	if ok && len(serverNames) > 0 {
		rltyData["serverName"], _ = serverNames[random.Num(len(serverNames))].(string)
	} else {
		rltyData["serverName"] = ""
	}

	return rltyData
}

// jsonMux picks the per-host mux override when present, else the global mux.
func jsonMux(global, override string) string {
	if override != "" {
		return override
	}
	return global
}

func (s *SubJsonService) genVnext(inbound *model.Inbound, streamSettings json_util.RawMessage, client model.Client, mux string) json_util.RawMessage {
	outbound := Outbound{
		Protocol: string(inbound.Protocol),
		Tag:      "proxy",
	}
	if mux != "" {
		outbound.Mux = json_util.RawMessage(mux)
	}
	outbound.StreamSettings = streamSettings

	security := normalizeVmessSecurity(client.Security)
	outbound.Settings = map[string]any{
		"address":  inbound.Listen,
		"port":     inbound.Port,
		"id":       client.ID,
		"security": security,
		"level":    8,
	}

	result, _ := json.MarshalIndent(outbound, "", "  ")
	return result
}

func (s *SubJsonService) genVless(subReq *SubService, inbound *model.Inbound, streamSettings json_util.RawMessage, client model.Client, mux string) json_util.RawMessage {
	outbound := Outbound{
		Protocol: string(inbound.Protocol),
		Tag:      "proxy",
	}
	if mux != "" {
		outbound.Mux = json_util.RawMessage(mux)
	}
	outbound.StreamSettings = streamSettings

	settings := map[string]any{
		"address":    inbound.Listen,
		"port":       inbound.Port,
		"id":         client.ID,
		"encryption": vlessClientEncryption(subReq.linkSettings(inbound)),
		"level":      8,
	}
	if client.Flow != "" && !inbound.DisableFlow {
		settings["flow"] = client.Flow
		outbound.Mux = muxWithoutTCP(mux)
	}
	outbound.Settings = settings
	result, _ := json.MarshalIndent(outbound, "", "  ")
	return result
}

// XTLS flows reject TCP mux.cool ("unexpected network TCP"); concurrency -1
// turns only that off and keeps the XUDP keys (Xray reads them under enabled).
func muxWithoutTCP(mux string) json_util.RawMessage {
	if mux == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(mux), &m); err != nil || m == nil {
		return nil
	}
	m["concurrency"] = -1
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return json_util.RawMessage(out)
}

func (s *SubJsonService) genServer(subReq *SubService, inbound *model.Inbound, streamSettings json_util.RawMessage, client model.Client, mux string) json_util.RawMessage {
	outbound := Outbound{}

	serverData := make([]ServerSetting, 1)
	serverData[0] = ServerSetting{
		Address:  inbound.Listen,
		Port:     inbound.Port,
		Level:    8,
		Password: client.Password,
	}

	if inbound.Protocol == model.Shadowsocks {
		inboundSettings := subReq.linkSettings(inbound)
		method, _ := inboundSettings["method"].(string)
		serverData[0].Method = method

		// server password in multi-user 2022 protocols
		if strings.HasPrefix(method, "2022") {
			if serverPassword, ok := inboundSettings["password"].(string); ok {
				serverData[0].Password = fmt.Sprintf("%s:%s", serverPassword, client.Password)
			}
		}
	}

	outbound.Protocol = string(inbound.Protocol)
	outbound.Tag = "proxy"
	if mux != "" {
		outbound.Mux = json_util.RawMessage(mux)
	}
	outbound.StreamSettings = streamSettings

	// Wrap the endpoint in a "servers" array (the standard Xray schema for
	// Shadowsocks/Trojan outbounds). The flat top-level form only parses on very
	// recent xray-core; older bundled cores (e.g. in v2rayN) reject it, so SS
	// links fail to connect. See genVnext/genVless for the VMess/VLESS shape.
	server := map[string]any{
		"address":  serverData[0].Address,
		"port":     serverData[0].Port,
		"password": serverData[0].Password,
		"level":    8,
	}
	if inbound.Protocol == model.Shadowsocks {
		server["method"] = serverData[0].Method
	}
	outbound.Settings = map[string]any{
		"servers": []any{server},
	}

	result, _ := json.MarshalIndent(outbound, "", "  ")
	return result
}

func (s *SubJsonService) genHy(subReq *SubService, inbound *model.Inbound, newStream map[string]any, client model.Client, mux string) json_util.RawMessage {
	outbound := Outbound{
		Protocol: string(inbound.Protocol),
		Tag:      "proxy",
	}

	if mux != "" {
		outbound.Mux = json_util.RawMessage(mux)
	}

	var stream map[string]any
	version, _ := subReq.linkSettings(inbound)["version"].(float64)
	outbound.Settings = map[string]any{
		"version": int(version),
		"address": inbound.Listen,
		"port":    inbound.Port,
	}

	_ = json.Unmarshal([]byte(inbound.StreamSettings), &stream)
	hyStream, _ := stream["hysteriaSettings"].(map[string]any)
	outHyStream := map[string]any{
		"version": int(version),
		"auth":    client.Auth,
	}
	if udpIdleTimeout, ok := hyStream["udpIdleTimeout"].(float64); ok {
		outHyStream["udpIdleTimeout"] = int(udpIdleTimeout)
	}
	if masquerade, ok := hyStream["masquerade"].(map[string]any); ok {
		outHyStream["masquerade"] = masquerade
	}
	newStream["hysteriaSettings"] = outHyStream

	if finalmask, ok := hyStream["finalmask"].(map[string]any); ok {
		newStream["finalmask"] = mergeFinalMask(newStream["finalmask"], finalmask)
	}
	maskcompat.UpgradeLegacyUDPHop(newStream["finalmask"])
	maskcompat.NormalizeUDPHop(newStream["finalmask"])

	newStream["network"] = "hysteria"
	newStream["security"] = "tls"

	outbound.StreamSettings, _ = json.MarshalIndent(newStream, "", "  ")

	result, _ := json.MarshalIndent(outbound, "", "  ")
	return result
}

// genMasque builds the client side of a MASQUE inbound: the server reads only the
// path, and authenticates the CONNECT-IP request by the client's email and password.
func (s *SubJsonService) genMasque(inbound *model.Inbound, newStream map[string]any, client model.Client) json_util.RawMessage {
	outbound := Outbound{
		Protocol: string(inbound.Protocol),
		Tag:      "proxy",
		Settings: map[string]any{
			"address": inbound.Listen,
			"port":    inbound.Port,
		},
	}
	masqueSettings := map[string]any{"user": client.Email, "pass": client.Password}
	if server, ok := newStream["masqueSettings"].(map[string]any); ok {
		if path, ok := server["path"].(string); ok && path != "" {
			masqueSettings["path"] = path
		}
	}
	newStream["masqueSettings"] = masqueSettings
	newStream["network"] = "masque"
	newStream["security"] = "tls"
	outbound.StreamSettings, _ = json.MarshalIndent(newStream, "", "  ")

	result, _ := json.MarshalIndent(outbound, "", "  ")
	return result
}

// genWireguard builds an Xray wireguard outbound for a native WireGuard inbound,
// mirroring genWireguardLink: the peer public key is derived from the inbound
// secretKey, the client owns the private key / tunnel address / pre-shared key,
// and the peer routes the full tunnel. Returns nil when the client has no key.
func (s *SubJsonService) genWireguard(subReq *SubService, inbound *model.Inbound, stream map[string]any, client model.Client) json_util.RawMessage {
	if client.PrivateKey == "" {
		return nil
	}

	inboundSettings := subReq.linkSettings(inbound)
	secretKey, _ := inboundSettings["secretKey"].(string)

	peer := map[string]any{
		"endpoint":   joinHostPort(inbound.Listen, inbound.Port),
		"allowedIPs": []string{"0.0.0.0/0", "::/0"},
	}
	if secretKey != "" {
		if pub, err := wgutil.PublicKeyFromPrivate(secretKey); err == nil {
			peer["publicKey"] = pub
		}
	}
	if client.PreSharedKey != "" {
		peer["preSharedKey"] = client.PreSharedKey
	}
	if ka := client.KeepAliveSeconds(); ka > 0 {
		peer["keepAlive"] = ka
	}

	settings := map[string]any{
		"secretKey": client.PrivateKey,
		"peers":     []any{peer},
	}
	if len(client.AllowedIPs) > 0 {
		settings["address"] = client.AllowedIPs
	}
	if mtu, ok := inboundSettings["mtu"].(float64); ok && mtu > 0 {
		settings["mtu"] = int(mtu)
	}

	outbound := map[string]any{
		"protocol": string(inbound.Protocol),
		"tag":      "proxy",
		"settings": settings,
	}
	if finalmask, ok := stream["finalmask"].(map[string]any); ok && hasFinalMaskContent(finalmask) {
		outbound["streamSettings"] = map[string]any{"finalmask": finalmask}
	}
	result, _ := json.MarshalIndent(outbound, "", "  ")
	return result
}

func (s *SubJsonService) genStatusNodeConfig(node statusNode) json_util.RawMessage {
	newConfigJson := make(map[string]any)
	maps.Copy(newConfigJson, s.configJson)
	if s.dnsBlock != nil {
		newConfigJson["dns"] = s.dnsBlock
	}
	newOutbounds := []json_util.RawMessage{node.outbound()}
	if node.blocked {
		// Keep the local template and DNS, but discard routes and probes that
		// could refer to direct outbounds or real subscription nodes.
		delete(newConfigJson, "routing")
		delete(newConfigJson, "observatory")
		delete(newConfigJson, "burstObservatory")
	} else {
		newOutbounds = append(newOutbounds, s.defaultOutbounds...)
	}
	newConfigJson["outbounds"] = newOutbounds
	newConfigJson["remarks"] = node.remark

	newConfig, _ := json.MarshalIndent(newConfigJson, "", "  ")
	return newConfig
}

func mergeFinalMask(base any, extra map[string]any) map[string]any {
	merged := map[string]any{}
	if baseMap, ok := base.(map[string]any); ok {
		for key, value := range baseMap {
			switch key {
			case "tcp", "udp":
				if masks, ok := value.([]any); ok {
					merged[key] = append([]any(nil), masks...)
				}
			default:
				merged[key] = value
			}
		}
	}

	for key, value := range extra {
		switch key {
		case "tcp", "udp":
			baseMasks, _ := merged[key].([]any)
			extraMasks, _ := value.([]any)
			if len(extraMasks) > 0 {
				merged[key] = append(baseMasks, extraMasks...)
			}
		case "quicParams":
			if _, exists := merged[key]; !exists {
				merged[key] = value
			}
		default:
			merged[key] = value
		}
	}

	return merged
}

type Outbound struct {
	Protocol       string               `json:"protocol"`
	Tag            string               `json:"tag"`
	StreamSettings json_util.RawMessage `json:"streamSettings"`
	Mux            json_util.RawMessage `json:"mux,omitempty"`
	Settings       map[string]any       `json:"settings,omitempty"`
}

type ServerSetting struct {
	Password string `json:"password"`
	Level    int    `json:"level"`
	Address  string `json:"address"`
	Port     int    `json:"port"`
	Flow     string `json:"flow,omitempty"`
	Method   string `json:"method,omitempty"`
}
