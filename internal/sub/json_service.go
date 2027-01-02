package sub

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/link"
	"github.com/mhsanaei/3x-ui/v3/internal/util/maskcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/util/streamcompat"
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

	simpleTemplate map[string]any

	SubService *SubService
}

type bakedRoutingState struct {
	spec       jsonRoutingSpec
	configJson map[string]any
}

// NewSubJsonService creates a new JSON subscription service with the given configuration.
func NewSubJsonService(mux string, rules string, finalMask string, routingRules string, subService *SubService) *SubJsonService {
	// A blank profile is none: counted as one, it would switch off the simple rules and the strategy.
	routingRules = strings.TrimSpace(routingRules)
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

// SetDomainStrategy applies a supported strategy to the simple template only;
// a configured routing profile owns its strategy, including cold or invalid sources.
func (s *SubJsonService) SetDomainStrategy(strategy string) {
	switch strategy {
	case "AsIs", "IPIfNonMatch", "IPOnDemand":
	default:
		return
	}
	if s.routingRules != "" {
		return
	}
	routing, ok := s.configJson["routing"].(map[string]any)
	if !ok {
		return
	}
	baseRules, _ := routing["rules"].([]any)
	rules := slices.Clone(baseRules)
	if resolvesUnmatchedDomains(strategy) && len(rules) > 0 && isBuiltinTerminalProxyRule(rules[len(rules)-1]) {
		rules = rules[:len(rules)-1]
	}
	template := maps.Clone(s.configJson)
	cloneRouting := maps.Clone(routing)
	cloneRouting["domainStrategy"] = strategy
	cloneRouting["rules"] = rules
	template["routing"] = cloneRouting
	s.simpleTemplate = template
}

func isBuiltinTerminalProxyRule(rule any) bool {
	fields, ok := rule.(map[string]any)
	if !ok || len(fields) != 3 {
		return false
	}
	return fields["type"] == "field" && fields["network"] == "tcp,udp" && fields["outboundTag"] == "proxy"
}

// Re-resolved per call so an upstream edit reaches the documents without a
// restart; a failed resolve keeps the last good template.
func (s *SubJsonService) bakedTemplate() map[string]any {
	base := s.configJson
	if s.routingRules == "" && s.simpleTemplate != nil {
		base = s.simpleTemplate
	}
	if s.routingRules == "" && s.dnsBlock == nil {
		return base
	}
	spec := resolveJsonRoutingSpec(s.routingRules)
	s.bakedRoutingMu.Lock()
	defer s.bakedRoutingMu.Unlock()
	if s.bakedRouting != nil {
		if spec.empty() || spec.equal(s.bakedRouting.spec) {
			return s.bakedRouting.configJson
		}
	} else if spec.empty() && s.dnsBlock == nil {
		return base
	}
	template := make(map[string]any, len(base)+2)
	maps.Copy(template, base)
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
	return s.getJSONWithAdvertisedHost(subId, host, "", alwaysReturnArray, observation, wireguardDevice...)
}

func (s *SubJsonService) getJSONWithAdvertisedHost(subId, host, advertisedHost string, alwaysReturnArray bool, observation *subscriptionFetchObservation, wireguardDevice ...string) (string, string, error) {
	return s.getJSONForRequest(context.Background(), subId, host, advertisedHost, alwaysReturnArray, observation, false, wireguardDevice...)
}

func (s *SubJsonService) getJSONForRequest(ctx context.Context, subId, host, advertisedHost string, alwaysReturnArray bool, observation *subscriptionFetchObservation, strictDownload bool, wireguardDevice ...string) (string, string, error) {
	subReq, err := s.SubService.withAdvertisedHost(advertisedHost).ForRequestContext(ctx, host, strictDownload)
	if err != nil {
		return "", "", err
	}
	subReq.fetchObservation = observation
	if len(wireguardDevice) > 0 {
		subReq.wireguardDevice = wireguardDevice[0]
	}
	subReq.subscriptionBody = true
	inbounds, err := subReq.getInboundsBySubId(subId)
	if err != nil {
		return "", "", err
	}
	if err := subReq.requestErr(); err != nil {
		return "", "", err
	}
	externalLinks, err := subReq.getClientExternalLinksBySubId(subId)
	if err != nil {
		return "", "", err
	}
	if err := subReq.requestErr(); err != nil {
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
	balancers := getEnabledSubBalancers(subReq)
	if err := subReq.requestErr(); err != nil {
		return "", "", err
	}
	balancerInbounds := balancerInboundIds(balancers)
	// Hidden inbounds that a balancer selects: their configs only feed balancer members.
	var hidden []subConfigEntry
	// Prepare Inbounds
	for _, inbound := range inbounds {
		if err := subReq.requestErr(); err != nil {
			return "", "", err
		}
		clients := subReq.matchingWireguardDeviceClients(inbound, subId)
		if err := subReq.requestErr(); err != nil {
			return "", "", err
		}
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
		if err := subReq.requestErr(); err != nil {
			return "", "", err
		}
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
			if err := subReq.requestErr(); err != nil {
				return "", "", err
			}
		}

		var inboundConfigs []json_util.RawMessage
		for _, client := range clients {
			if err := subReq.requestErr(); err != nil {
				return "", "", err
			}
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
				if err := subReq.requestErr(); err != nil {
					return "", "", err
				}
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
						if err := subReq.requestErr(); err != nil {
							return "", "", err
						}
						continue
					}
					ordered = append(ordered, orderedSubEntry[func() subConfigEntry]{variant.order, render})
				}
				continue
			}
			effective := inbound
			if effectiveEps, bound := subReq.selectHostEndpoints(&baseInbound, client, "json", baseEps); bound {
				if err := subReq.requestErr(); err != nil {
					return "", "", err
				}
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
			if err := subReq.requestErr(); err != nil {
				return "", "", err
			}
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
			if err := subReq.requestErr(); err != nil {
				return "", "", err
			}
			if entry := render(); len(entry.configs) > 0 {
				entries = append(entries, entry)
			}
			if err := subReq.requestErr(); err != nil {
				return "", "", err
			}
		}
	}
	if err := subReq.validateWireguardDevice(); err != nil {
		return "", "", err
	}
	entries, err = s.appendBalancerEntries(subReq, entries, hidden, balancers)
	if err != nil {
		return "", "", err
	}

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
		if err := subReq.requestErr(); err != nil {
			return "", "", err
		}
		if ext.Enable {
			hasEnabledClient = true
		}
		if !ext.Active {
			seenEmails[ext.Email] = struct{}{}
			hasInactiveExternal = true
			continue
		}
		for _, el := range expandEntryContext(subReq.ctx, ext) {
			if err := subReq.requestErr(); err != nil {
				return "", "", err
			}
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
			if el.Description != "" {
				newConfigJson["meta"] = map[string]any{"serverDescription": el.Description}
			}
			newConfig, _ := json.Marshal(newConfigJson)
			if subReq.strictDownload && !subReq.rendered.take(len(newConfig)) {
				return "", "", ErrSubscriptionPayloadTooLarge
			}
			configArray = append(configArray, newConfig)
		}
		if err := subReq.requestErr(); err != nil {
			return "", "", err
		}
	}

	if len(configArray) == 0 && !hasInactiveExternal && !hasBoundClosed {
		return "", "", subReq.requestErr()
	}

	emails := make([]string, 0, len(seenEmails))
	for e := range seenEmails {
		emails = append(emails, e)
	}
	slices.Sort(emails)
	traffic, _ := subReq.AggregateTrafficByEmails(emails)
	if err := subReq.requestErr(); err != nil {
		return "", "", err
	}
	traffic.Enable = hasEnabledClient
	header = subReq.subscriptionUserinfo(traffic)

	if mode, remark := subReq.resolvePlaceholderRemark(subId, emails, traffic); mode != placeholderNone {
		configArray = []json_util.RawMessage{s.genStatusNodeConfig(statusNode{remark: remark})}
	} else if mode, remark := subReq.resolveInfoNodeRemark(subId, emails, traffic, len(configArray) > 0); mode != infoNodeNone {
		dummyConfig := s.genStatusNodeConfig(statusNode{remark: remark})
		if mode == infoNodeExpired || mode == infoNodeDepleted {
			configArray = []json_util.RawMessage{dummyConfig}
		} else {
			configArray = append([]json_util.RawMessage{dummyConfig}, configArray...)
		}
	}

	if len(configArray) == 0 {
		return "", header, subReq.requestErr()
	}

	if err := subReq.requestErr(); err != nil {
		return "", "", err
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

type subBalancerObservatoryConfig = service.SubBalancerObservatoryConfig

func defaultSubBalancerObservatoryConfig() subBalancerObservatoryConfig {
	return service.DefaultSubBalancerObservatoryConfig()
}

// SetObservatoryConfig applies the historical lax panel setting parsing.
func (s *SubJsonService) SetObservatoryConfig(cfg string) {
	s.observatory = service.ParseSubBalancerObservatoryConfig(cfg)
}

// balancerObservatory is the burst observatory of one balancer: the panel
// config under its override, with an unsafe timing override discarded.
func (s *SubJsonService) balancerObservatory(prefix string, balancer *model.SubBalancer) map[string]any {
	o := service.ResolveSubBalancerObservatory(s.observatory, balancer.Observatory)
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
func (s *SubJsonService) appendBalancerEntries(subReq *SubService, entries, hidden []subConfigEntry, balancers []model.SubBalancer) ([]subConfigEntry, error) {
	if len(balancers) == 0 {
		return entries, nil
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
		if err := subReq.requestErr(); err != nil {
			return nil, err
		}
		config := s.buildBalancerConfig(&balancers[i], sources, entryProxies)
		if config == nil {
			// Balancers are global, sources are this subscriber's: an empty
			// intersection is normal, only a present-but-memberless one warns.
			if selectsPresentBalancer(balancers[i].InboundIds, sources) {
				warnOmittedBalancer(&balancers[i])
			}
			continue
		}
		if subReq.strictDownload && !subReq.rendered.take(len(config)) {
			return nil, ErrSubscriptionPayloadTooLarge
		}
		entries = append(entries, subConfigEntry{
			sortIndex: balancers[i].SortOrder,
			kind:      1,
			id:        balancers[i].Id,
			configs:   []json_util.RawMessage{config},
		})
	}
	return entries, nil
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

func getEnabledSubBalancers(subReq *SubService) []model.SubBalancer {
	var balancers []model.SubBalancer
	if err := subReq.db().Model(&model.SubBalancer{}).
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
	if resolvesUnmatchedDomains(routing["domainStrategy"]) {
		// IPIfNonMatch only applies to standalone documents; keep balancer output on
		// AsIs with the generated terminal route so the balancer stays selected.
		routing["domainStrategy"] = "AsIs"
		rules = append(rules, map[string]any{"type": "field", "network": "tcp,udp", "balancerTag": subBalancerTag})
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
	if inbound.Protocol == model.Shadowsocks {
		state, err := service.ClassifyShadowsocksReality(inbound)
		if err != nil || (state != service.ShadowsocksRealityOrdinary && state != service.ShadowsocksRealityProtected) {
			return nil
		}
	}
	stream := s.streamData(inbound.StreamSettings, subKey(client))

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
	client.Flow = servedFlow(subReq, inbound, client.Flow, network, originalSecurity)

	for _, ep := range externalProxies {
		extPrxy, ok := ep.(map[string]any)
		if !ok {
			continue
		}
		forceTls := forcedSecurity(inbound, extPrxy)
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
		maskcompat.NormalizeSocketMask(newStream["finalmask"])
		streamcompat.ReplaceRefusedValues(newStream)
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
			vc.Flow = linkFlow(inbound, client.Flow, newNetwork, security, subReq.linkSettings(inbound))
			vlessMux := jsonMux(mux, hostMux)
			if newNetwork == "xdrive" {
				vlessMux = muxWithoutQUICBypass(vlessMux)
			}
			newOutbounds = append(newOutbounds, s.genVless(subReq, inbound, streamSettings, vc, vlessMux))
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
		case "amneziawg", "tuic", "mtproto":
			continue
		}

		newOutbounds = append(newOutbounds, s.defaultOutbounds...)
		newConfigJson := make(map[string]any)
		maps.Copy(newConfigJson, s.bakedTemplate())

		transport, _ := newStream["network"].(string)
		newConfigJson["outbounds"] = newOutbounds
		newConfigJson["remarks"] = subReq.endpointRemark(inbound, client.Email, extPrxy, transport)
		// Raw links get the host's description through appendHappServerDescription; JSON
		// configs carry it as Happ's meta.serverDescription, ignored by Xray like remarks (#7709).
		if desc := externalProxyToEndpoint(extPrxy).ServerDescription; desc != "" {
			newConfigJson["meta"] = map[string]any{"serverDescription": desc}
		}

		newConfig, _ := json.MarshalIndent(newConfigJson, "", "  ")
		newJsonArray = append(newJsonArray, newConfig)
	}

	return newJsonArray
}

func (s *SubJsonService) streamData(stream string, clientKey string) map[string]any {
	streamSettings := activeStream(unmarshalStreamSettings(stream))
	model.NormalizeXhttpExtra(streamSettings)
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
	if finalmask, ok := streamSettings["finalmask"].(map[string]any); ok {
		streamSettings["finalmask"] = clientFinalMask(finalmask)
	}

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
	case "hysteria":
		if hysteria, ok := streamSettings["hysteriaSettings"].(map[string]any); ok {
			delete(hysteria, "masquerade")
			delete(hysteria, "udpIdleTimeout")
		}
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
			if v := xhttpRange(xhttp["scMaxEachPostBytes"]); v == "" || v == "1000000" {
				delete(xhttp, "scMaxEachPostBytes")
			}
			if v := xhttpRange(xhttp["scMinPostsIntervalMs"]); v == "" || v == "30" {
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
	addMultiplex(outbound.Settings, outbound.Mux)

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
	addMultiplex(settings, outbound.Mux)
	outbound.Settings = settings
	result, _ := json.MarshalIndent(outbound, "", "  ")
	return result
}

// addMultiplex repeats mux as the settings.multiplex clients on xray-core 26.12.22 (#7364) read;
// they ignore the outbound-level mux, which older clients still need.
func addMultiplex(settings map[string]any, mux json_util.RawMessage) {
	var legacy map[string]any
	if json.Unmarshal(mux, &legacy) != nil {
		return
	}
	if multiplex := outboundcompat.Multiplex(legacy); multiplex != nil {
		settings["multiplex"] = multiplex
	}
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

// muxWithoutQUICBypass drops xudpProxyUDP443 "skip", which sends QUIC around the multiplexed
// connection: XDRIVE has no other one, and the core refuses the outbound.
func muxWithoutQUICBypass(mux string) string {
	var m map[string]any
	if json.Unmarshal([]byte(mux), &m) != nil || m["xudpProxyUDP443"] != "skip" {
		return mux
	}
	delete(m, "xudpProxyUDP443")
	out, err := json.Marshal(m)
	if err != nil {
		return mux
	}
	return string(out)
}

func (s *SubJsonService) genServer(subReq *SubService, inbound *model.Inbound, streamSettings json_util.RawMessage, client model.Client, mux string) json_util.RawMessage {
	settings := map[string]any{
		"address":  inbound.Listen,
		"port":     inbound.Port,
		"password": client.Password,
		"level":    8,
	}
	if inbound.Protocol == model.Shadowsocks {
		inboundSettings := subReq.linkSettings(inbound)
		method, _ := inboundSettings["method"].(string)
		settings["method"] = method

		// server password in multi-user 2022 protocols
		if strings.HasPrefix(method, "2022") {
			if serverPassword, ok := inboundSettings["password"].(string); ok {
				settings["password"] = fmt.Sprintf("%s:%s", serverPassword, client.Password)
			}
		}
	}

	// Flat like genVnext and genVless: xray-core 26.12.22 (#7599) refuses the "servers" list.
	outbound := Outbound{
		Protocol:       string(inbound.Protocol),
		Tag:            "proxy",
		StreamSettings: streamSettings,
		Settings:       settings,
	}
	if mux != "" {
		outbound.Mux = json_util.RawMessage(mux)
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
	newStream["hysteriaSettings"] = outHyStream

	if finalmask, ok := hyStream["finalmask"].(map[string]any); ok {
		newStream["finalmask"] = mergeFinalMask(newStream["finalmask"], clientFinalMask(finalmask))
	}
	maskcompat.UpgradeLegacyUDPHop(newStream["finalmask"])
	maskcompat.NormalizeSocketMask(newStream["finalmask"])
	streamcompat.ReplaceRefusedValues(newStream)

	newStream["network"] = "hysteria"
	newStream["security"] = "tls"

	outbound.StreamSettings, _ = json.MarshalIndent(newStream, "", "  ")

	result, _ := json.MarshalIndent(outbound, "", "  ")
	return result
}

// genMasque builds the client side of a MASQUE inbound: the server reads only the path and checks the
// client's email and password. Its xmux is for the clients, the listener has no use for it.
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
		if xmux, ok := nonEmptyShareObject(server["xmux"]); ok {
			masqueSettings["xmux"] = xmux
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
	dns, _ := inboundSettings["dns"].(string)
	if servers := link.BareIPs(dns); len(servers) > 0 {
		settings["remoteDNS"] = servers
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
