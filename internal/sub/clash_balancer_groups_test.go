package sub

import (
	"fmt"
	"strings"
	"testing"

	yaml "github.com/goccy/go-yaml"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func decodeClashYAML(t *testing.T, body string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode clash yaml: %v\n%s", err, body)
	}
	return doc
}

func clashGroupsByName(t *testing.T, doc map[string]any) map[string]map[string]any {
	t.Helper()
	rawGroups, ok := asAnySlice(doc["proxy-groups"])
	if !ok {
		t.Fatalf("proxy-groups = %#v", doc["proxy-groups"])
	}
	groups := make(map[string]map[string]any, len(rawGroups))
	for _, raw := range rawGroups {
		group, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("proxy group is not a map: %#v", raw)
		}
		name, _ := group["name"].(string)
		groups[name] = group
	}
	return groups
}

func clashGroupProxies(t *testing.T, group map[string]any) []string {
	t.Helper()
	raw, ok := asAnySlice(group["proxies"])
	if !ok {
		t.Fatalf("group %v proxies = %#v", group["name"], group["proxies"])
	}
	out := make([]string, 0, len(raw))
	for _, value := range raw {
		name, ok := value.(string)
		if !ok {
			t.Fatalf("group %v proxy ref is not a string: %#v", group["name"], value)
		}
		out = append(out, name)
	}
	return out
}

func clashIntValue(t *testing.T, value any) int {
	t.Helper()
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case uint64:
		return int(v)
	case float64:
		return int(v)
	default:
		t.Fatalf("value %#v (%T) is not an integer", value, value)
		return 0
	}
}

func TestClashBalancerGroupsMapStrategiesAndMembers(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4701, 1, tcpTLSStream)
	ws := seedSubInbound(t, "s1", "wsin", 4702, 2, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "fast", Strategy: "leastPing", InboundIds: []int{tcp.Id, ws.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "2m"},
	})
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "weighted", Strategy: "leastLoad", InboundIds: []int{tcp.Id}, SortOrder: 2, Enabled: true,
		MemberWeights: map[int]float64{tcp.Id: 0.5},
	})
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "rr", Strategy: "roundRobin", InboundIds: []int{ws.Id}, SortOrder: 3, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://ignored.example/204", Interval: "5m"},
	})
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "rnd", Strategy: "random", InboundIds: []int{tcp.Id}, SortOrder: 4, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://ignored.example/204", Interval: "5m"},
	})
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "off", Strategy: "random", InboundIds: []int{tcp.Id}, SortOrder: 5, Enabled: false,
	})
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "empty", Strategy: "random", InboundIds: []int{9999}, SortOrder: 6, Enabled: true,
	})

	svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}"))
	svc.SetObservatoryConfig(`{"destination":"https://panel.example/204","interval":"90s","timeout":"3s","sampling":5}`)
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	doc := decodeClashYAML(t, out)
	groups := clashGroupsByName(t, doc)

	proxyGroup := groups["PROXY"]
	if proxyGroup == nil || proxyGroup["type"] != "select" {
		t.Fatalf("PROXY group = %#v", proxyGroup)
	}
	if got := strings.Join(clashGroupProxies(t, proxyGroup), ","); got != "tcpin,wsin,Balancer: fast,Balancer: weighted,Balancer: rr,Balancer: rnd,DIRECT" {
		t.Fatalf("PROXY members = %q, want proxies then balancer groups then DIRECT", got)
	}

	fast := groups["Balancer: fast"]
	if fast == nil {
		t.Fatalf("fast group missing: %#v", groups)
	}
	if fast["type"] != "url-test" || fast["url"] != "http://own.example/204" || clashIntValue(t, fast["interval"]) != 120 {
		t.Fatalf("fast group = %#v", fast)
	}
	if got := strings.Join(clashGroupProxies(t, fast), ","); got != "tcpin,wsin" {
		t.Fatalf("fast members = %q", got)
	}

	weighted := groups["Balancer: weighted"]
	if weighted == nil || weighted["type"] != "url-test" || weighted["url"] != "https://panel.example/204" || clashIntValue(t, weighted["interval"]) != 90 {
		t.Fatalf("weighted group = %#v", weighted)
	}
	if got := strings.Join(clashGroupProxies(t, weighted), ","); got != "tcpin" {
		t.Fatalf("weighted members = %q", got)
	}

	rr := groups["Balancer: rr"]
	if rr == nil || rr["type"] != "load-balance" || rr["strategy"] != "round-robin" || rr["url"] != "https://panel.example/204" || clashIntValue(t, rr["interval"]) != 90 {
		t.Fatalf("rr group = %#v", rr)
	}
	if got := strings.Join(clashGroupProxies(t, rr), ","); got != "wsin" {
		t.Fatalf("rr members = %q", got)
	}

	rnd := groups["Balancer: rnd"]
	if rnd == nil || rnd["type"] != "load-balance" || rnd["strategy"] != "round-robin" || rnd["url"] != "https://panel.example/204" || clashIntValue(t, rnd["interval"]) != 90 {
		t.Fatalf("rnd group = %#v", rnd)
	}
	if got := strings.Join(clashGroupProxies(t, rnd), ","); got != "tcpin" {
		t.Fatalf("rnd members = %q", got)
	}

	for _, omitted := range []string{"Balancer: off", "Balancer: empty"} {
		if _, exists := groups[omitted]; exists {
			t.Fatalf("group %q must not be emitted", omitted)
		}
	}
}

