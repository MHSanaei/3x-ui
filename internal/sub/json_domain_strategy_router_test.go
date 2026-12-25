package sub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"

	dnstypes "github.com/xtls/xray-core/app/dns/types"
	"github.com/xtls/xray-core/app/router"
	routing_session "github.com/xtls/xray-core/app/router/session"
	xraycommon "github.com/xtls/xray-core/common"
	xraynet "github.com/xtls/xray-core/common/net"
	xraysession "github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/infra/conf"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const pinnedStrategyRules = `[
 {"type":"field","domain":["domain-direct.test"],"outboundTag":"direct"},
 {"type":"field","domain":["domain-block.test"],"outboundTag":"block"},
 {"type":"field","domain":["domain-proxy.test"],"outboundTag":"proxy"},
 {"type":"field","ip":["192.0.2.0/24"],"outboundTag":"direct"},
 {"type":"field","ip":["198.51.100.0/24"],"outboundTag":"block"},
 {"type":"field","ip":["203.0.113.0/24"],"outboundTag":"proxy"}
]`

type strategyDNS struct {
	replies map[string][]net.IP
	fail    map[string]bool
	lookups int
	seen    []string
}

func (d *strategyDNS) LookupIP(_ context.Context, domain string, _ dnstypes.IPOption) ([]net.IP, uint32, error) {
	d.lookups++
	d.seen = append(d.seen, domain)
	if d.fail[domain] {
		return nil, 0, errors.New("dns failure")
	}
	return d.replies[domain], 600, nil
}

type pinnedRoutingHarness struct {
	doc map[string]any
	r   *router.Router
	dns *strategyDNS
}

func newPinnedRoutingHarness(t *testing.T, doc map[string]any, dns *strategyDNS) *pinnedRoutingHarness {
	t.Helper()
	raw, err := json.Marshal(doc["routing"])
	if err != nil {
		t.Fatalf("marshal routing: %v", err)
	}
	var rc conf.RouterConfig
	if err := json.Unmarshal(raw, &rc); err != nil {
		t.Fatalf("decode routing: %v", err)
	}
	cfg, err := rc.Build()
	if err != nil {
		t.Fatalf("build pinned routing config: %v", err)
	}
	r := new(router.Router)
	if err := r.Init(context.Background(), cfg, dns, nil, nil); err != nil {
		t.Fatalf("init pinned router: %v", err)
	}
	return &pinnedRoutingHarness{doc: doc, r: r, dns: dns}
}

func (h *pinnedRoutingHarness) outbound(t *testing.T, target string, domain bool) (string, int) {
	t.Helper()
	h.dns.lookups = 0
	h.dns.seen = nil
	var dest xraynet.Destination
	if domain {
		dest = xraynet.TCPDestination(xraynet.DomainAddress(target), 80)
	} else {
		dest = xraynet.TCPDestination(xraynet.ParseAddress(target), 80)
	}
	ctx := xraysession.ContextWithOutbounds(context.Background(), []*xraysession.Outbound{{Target: dest}})
	route, err := h.r.PickRoute(routing_session.AsRoutingContext(ctx))
	if err != nil {
		if !errors.Is(err, xraycommon.ErrNoClue) {
			t.Fatalf("PickRoute(%s): %v", target, err)
		}
		outbounds, _ := h.doc["outbounds"].([]any)
		if len(outbounds) == 0 {
			t.Fatalf("doc has no outbounds to fall back to")
		}
		first, _ := outbounds[0].(map[string]any)
		tag, _ := first["tag"].(string)
		return tag, h.dns.lookups
	}
	return route.GetOutboundTag(), h.dns.lookups
}

