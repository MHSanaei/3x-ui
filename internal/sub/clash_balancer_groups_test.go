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
	if got := strings.Join(clashGroupProxies(t, proxyGroup), ","); got != "fast,weighted,rr,rnd,tcpin,wsin,DIRECT" {
		t.Fatalf("PROXY members = %q, want balancer groups then proxies then DIRECT", got)
	}

	fast := groups["fast"]
	if fast == nil {
		t.Fatalf("fast group missing: %#v", groups)
	}
	if fast["type"] != "url-test" || fast["url"] != "http://own.example/204" || clashIntValue(t, fast["interval"]) != 120 {
		t.Fatalf("fast group = %#v", fast)
	}
	if got := strings.Join(clashGroupProxies(t, fast), ","); got != "tcpin,wsin" {
		t.Fatalf("fast members = %q", got)
	}

	weighted := groups["weighted"]
	if weighted == nil || weighted["type"] != "url-test" || weighted["url"] != "https://panel.example/204" || clashIntValue(t, weighted["interval"]) != 90 {
		t.Fatalf("weighted group = %#v", weighted)
	}
	if got := strings.Join(clashGroupProxies(t, weighted), ","); got != "tcpin" {
		t.Fatalf("weighted members = %q", got)
	}

	rr := groups["rr"]
	if rr == nil || rr["type"] != "load-balance" || rr["strategy"] != "round-robin" || rr["url"] != "https://panel.example/204" || clashIntValue(t, rr["interval"]) != 90 {
		t.Fatalf("rr group = %#v", rr)
	}
	if got := strings.Join(clashGroupProxies(t, rr), ","); got != "wsin" {
		t.Fatalf("rr members = %q", got)
	}

	rnd := groups["rnd"]
	if rnd == nil || rnd["type"] != "load-balance" || rnd["strategy"] != "round-robin" || rnd["url"] != "https://panel.example/204" || clashIntValue(t, rnd["interval"]) != 90 {
		t.Fatalf("rnd group = %#v", rnd)
	}
	if got := strings.Join(clashGroupProxies(t, rnd), ","); got != "tcpin" {
		t.Fatalf("rnd members = %q", got)
	}

	for _, omitted := range []string{"off", "empty"} {
		if _, exists := groups[omitted]; exists {
			t.Fatalf("group %q must not be emitted", omitted)
		}
	}
}

func TestClashBalancerGroupIncludesHiddenInboundMember(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "s1", "shown", 4711, 1, tcpTLSStream)
	hidden := seedSubInbound(t, "s1", "hidden", 4712, 2, wsTLSStream)
	hideInbound(t, hidden)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "only-hidden", Strategy: "random", InboundIds: []int{hidden.Id}, SortOrder: 1, Enabled: true,
	})

	svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	doc := decodeClashYAML(t, out)
	groups := clashGroupsByName(t, doc)

	group := groups["only-hidden"]
	if group == nil {
		t.Fatalf("hidden-only balancer group missing: %#v", groups)
	}
	if got := strings.Join(clashGroupProxies(t, group), ","); got != "hidden" {
		t.Fatalf("hidden-only group members = %q, want hidden", got)
	}
	if got := strings.Join(clashGroupProxies(t, groups["PROXY"]), ","); got != "only-hidden,shown,DIRECT" {
		t.Fatalf("PROXY members = %q, hidden proxy must not be listed directly", got)
	}
	rawProxies, _ := asAnySlice(doc["proxies"])
	foundHidden := false
	for _, raw := range rawProxies {
		if proxy, ok := raw.(map[string]any); ok && proxy["name"] == "hidden" {
			foundHidden = true
		}
	}
	if !foundHidden {
		t.Fatalf("hidden inbound proxy must stay in top-level proxies for group membership:\n%s", out)
	}
}