func TestClashExcludedInboundStaysOutOfBalancerGroups(t *testing.T) {
	seedSubDB(t)
	shown := seedSubInbound(t, "s1", "shown", 4711, 1, tcpTLSStream)
	hidden := seedSubInbound(t, "s1", "hidden", 4712, 2, wsTLSStream)
	hideInbound(t, hidden)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "only-hidden", Strategy: "random", InboundIds: []int{hidden.Id}, SortOrder: 1, Enabled: true,
	})
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "both", Strategy: "random", InboundIds: []int{shown.Id, hidden.Id}, SortOrder: 2, Enabled: true,
	})

	svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	if strings.Contains(out, "hidden") {
		t.Fatalf("excluded inbound leaked into the Clash profile:\n%s", out)
	}
	groups := clashGroupsByName(t, decodeClashYAML(t, out))
	if _, exists := groups["Balancer: only-hidden"]; exists {
		t.Fatalf("balancer with no visible member must be omitted: %#v", groups)
	}
	if got := strings.Join(clashGroupProxies(t, groups["Balancer: both"]), ","); got != "shown" {
		t.Fatalf("both members = %q, want only visible shown", got)
	}
	if got := strings.Join(clashGroupProxies(t, groups["PROXY"]), ","); got != "shown,Balancer: both,DIRECT" {
		t.Fatalf("PROXY members = %q", got)
	}
}

func TestClashBalancerGroupNamesStayUnique(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4721, 1, tcpTLSStream)
	seedSubBalancer(t, &model.SubBalancer{Remark: "PROXY", Strategy: "random", InboundIds: []int{tcp.Id}, SortOrder: 1, Enabled: true})
	seedSubBalancer(t, &model.SubBalancer{Remark: "tcpin", Strategy: "random", InboundIds: []int{tcp.Id}, SortOrder: 2, Enabled: true})
	seedSubBalancer(t, &model.SubBalancer{Remark: "auto", Strategy: "random", InboundIds: []int{tcp.Id}, SortOrder: 3, Enabled: true})
	seedSubBalancer(t, &model.SubBalancer{Remark: "auto", Strategy: "random", InboundIds: []int{tcp.Id}, SortOrder: 4, Enabled: true})

	svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	groups := clashGroupsByName(t, decodeClashYAML(t, out))
	for _, name := range []string{"PROXY", "Balancer: PROXY", "Balancer: tcpin", "Balancer: auto", "Balancer: auto-2"} {
		if groups[name] == nil {
			t.Fatalf("group %q missing; groups = %#v", name, groups)
		}
	}
	if got := strings.Join(clashGroupProxies(t, groups["PROXY"]), ","); got != "tcpin,Balancer: PROXY,Balancer: tcpin,Balancer: auto,Balancer: auto-2,DIRECT" {
		t.Fatalf("PROXY members = %q", got)
	}
}