func strategyTestDNS() *strategyDNS {
	ip := func(s string) []net.IP { return []net.IP{net.ParseIP(s)} }
	return &strategyDNS{
		replies: map[string][]net.IP{
			"domain-direct.test": ip("192.0.2.1"),
			"domain-block.test":  ip("198.51.100.1"),
			"domain-proxy.test":  ip("203.0.113.1"),
			"ip-direct.test":     ip("192.0.2.7"),
			"ip-block.test":      ip("198.51.100.7"),
			"ip-proxy.test":      ip("203.0.113.7"),
			"direct.example":     ip("192.0.2.11"),
			"block.example":      ip("198.51.100.11"),
			"proxy.example":      ip("203.0.113.11"),
		},
		fail: map[string]bool{"nxdomain.test": true},
	}
}

func TestSubJsonDomainStrategyPinnedRouter(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "s1", "tcpin", 4961, 1, dnsTestStream)

	cases := []struct {
		name                                string
		target                              string
		domain                              bool
		asIs, ifNonMatch, onDemand          string
		asIsDNS, ifNonMatchDNS, onDemandDNS int
	}{
		{"explicit domain direct", "domain-direct.test", true, "direct", "direct", "direct", 0, 0, 0},
		{"explicit domain block", "domain-block.test", true, "block", "block", "block", 0, 0, 0},
		{"explicit domain proxy", "domain-proxy.test", true, "proxy", "proxy", "proxy", 0, 0, 0},
		{"domain resolving to direct CIDR", "ip-direct.test", true, "proxy", "direct", "direct", 0, 1, 1},
		{"domain resolving to block CIDR", "ip-block.test", true, "proxy", "block", "block", 0, 1, 1},
		{"domain resolving to proxy CIDR", "ip-proxy.test", true, "proxy", "proxy", "proxy", 0, 1, 1},
		{"DNS failure falls back to proxy", "nxdomain.test", true, "proxy", "proxy", "proxy", 0, 1, 1},
		{"explicit direct CIDR", "192.0.2.5", false, "direct", "direct", "direct", 0, 0, 0},
		{"explicit block CIDR", "198.51.100.5", false, "block", "block", "block", 0, 0, 0},
		{"explicit proxy CIDR", "203.0.113.5", false, "proxy", "proxy", "proxy", 0, 0, 0},
	}

	for _, strategy := range []string{"AsIs", "IPIfNonMatch", "IPOnDemand"} {
		t.Run(strategy, func(t *testing.T) {
			doc := strategyDoc(t, pinnedStrategyRules, "", strategy)
			h := newPinnedRoutingHarness(t, doc, strategyTestDNS())
			for _, tc := range cases {
				want, wantDNS := tc.asIs, tc.asIsDNS
				switch strategy {
				case "IPIfNonMatch":
					want, wantDNS = tc.ifNonMatch, tc.ifNonMatchDNS
				case "IPOnDemand":
					want, wantDNS = tc.onDemand, tc.onDemandDNS
				}
				got, gotDNS := h.outbound(t, tc.target, tc.domain)
				if got != want || gotDNS != wantDNS {
					t.Errorf("%s: target=%s outbound=%s (want %s) dns=%d (want %d)", tc.name, tc.target, got, want, gotDNS, wantDNS)
				}
			}
		})
	}
}

