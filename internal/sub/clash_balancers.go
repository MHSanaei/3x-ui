package sub

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type clashProxyRecord struct {
	proxy     map[string]any
	inboundID int
	hidden    bool
}

func clashProxyRecords(inboundID int, hidden bool, proxies []map[string]any) []clashProxyRecord {
	records := make([]clashProxyRecord, 0, len(proxies))
	for _, proxy := range proxies {
		records = append(records, clashProxyRecord{proxy: proxy, inboundID: inboundID, hidden: hidden})
	}
	return records
}

func (s *SubClashService) clashInboundRecords(subReq *SubService, inbound *model.Inbound, client model.Client, host string, hidden bool) []clashProxyRecord {
	if hidden {
		usageShown := maps.Clone(subReq.usageShown)
		defer func() { subReq.usageShown = usageShown }()
		return clashProxyRecords(inbound.Id, true, s.budgetedProxies(subReq, inbound, client, host))
	}
	return clashProxyRecords(inbound.Id, false, s.budgetedProxies(subReq, inbound, client, host))
}

func (s *SubClashService) observatoryConfig() subBalancerObservatoryConfig {
	if s.observatory.Destination == "" && s.observatory.Interval == "" {
		return defaultSubBalancerObservatoryConfig()
	}
	return s.observatory
}

// SetObservatoryConfig applies the historical lax panel setting parsing.
func (s *SubClashService) SetObservatoryConfig(cfg string) {
	s.observatory = service.ParseSubBalancerObservatoryConfig(cfg)
}

func clashEligibleBalancers(balancers []model.SubBalancer) []model.SubBalancer {
	if len(balancers) == 0 {
		return nil
	}
	eligible := make([]model.SubBalancer, 0, len(balancers))
	for _, balancer := range balancers {
		if _, _, ok := clashBalancerGroupType(balancer.Strategy); ok {
			eligible = append(eligible, balancer)
		}
	}
	return eligible
}

func clashBalancerGroupType(strategy string) (groupType, loadStrategy string, ok bool) {
	switch strategy {
	case "leastPing", "leastLoad":
		return "url-test", "", true
	case "roundRobin", "random":
		return "load-balance", "round-robin", true
	default:
		return "", "", false
	}
}

func buildClashConfig(records []clashProxyRecord, allowDirect bool, balancers []model.SubBalancer, observatory subBalancerObservatoryConfig) map[string]any {
	proxies := make([]map[string]any, 0, len(records))
	for _, record := range records {
		proxies = append(proxies, record.proxy)
	}
	ensureUniqueProxyNames(proxies)

	reserved := map[string]struct{}{
		"PROXY": {}, "DIRECT": {}, "REJECT": {}, "REJECT-DROP": {}, "REJECT-TINYGIF": {}, "PASS": {}, "GLOBAL": {},
	}
	for _, proxy := range proxies {
		if name, ok := proxy["name"].(string); ok {
			reserved[name] = struct{}{}
		}
	}

	var balancerGroups []map[string]any
	var balancerNames []string
	for i := range balancers {
		balancer := &balancers[i]
		members := clashBalancerMembers(records, balancer.InboundIds)
		if len(members) == 0 {
			continue
		}
		group := clashBalancerGroup(balancer, members, observatory)
		if group == nil {
			continue
		}
		name := uniqueClashGroupName(strings.TrimSpace(balancer.Remark), balancer.Id, reserved)
		reserved[name] = struct{}{}
		group["name"] = name
		balancerGroups = append(balancerGroups, group)
		balancerNames = append(balancerNames, name)
	}

	proxyNames := make([]string, 0, len(balancerNames)+len(proxies)+1)
	proxyNames = append(proxyNames, balancerNames...)
	for _, record := range records {
		if record.hidden {
			continue
		}
		if isDummyProxy(record.proxy) && len(records) > 1 {
			continue
		}
		if name, ok := record.proxy["name"].(string); ok && name != "" {
			proxyNames = append(proxyNames, name)
		}
	}
	if allowDirect {
		proxyNames = append(proxyNames, "DIRECT")
	}

	proxyGroup := map[string]any{
		"name":    "PROXY",
		"type":    "select",
		"proxies": proxyNames,
	}
	groups := make([]map[string]any, 0, len(balancerGroups)+1)
	groups = append(groups, proxyGroup)
	groups = append(groups, balancerGroups...)

	config := map[string]any{
		"proxies":      proxies,
		"proxy-groups": groups,
		"rules":        []string{"MATCH,PROXY"},
	}
	if !allowDirect {
		config["mode"] = "rule"
	}
	return config
}

func clashBalancerMembers(records []clashProxyRecord, inboundIDs []int) []string {
	members := make([]string, 0)
	for _, record := range records {
		if record.inboundID == 0 || !slices.Contains(inboundIDs, record.inboundID) {
			continue
		}
		if name, ok := record.proxy["name"].(string); ok && name != "" {
			members = append(members, name)
		}
	}
	return members
}

func uniqueClashGroupName(base string, id int, reserved map[string]struct{}) string {
	if base == "" {
		base = fmt.Sprintf("balancer-%d", id)
	}
	name := base
	for suffix := 2; ; suffix++ {
		if _, taken := reserved[name]; !taken {
			return name
		}
		name = fmt.Sprintf("%s-%d", base, suffix)
	}
}

func clashBalancerGroup(balancer *model.SubBalancer, members []string, observatory subBalancerObservatoryConfig) map[string]any {
	groupType, strategy, ok := clashBalancerGroupType(balancer.Strategy)
	if !ok {
		return nil
	}
	effective := observatory
	if balancer.Strategy == "leastPing" || balancer.Strategy == "leastLoad" {
		effective = service.ResolveSubBalancerObservatory(observatory, balancer.Observatory)
	}
	group := map[string]any{
		"name":    "",
		"type":    groupType,
		"proxies": members,
		"url":     effective.Destination,
	}
	if seconds := observatorySeconds(effective.Interval); seconds > 0 {
		group["interval"] = seconds
	}
	if strategy != "" {
		group["strategy"] = strategy
	}
	return group
}

func observatorySeconds(raw string) int {
	d, err := time.ParseDuration(raw)
	if err != nil {
		d = 0
	}
	// Mirror xray timing normalization; unparseable values fall back to 1m and
	// production callers validate the panel setting before this point.
	if d == 0 {
		d = time.Minute
	} else if d < 10*time.Second {
		d = 10 * time.Second
	}
	return int(d / time.Second)
}