func TestClashLegacyBalancerGroupsFilterMembers(t *testing.T) {
	seedSubDB(t)
	legacy := seedSubProtocolInbound(t, "s1", "vmleg", 4731, 1, `{"network":"tcp","security":"none"}`, model.VMESS)
	reality := seedSubProtocolInbound(t, "s1", "reality", 4732, 2, `{"network":"tcp","security":"reality","realitySettings":{"serverNames":["r.example.com"],"shortIds":["ab12"],"settings":{"publicKey":"pub","fingerprint":"chrome"}}}`, model.VLESS)
	seedSubBalancer(t, &model.SubBalancer{Remark: "mix", Strategy: "roundRobin", InboundIds: []int{legacy.Id, reality.Id}, SortOrder: 1, Enabled: true})
	seedSubBalancer(t, &model.SubBalancer{Remark: "reality-only", Strategy: "roundRobin", InboundIds: []int{reality.Id}, SortOrder: 2, Enabled: true})

	svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}"))
	out, _, err := svc.GetClashLegacy("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClashLegacy: %v", err)
	}
	groups := clashGroupsByName(t, decodeClashYAML(t, out))
	if groups["Balancer: mix"] == nil || strings.Join(clashGroupProxies(t, groups["Balancer: mix"]), ",") != "vmleg" {
		t.Fatalf("legacy mix group = %#v, want only vmleg", groups["Balancer: mix"])
	}
	if _, exists := groups["Balancer: reality-only"]; exists {
		t.Fatalf("legacy group with no compatible members must be omitted: %#v", groups)
	}
	if got := strings.Join(clashGroupProxies(t, groups["PROXY"]), ","); got != "vmleg,Balancer: mix,DIRECT" {
		t.Fatalf("legacy PROXY members = %q", got)
	}
}

func TestClashBalancerGroupsSurviveCustomRouting(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4741, 1, tcpTLSStream)
	seedSubBalancer(t, &model.SubBalancer{Remark: "fast", Strategy: "leastPing", InboundIds: []int{tcp.Id}, SortOrder: 1, Enabled: true})
	rules := `rules:
  - "DOMAIN,example.com,Balancer: fast"
  - "MATCH,Balancer: fast"
`
	svc := NewSubClashService(true, rules, false, NewSubService("{{INBOUND}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash with custom routing: %v", err)
	}
	doc := decodeClashYAML(t, out)
	groups := clashGroupsByName(t, doc)
	if groups["Balancer: fast"] == nil {
		t.Fatalf("balancer group missing after custom routing: %#v", groups)
	}
	rawRules, _ := asAnySlice(doc["rules"])
	if len(rawRules) != 2 || rawRules[0] != "DOMAIN,example.com,Balancer: fast" || rawRules[1] != "MATCH,Balancer: fast" {
		t.Fatalf("rules = %#v, want custom rules targeting the balancer group", rawRules)
	}
}

func TestClashInvalidStrategyDoesNotLeakHiddenInbound(t *testing.T) {
	for _, strategy := range []string{"", "fastest"} {
		t.Run(strategy, func(t *testing.T) {
			seedSubDB(t)
			seedSubInbound(t, "s1", "shown", 4751, 1, tcpTLSStream)
			hidden := seedSubInbound(t, "s1", "hidden", 4752, 2, wsTLSStream)
			hideInbound(t, hidden)
			seedSubBalancer(t, &model.SubBalancer{
				Remark: "broken", Strategy: strategy, InboundIds: []int{hidden.Id}, SortOrder: 1, Enabled: true,
			})

			svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}"))
			out, _, err := svc.GetClash("s1", "req.example.com")
			if err != nil {
				t.Fatalf("GetClash: %v", err)
			}
			if strings.Contains(out, "hidden") {
				t.Fatalf("hidden inbound leaked into Clash profile for unsupported strategy:\n%s", out)
			}
			groups := clashGroupsByName(t, decodeClashYAML(t, out))
			if _, exists := groups["broken"]; exists {
				t.Fatalf("unsupported strategy must not emit a group: %#v", groups)
			}
			if got := strings.Join(clashGroupProxies(t, groups["PROXY"]), ","); got != "shown,DIRECT" {
				t.Fatalf("PROXY members = %q, want shown,DIRECT", got)
			}
		})
	}
}

