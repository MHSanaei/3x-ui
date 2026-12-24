package sub

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const strategyDirectRule = `[{"type":"field","ip":["geoip:private"],"outboundTag":"direct"}]`

func strategyDoc(t *testing.T, rules, profile, strategy string) map[string]any {
	t.Helper()
	js := NewSubJsonService("", rules, "", profile, NewSubService(""))
	js.SetDomainStrategy(strategy)
	return onlySubJsonDoc(t, js, "s1")
}

func docRoutingRules(t *testing.T, doc map[string]any) []any {
	t.Helper()
	routing, _ := doc["routing"].(map[string]any)
	rules, _ := routing["rules"].([]any)
	return rules
}

func hasTerminalProxyRule(t *testing.T, doc map[string]any) bool {
	t.Helper()
	for _, sig := range ruleSignatures(t, doc) {
		if sig == "network->proxy" {
			return true
		}
	}
	return false
}

func TestSubJsonDomainStrategy(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "s1", "tcpin", 4951, 1, dnsTestStream)

	const customCatchAll = `[{"type":"field","ip":["geoip:private"],"outboundTag":"direct"},{"type":"field","network":"tcp,udp","outboundTag":"block"}]`
	const profile = `{"DomainStrategy":"IPOnDemand","BlockSites":["geosite:category-ads-all"]}`

	for _, tc := range []struct {
		name, rules, profile, strategy, wantStrategy string
		wantRules                                    []string
	}{
		{
			"unset keeps template AsIs and rules",
			strategyDirectRule, "", "", "AsIs",
			[]string{"ip->direct", "network->proxy"},
		},
		{
			"explicit AsIs keeps template rules",
			strategyDirectRule, "", "AsIs", "AsIs",
			[]string{"ip->direct", "network->proxy"},
		},
		{
			"IPOnDemand keeps template catch-all",
			strategyDirectRule, "", "IPOnDemand", "IPOnDemand",
			[]string{"ip->direct", "network->proxy"},
		},
		{
			"IPIfNonMatch removes built-in terminal catch-all",
			customCatchAll, "", "IPIfNonMatch", "IPIfNonMatch",
			[]string{"ip->direct", "network->block"},
		},
		{
			"unsupported value is ignored",
			strategyDirectRule, "", "UseIP", "AsIs",
			[]string{"ip->direct", "network->proxy"},
		},
		{
			"routing profile keeps its own strategy and rules",
			"", profile, "IPIfNonMatch", "IPOnDemand",
			[]string{"domain->block", "network->proxy"},
		},
		{
			"a blank profile is no profile, so the simple rules and the strategy apply",
			strategyDirectRule, " \n\t", "IPOnDemand", "IPOnDemand",
			[]string{"ip->direct", "network->proxy"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := strategyDoc(t, tc.rules, tc.profile, tc.strategy)
			routing, _ := doc["routing"].(map[string]any)
			if routing["domainStrategy"] != tc.wantStrategy {
				t.Fatalf("domainStrategy = %v, want %s", routing["domainStrategy"], tc.wantStrategy)
			}
			got := ruleSignatures(t, doc)
			if strings.Join(got, ",") != strings.Join(tc.wantRules, ",") {
				t.Fatalf("rules = %v, want %v", got, tc.wantRules)
			}
		})
	}

	t.Run("custom rule identical to built-in survives IPIfNonMatch", func(t *testing.T) {
		const sameAsBuiltin = `[{"type":"field","network":"tcp,udp","outboundTag":"proxy"}]`
		doc := strategyDoc(t, sameAsBuiltin, "", "IPIfNonMatch")
		got := ruleSignatures(t, doc)
		if strings.Join(got, ",") != "network->proxy" {
			t.Fatalf("rules = %v, want the user catch-all retained once", got)
		}
	})

	t.Run("legacy rules still work without strategy", func(t *testing.T) {
		doc := strategyDoc(t, strategyDirectRule, "", "")
		if !hasTerminalProxyRule(t, doc) {
			t.Fatal("template terminal proxy rule missing without strategy")
		}
		for _, sig := range ruleSignatures(t, doc) {
			if sig == "ip->direct" {
				return
			}
		}
		t.Fatal("legacy direct rule missing")
	})
}