func TestSubJsonDomainStrategyPinnedRouterEmptyAndCustomRules(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "s1", "tcpin", 4962, 1, dnsTestStream)

	t.Run("empty rules", func(t *testing.T) {
		for _, tc := range []struct {
			strategy   string
			wantRules  int
			wantLookup int
		}{
			{"AsIs", 1, 0},
			{"IPIfNonMatch", 0, 0},
			{"IPOnDemand", 1, 0},
		} {
			doc := strategyDoc(t, "", "", tc.strategy)
			if got := len(docRoutingRules(t, doc)); got != tc.wantRules {
				t.Fatalf("%s template rules = %d, want %d", tc.strategy, got, tc.wantRules)
			}
			h := newPinnedRoutingHarness(t, doc, strategyTestDNS())
			got, lookups := h.outbound(t, "ip-direct.test", true)
			if got != "proxy" || lookups != tc.wantLookup {
				t.Fatalf("%s unmatched domain = outbound %s, dns %d; want proxy, %d", tc.strategy, got, lookups, tc.wantLookup)
			}
			got, lookups = h.outbound(t, "192.0.2.5", false)
			if got != "proxy" || lookups != 0 {
				t.Fatalf("%s explicit IP = outbound %s, dns %d; want proxy, 0", tc.strategy, got, lookups)
			}
		}
	})

	t.Run("custom catch-all rule prevents DNS second pass", func(t *testing.T) {
		const directCatchAll = `[{"type":"field","network":"tcp,udp","outboundTag":"direct"}]`
		doc := strategyDoc(t, directCatchAll, "", "IPIfNonMatch")
		if got := ruleSignatures(t, doc); len(got) != 1 || got[0] != "network->direct" {
			t.Fatalf("rules = %v, want the explicit direct catch-all retained", got)
		}
		h := newPinnedRoutingHarness(t, doc, strategyTestDNS())
		got, lookups := h.outbound(t, "ip-direct.test", true)
		if got != "direct" || lookups != 0 {
			t.Fatalf("custom catch-all route = %s, dns %d; want direct, 0", got, lookups)
		}
	})
}

// A profile's strategy defaults to IPIfNonMatch, under which the router resolves a domain only
// when no rule matched: a catch-all rule kept its IP lists from ever applying to a domain.
func TestSubJsonRoutingProfileIPRulesReachDomains(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "s1", "tcpin", 4964, 1, dnsTestStream)

	const lists = `"DirectIp":["192.0.2.0/24"],"BlockIp":["198.51.100.0/24"],"DirectSites":["direct.example"]`
	for _, tc := range []struct {
		name, profile string
		byIP          bool
		lookups       int
	}{
		{"the default strategy", `{` + lists + `}`, true, 1},
		{"IPIfNonMatch named", `{"DomainStrategy":"IPIfNonMatch",` + lists + `}`, true, 1},
		{"IPIfNonMatch in the lower case the core also reads", `{"DomainStrategy":"ipifnonmatch",` + lists + `}`, true, 1},
		{"AsIs keeps domains away from the IP lists", `{"DomainStrategy":"AsIs",` + lists + `}`, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := onlySubJsonDoc(t, NewSubJsonService("", "", "", tc.profile, NewSubService("")), "s1")
			h := newPinnedRoutingHarness(t, doc, strategyTestDNS())
			direct, block := "proxy", "proxy"
			if tc.byIP {
				direct, block = "direct", "block"
			}
			for _, want := range []struct {
				target, outbound string
				domain           bool
				lookups          int
			}{
				{"ip-direct.test", direct, true, tc.lookups},
				{"ip-block.test", block, true, tc.lookups},
				{"ip-proxy.test", "proxy", true, tc.lookups},
				{"nxdomain.test", "proxy", true, tc.lookups},
				{"direct.example", "direct", true, 0},
				{"192.0.2.5", "direct", false, 0},
				{"203.0.113.5", "proxy", false, 0},
			} {
				got, lookups := h.outbound(t, want.target, want.domain)
				if got != want.outbound || lookups != want.lookups {
					t.Errorf("%s: outbound=%s (want %s), dns=%d (want %d)", want.target, got, want.outbound, lookups, want.lookups)
				}
			}
		})
	}
}