func TestClashBalancerObservatoryIntervalNormalization(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4771, 1, tcpTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "fast", Strategy: "leastPing", InboundIds: []int{tcp.Id}, SortOrder: 1, Enabled: true,
	})
	for _, tc := range []struct {
		interval string
		want     int
	}{
		{"0s", 60},
		{"5s", 10},
		{"-5s", 10},
		{"2m", 120},
	} {
		t.Run(tc.interval, func(t *testing.T) {
			svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}"))
			svc.SetObservatoryConfig(fmt.Sprintf(`{"interval":%q}`, tc.interval))
			out, _, err := svc.GetClash("s1", "req.example.com")
			if err != nil {
				t.Fatalf("GetClash: %v", err)
			}
			fast := clashGroupsByName(t, decodeClashYAML(t, out))["Balancer: fast"]
			if fast == nil {
				t.Fatalf("fast group missing")
			}
			if got := clashIntValue(t, fast["interval"]); got != tc.want {
				t.Fatalf("interval = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestClashRemoteRoutingCannotShadowBalancerGroups(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4781, 1, tcpTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "fast", Strategy: "leastPing", InboundIds: []int{tcp.Id}, SortOrder: 1, Enabled: true,
	})

	if _, _, err := normalizeClashRouting([]byte(`proxy-groups:
  - name: Extra
    type: select
    proxies: [Balancer: fast]
rules:
  - MATCH,Extra
`)); err == nil {
		t.Fatal("remote routing referencing a balancer group must be rejected at fetch validation")
	}
	if _, _, err := normalizeClashRouting([]byte(`proxy-groups:
  - name: Balancer: fast
    type: select
    proxies: [PROXY]
rules:
  - MATCH,PROXY
`)); err == nil {
		t.Fatal("remote routing using the reserved balancer group prefix must be rejected")
	}

	svc := NewSubClashService(true, `rules:
  - "MATCH,Balancer: fast"
`, false, NewSubService("{{INBOUND}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash with inline routing: %v", err)
	}
	doc := decodeClashYAML(t, out)
	groups := clashGroupsByName(t, doc)
	if groups["Balancer: fast"] == nil {
		t.Fatalf("groups after inline routing merge = %#v", groups)
	}
	rules, _ := asAnySlice(doc["rules"])
	if len(rules) != 1 || rules[0] != "MATCH,Balancer: fast" {
		t.Fatalf("rules = %#v", rules)
	}

	// An inline map that replaces proxy-groups wholesale still drops the
	// generated groups, but the result is validated before being served.
	replaced := NewSubClashService(true, `proxy-groups:
  - name: Extra
    type: select
    proxies: [PROXY, DIRECT]
rules:
  - DOMAIN,example.com,Extra
  - MATCH,PROXY
`, false, NewSubService("{{INBOUND}}"))
	out, _, err = replaced.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash with replacing inline routing: %v", err)
	}
	doc = decodeClashYAML(t, out)
	if err := validateClashRouteGraph(doc); err != nil {
		t.Fatalf("served profile has an invalid route graph: %v", err)
	}
	if groups := clashGroupsByName(t, doc); groups["Extra"] != nil {
		t.Fatalf("inline routing with a dangling PROXY reference must be ignored: %#v", groups)
	}
}

func TestClashInlineRoutingWithDanglingTargetIsIgnored(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4783, 1, tcpTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "fast", Strategy: "leastPing", InboundIds: []int{tcp.Id}, SortOrder: 1, Enabled: true,
	})
	// A balancer group exists only for subscribers with a member in it, and
	// expired/depleted subscribers get only the status node. Inline rules that
	// point at a group this profile lacks must not reach the client.
	svc := NewSubClashService(true, `rules:
  - "DOMAIN,example.com,Balancer: fast"
  - MATCH,missing-group
`, false, NewSubService("{{INBOUND}}"))
	profile, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	doc := decodeClashYAML(t, profile)
	rules, _ := asAnySlice(doc["rules"])
	if len(rules) != 1 || rules[0] != "MATCH,PROXY" {
		t.Fatalf("invalid inline routing must be ignored, rules = %#v", rules)
	}
	if err := validateClashRouteGraph(doc); err != nil {
		t.Fatalf("base profile must stay valid: %v", err)
	}

	// Valid rules keep working alongside the named balancer group.
	valid := NewSubClashService(true, `rules:
  - "DOMAIN,example.com,Balancer: fast"
  - "MATCH,Balancer: fast"
`, false, NewSubService("{{INBOUND}}"))
	profile, _, err = valid.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash valid inline: %v", err)
	}
	doc = decodeClashYAML(t, profile)
	rules, _ = asAnySlice(doc["rules"])
	if len(rules) != 2 || rules[0] != "DOMAIN,example.com,Balancer: fast" || rules[1] != "MATCH,Balancer: fast" {
		t.Fatalf("valid inline routing was dropped, rules = %#v", rules)
	}
	if err := validateClashRouteGraph(doc); err != nil {
		t.Fatalf("profile with valid inline routing must be valid: %v", err)
	}
}

func TestClashProxyGroupCycleIsRejected(t *testing.T) {
	config := map[string]any{
		"proxies": []map[string]any{{"name": "node", "type": "vless"}},
		"proxy-groups": []map[string]any{
			{"name": "PROXY", "type": "select", "proxies": []string{"Auto", "DIRECT"}},
			{"name": "Auto", "type": "url-test", "proxies": []string{"PROXY"}},
		},
		"rules": []string{"MATCH,PROXY"},
	}
	if err := validateClashRouteGraph(config); err == nil {
		t.Fatal("cycle between PROXY and Auto must be rejected")
	}
}