func TestClashHiddenBalancerMemberKeepsFirstLinkRemark(t *testing.T) {
	seedSubDB(t)
	hidden := seedSubInbound(t, "s1", "hidden", 4716, 1, tcpTLSStream)
	seedSubInbound(t, "s1", "shown", 4717, 2, wsTLSStream)
	hideInbound(t, hidden)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "auto", Strategy: "random", InboundIds: []int{hidden.Id}, SortOrder: 1, Enabled: true,
	})

	svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}-{{EMAIL}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	rawProxies, _ := asAnySlice(decodeClashYAML(t, out)["proxies"])
	names := map[string]bool{}
	for _, raw := range rawProxies {
		if proxy, ok := raw.(map[string]any); ok {
			name, _ := proxy["name"].(string)
			names[name] = true
		}
	}
	for _, want := range []string{"hidden-hidden@e", "shown-shown@e"} {
		if !names[want] {
			t.Fatalf("proxy %q missing; hidden member likely spent the first-link remark token: %v", want, names)
		}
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
	for _, name := range []string{"PROXY", "PROXY-2", "tcpin-2", "auto", "auto-2"} {
		if groups[name] == nil {
			t.Fatalf("group %q missing; groups = %#v", name, groups)
		}
	}
	if got := strings.Join(clashGroupProxies(t, groups["PROXY"]), ","); got != "PROXY-2,tcpin-2,auto,auto-2,tcpin,DIRECT" {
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
	if groups["mix"] == nil || strings.Join(clashGroupProxies(t, groups["mix"]), ",") != "vmleg" {
		t.Fatalf("legacy mix group = %#v, want only vmleg", groups["mix"])
	}
	if _, exists := groups["reality-only"]; exists {
		t.Fatalf("legacy group with no compatible members must be omitted: %#v", groups)
	}
	if got := strings.Join(clashGroupProxies(t, groups["PROXY"]), ","); got != "mix,vmleg,DIRECT" {
		t.Fatalf("legacy PROXY members = %q", got)
	}
}

func TestClashBalancerGroupsSurviveCustomRouting(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4741, 1, tcpTLSStream)
	seedSubBalancer(t, &model.SubBalancer{Remark: "fast", Strategy: "leastPing", InboundIds: []int{tcp.Id}, SortOrder: 1, Enabled: true})
	rules := `rules:
  - DOMAIN,example.com,fast
  - MATCH,fast
`
	svc := NewSubClashService(true, rules, false, NewSubService("{{INBOUND}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash with custom routing: %v", err)
	}
	doc := decodeClashYAML(t, out)
	groups := clashGroupsByName(t, doc)
	if groups["fast"] == nil {
		t.Fatalf("balancer group missing after custom routing: %#v", groups)
	}
	rawRules, _ := asAnySlice(doc["rules"])
	if len(rawRules) != 2 || rawRules[0] != "DOMAIN,example.com,fast" || rawRules[1] != "MATCH,fast" {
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

func TestClashHiddenBalancerMemberUnderHostsFirst(t *testing.T) {
	seedSubDB(t)
	setHostSortMode(t, "hosts-first")
	hidden := seedSubInbound(t, "s1", "hidden", 4761, 1, tcpTLSStream)
	seedSubInbound(t, "s1", "shown", 4762, 2, wsTLSStream)
	hideInbound(t, hidden)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "auto", Strategy: "random", InboundIds: []int{hidden.Id}, SortOrder: 1, Enabled: true,
	})

	svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}-{{EMAIL}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	doc := decodeClashYAML(t, out)
	groups := clashGroupsByName(t, doc)
	if got := strings.Join(clashGroupProxies(t, groups["auto"]), ","); got != "hidden-hidden@e" {
		t.Fatalf("auto members = %q, want hidden-hidden@e", got)
	}
	if got := strings.Join(clashGroupProxies(t, groups["PROXY"]), ","); got != "auto,shown-shown@e,DIRECT" {
		t.Fatalf("PROXY members = %q", got)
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
			fast := clashGroupsByName(t, decodeClashYAML(t, out))["fast"]
			if fast == nil {
				t.Fatalf("fast group missing")
			}
			if got := clashIntValue(t, fast["interval"]); got != tc.want {
				t.Fatalf("interval = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestClashBalancerGroupUsableFromRemoteRouting(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4781, 1, tcpTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "fast", Strategy: "leastPing", InboundIds: []int{tcp.Id}, SortOrder: 1, Enabled: true,
	})
	svc := NewSubClashService(false, "", false, NewSubService("{{INBOUND}}"))
	out, _, err := svc.GetClash("s1", "req.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	doc := decodeClashYAML(t, out)
	var remote map[string]any
	if err := yaml.Unmarshal([]byte(`proxy-groups:
  - name: Extra
    type: select
    proxies: [fast]
rules:
  - MATCH,fast
`), &remote); err != nil {
		t.Fatalf("decode remote routing: %v", err)
	}
	if err := mergeRemoteClashRules(doc, remote, false); err != nil {
		t.Fatalf("remote routing referencing balancer group rejected: %v", err)
	}
	groups := clashGroupsByName(t, doc)
	if groups["Extra"] == nil || groups["fast"] == nil {
		t.Fatalf("groups after remote merge = %#v", groups)
	}
}