func TestSubJsonDomainStrategyRemoteProfilePrecedence(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "s1", "tcpin", 4952, 1, dnsTestStream)

	oldResolver := routingSourceResolver
	t.Cleanup(func() { routingSourceResolver = oldResolver })
	const source = "https://example.com/domain-strategy.json"
	var fail atomic.Bool
	current := map[string]any{}
	for k, v := range fullRoutingPayload() {
		current[k] = v
	}
	current["DomainStrategy"] = "IPOnDemand"
	payload := mustMarshal(t, current)
	routingSourceResolver = newRemoteRoutingResolver(remoteRoutingTestClient(func(*http.Request) (*http.Response, error) {
		if fail.Load() {
			return nil, errRemoteRoutingUnavailable
		}
		return remoteRoutingResponse(200, payload), nil
	}), false)

	js := NewSubJsonService("", "", "", source, NewSubService(""))
	js.SetDomainStrategy("IPIfNonMatch")

	// Cold remote profile: the selector must not replace the default template.
	cold := onlySubJsonDoc(t, js, "s1")
	coldRouting, _ := cold["routing"].(map[string]any)
	if coldRouting["domainStrategy"] != "AsIs" || !hasTerminalProxyRule(t, cold) {
		t.Fatalf("cold profile routing = %v rules=%v, want default AsIs with catch-all", coldRouting["domainStrategy"], ruleSignatures(t, cold))
	}

	// Warm profile: the profile owns its strategy and rules; the setting stays inert.
	primeRemoteRouting(t, routingSourceResolver, remoteRoutingJson, source)
	warm := onlySubJsonDoc(t, js, "s1")
	warmRouting, _ := warm["routing"].(map[string]any)
	if warmRouting["domainStrategy"] != "IPOnDemand" {
		t.Fatalf("warm profile strategy = %v, want profile IPOnDemand", warmRouting["domainStrategy"])
	}
	if !hasTerminalProxyRule(t, warm) {
		t.Fatal("warm profile lost its terminal proxy rule")
	}

	// Last-good profile: a failed refresh keeps the validated profile precedence.
	waitRemoteRoutingIdle(t, routingSourceResolver)
	fail.Store(true)
	key := remoteRoutingKey{kind: remoteRoutingJson, source: source}
	routingSourceResolver.mu.Lock()
	entry := routingSourceResolver.entries[key]
	entry.FetchedAt = time.Now().Add(-remoteRoutingCacheTTL - time.Minute).Unix()
	routingSourceResolver.entries[key] = entry
	routingSourceResolver.mu.Unlock()
	_ = routingSourceResolver.refreshSource(remoteRoutingJson, source)
	lastGood := onlySubJsonDoc(t, js, "s1")
	lastRouting, _ := lastGood["routing"].(map[string]any)
	if lastRouting["domainStrategy"] != "IPOnDemand" {
		t.Fatalf("last-good profile strategy = %v, want profile IPOnDemand", lastRouting["domainStrategy"])
	}
	waitRemoteRoutingIdle(t, routingSourceResolver)
}