func TestSubJsonDomainStrategyPinnedRouterProfileAndStatus(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "s1", "tcpin", 4963, 1, dnsTestStream)

	profile := `{"DomainStrategy":"IPOnDemand","DirectIp":["192.0.2.0/24"],"BlockIp":["198.51.100.0/24"],"ProxyIp":["203.0.113.0/24"],"DirectSites":["direct.example"],"BlockSites":["block.example"],"ProxySites":["proxy.example"]}`
	js := NewSubJsonService("", pinnedStrategyRules, "", profile, NewSubService(""))
	js.SetDomainStrategy("IPIfNonMatch")
	doc := onlySubJsonDoc(t, js, "s1")
	routing, _ := doc["routing"].(map[string]any)
	if routing["domainStrategy"] != "IPOnDemand" {
		t.Fatalf("profile strategy = %v, want IPOnDemand", routing["domainStrategy"])
	}
	h := newPinnedRoutingHarness(t, doc, strategyTestDNS())
	for _, tc := range []struct {
		target string
		domain bool
		want   string
		dns    int
	}{
		{"direct.example", true, "direct", 1},
		{"block.example", true, "block", 0},
		{"proxy.example", true, "proxy", 1},
		{"ip-direct.test", true, "direct", 1},
		{"ip-block.test", true, "block", 1},
		{"ip-proxy.test", true, "proxy", 1},
		{"nxdomain.test", true, "proxy", 1},
	} {
		got, lookups := h.outbound(t, tc.target, tc.domain)
		if got != tc.want || lookups != tc.dns {
			t.Errorf("%s: outbound=%s (want %s), dns=%d (want %d)", tc.target, got, tc.want, lookups, tc.dns)
		}
	}

	// External-link documents inherit the selected standalone template.
	db := database.GetDB()
	rec := &model.ClientRecord{Email: "ext@x", SubID: "ext-strategy", UUID: "ext-strategy-uuid", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatal(err)
	}
	link := "vless://11111111-1111-1111-1111-111111111111@example.com:443?type=tcp&security=none#orig"
	if err := db.Create(&model.ClientExternalLink{ClientId: rec.Id, Kind: model.ExternalLinkKindLink, Value: link, Remark: "ext", SortIndex: 1}).Error; err != nil {
		t.Fatal(err)
	}
	extJS := NewSubJsonService("", pinnedStrategyRules, "", "", NewSubService(""))
	extJS.SetDomainStrategy("IPIfNonMatch")
	extDoc := onlySubJsonDoc(t, extJS, "ext-strategy")
	extRouting, _ := extDoc["routing"].(map[string]any)
	if extRouting["domainStrategy"] != "IPIfNonMatch" || hasTerminalProxyRule(t, extDoc) {
		t.Fatalf("external-link routing = %v rules=%v, want IPIfNonMatch without built-in catch-all", extRouting["domainStrategy"], ruleSignatures(t, extDoc))
	}
	extH := newPinnedRoutingHarness(t, extDoc, strategyTestDNS())
	if got, lookups := extH.outbound(t, "ip-direct.test", true); got != "direct" || lookups != 1 {
		t.Fatalf("external-link DNS route = %s, dns %d; want direct, 1", got, lookups)
	}
	if got, lookups := extH.outbound(t, "nxdomain.test", true); got != "proxy" || lookups != 1 {
		t.Fatalf("external-link DNS failure fallback = %s, dns %d; want proxy, 1", got, lookups)
	}

	// Active status nodes keep the base template's AsIs routing; blocked nodes drop routing.
	active := js.genStatusNodeConfig(statusNode{remark: "info"})
	var activeDoc map[string]any
	if err := json.Unmarshal(active, &activeDoc); err != nil {
		t.Fatal(err)
	}
	activeH := newPinnedRoutingHarness(t, activeDoc, strategyTestDNS())
	if got, lookups := activeH.outbound(t, "ip-direct.test", true); got != "proxy" || lookups != 0 {
		t.Fatalf("active status node route = %s, dns %d; want proxy, 0", got, lookups)
	}
	var blocked map[string]any
	if err := json.Unmarshal(js.genStatusNodeConfig(statusNode{remark: "blocked", blocked: true}), &blocked); err != nil {
		t.Fatal(err)
	}
	if _, ok := blocked["routing"]; ok {
		t.Fatal("blocked status node must not carry routing")
	}
}