func TestSubJsonDomainStrategyBalancerScope(t *testing.T) {
	seedSubDB(t)
	tcp := seedSubInbound(t, "s1", "tcpin", 4953, 1, `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"base.sni"}}`)
	ws := seedSubInbound(t, "s1", "wsin", 4954, 2, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "auto", Strategy: "leastLoad", InboundIds: []int{tcp.Id, ws.Id}, SortOrder: 1, Enabled: true,
	})

	rules := `[{"type":"field","domain":["geosite:example"],"outboundTag":"proxy"}]`
	js := NewSubJsonService("", rules, "", "", NewSubService(""))
	js.SetDomainStrategy("IPIfNonMatch")
	out, _, err := js.GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	docs := parseSubJsonDocs(t, out)
	if len(docs) != 3 {
		t.Fatalf("docs = %d, want 3", len(docs))
	}

	balancerDoc := findDocByRemarks(docs, "auto")
	if balancerDoc == nil {
		t.Fatal("balancer document missing")
	}
	balRouting, _ := balancerDoc["routing"].(map[string]any)
	if balRouting["domainStrategy"] != "AsIs" {
		t.Fatalf("balancer domainStrategy = %v, want AsIs", balRouting["domainStrategy"])
	}
	if got := ruleSignatures(t, balancerDoc); strings.Join(got, ",") != "domain->balancer:balancer,network->balancer:balancer" {
		t.Fatalf("balancer rules = %v, want mapped rule plus terminal balancer rule", got)
	}
	balancers, _ := balRouting["balancers"].([]any)
	if len(balancers) != 1 {
		t.Fatalf("balancers = %d, want 1", len(balancers))
	}
	balancer, _ := balancers[0].(map[string]any)
	if balancer["tag"] != subBalancerTag || balancer["fallbackTag"] != "bal-1-vless" {
		t.Fatalf("balancer = %v, fallback must remain first member", balancer)
	}
	if selector, _ := balancer["selector"].([]any); strings.Join(stringify(selector), ",") != "bal-1-" {
		t.Fatalf("balancer selector = %v", selector)
	}
	if observatory, ok := balancerDoc["burstObservatory"].(map[string]any); !ok || observatory["subjectSelector"] == nil {
		t.Fatalf("balancer observatory missing: %v", balancerDoc["burstObservatory"])
	}

	manual := findDocByRemarks(docs, "tcpin-tcpin@e")
	if manual == nil {
		t.Fatal("manual inbound document missing")
	}
	manualRouting, _ := manual["routing"].(map[string]any)
	if manualRouting["domainStrategy"] != "IPIfNonMatch" {
		t.Fatalf("manual domainStrategy = %v, want IPIfNonMatch", manualRouting["domainStrategy"])
	}
	if got := ruleSignatures(t, manual); strings.Join(got, ",") != "domain->proxy" {
		t.Fatalf("manual rules = %v, want only the custom rule (built-in catch-all removed)", got)
	}
	if tags := docOutboundTags(manual); tags[0] != "proxy" {
		t.Fatalf("manual first outbound = %q, want proxy default", tags[0])
	}

	// A second request must not let balancer rewriting leak into shared state.
	out2, _, err := js.GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatal(err)
	}
	balancer2 := findDocByRemarks(parseSubJsonDocs(t, out2), "auto")
	balRouting2, _ := balancer2["routing"].(map[string]any)
	if balRouting2["domainStrategy"] != "AsIs" {
		t.Fatalf("second balancer request strategy = %v, want AsIs", balRouting2["domainStrategy"])
	}
}

func TestSubJsonDomainStrategyStatusNodeSafety(t *testing.T) {
	seedSubDB(t)
	js := NewSubJsonService("", strategyDirectRule, "", "", NewSubService(""))
	js.SetDomainStrategy("IPIfNonMatch")

	var active map[string]any
	if err := json.Unmarshal(js.genStatusNodeConfig(statusNode{remark: "info"}), &active); err != nil {
		t.Fatal(err)
	}
	if tags := docOutboundTags(active); len(tags) == 0 || tags[0] != "proxy" {
		t.Fatalf("active status outbounds = %v, want status proxy first", tags)
	}
	routing, _ := active["routing"].(map[string]any)
	if routing["domainStrategy"] != "AsIs" || !hasTerminalProxyRule(t, active) {
		t.Fatalf("active status routing = %v rules=%v, want unchanged AsIs template", routing["domainStrategy"], ruleSignatures(t, active))
	}

	var blocked map[string]any
	if err := json.Unmarshal(js.genStatusNodeConfig(statusNode{remark: "blocked", blocked: true}), &blocked); err != nil {
		t.Fatal(err)
	}
	if _, ok := blocked["routing"]; ok {
		t.Fatal("blocked status node must not carry routing")
	}
	if _, ok := blocked["observatory"]; ok {
		t.Fatal("blocked status node must not carry observatory")
	}
	if tags := docOutboundTags(blocked); len(tags) != 1 || tags[0] != "proxy" {
		t.Fatalf("blocked status outbounds = %v, want only blackhole proxy", tags)
	}
	if outs, _ := blocked["outbounds"].([]any); len(outs) != 1 || outs[0].(map[string]any)["protocol"] != "blackhole" {
		t.Fatalf("blocked status outbounds = %v, want only blackhole", blocked["outbounds"])
	}
}
