package service

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestActiveSharedRoutingRulesKeepsOnlyWhatANodeRuns(t *testing.T) {
	rules, err := ActiveSharedRoutingRules([]byte(`[
		{"type":"field","comment":"ads","enabled":true,"domain":["geosite:category-ads-all"],"outboundTag":"blocked"},
		{"type":"field","enabled":false,"ip":["geoip:cn"],"outboundTag":"direct"},
		{"network":"udp","port":"443","balancerTag":"lb"}
	]`))
	if err != nil {
		t.Fatalf("ActiveSharedRoutingRules: %v", err)
	}
	got, _ := json.Marshal(rules)
	want := `[{"domain":["geosite:category-ads-all"],"outboundTag":"blocked","type":"field"},{"balancerTag":"lb","network":"udp","port":"443"}]`
	if string(got) != want {
		t.Fatalf("active rules = %s\nwant          %s", got, want)
	}
}

func TestActiveSharedRoutingRulesRefusesWhatCannotWorkOnANode(t *testing.T) {
	cases := []struct {
		name, raw, want string
	}{
		{"null", `null`, "shared routing rules must be a JSON array"},
		{"object", `{"rules":[]}`, "shared routing rules must be a JSON array"},
		{"non-object rule", `["direct"]`, "rule 1 must be an object"},
		{
			"inbound tag", `[{"inboundTag":["inbound-443"],"outboundTag":"blocked"}]`,
			"rule 1: inboundTag cannot be used, inbound tags differ on every node",
		},
		{
			"inbound tag on a disabled rule", `[{"enabled":false,"inboundTag":["x"],"outboundTag":"blocked"}]`,
			"rule 1: inboundTag cannot be used, inbound tags differ on every node",
		},
		{"no target", `[{"outboundTag":"direct","network":"tcp"},{"network":"udp"}]`, "rule 2 needs an outboundTag or a balancerTag"},
		{"enabled is not a boolean", `[{"enabled":"no","outboundTag":"direct"}]`, `rule 1: "enabled" must be true or false`},
		{"unknown type", `[{"type":"chinaip","outboundTag":"direct"}]`, `rule 1: "type" must be "field"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ActiveSharedRoutingRules([]byte(tc.raw))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestActiveSharedRoutingRulesBoundsOnePolicy(t *testing.T) {
	many := "[" + strings.Repeat(`{"outboundTag":"direct","network":"tcp"},`, maxSharedRoutingRules) + `{"outboundTag":"direct"}]`
	if _, err := ActiveSharedRoutingRules([]byte(many)); err == nil || err.Error() != "at most 200 shared routing rules are allowed" {
		t.Fatalf("rule count error = %v", err)
	}
	huge := `[{"outboundTag":"direct","domain":["` + strings.Repeat("a", maxSharedRoutingBytes) + `"]}]`
	if _, err := ActiveSharedRoutingRules([]byte(huge)); err == nil || err.Error() != "shared routing rules are larger than 256 KiB" {
		t.Fatalf("size error = %v", err)
	}
}

func TestSharedRoutingHashFollowsWhatTheNodeRuns(t *testing.T) {
	hash := func(raw string) string {
		t.Helper()
		rules, err := ActiveSharedRoutingRules([]byte(raw))
		if err != nil {
			t.Fatalf("ActiveSharedRoutingRules(%s): %v", raw, err)
		}
		return SharedRoutingHash(rules)
	}
	base := hash(`[{"type":"field","domain":["a.com"],"outboundTag":"blocked"}]`)
	if len(base) != 64 {
		t.Fatalf("hash = %q, want a SHA-256 in hex", base)
	}
	if same := hash(`[{"outboundTag":"blocked","comment":"renamed","domain":["a.com"],"type":"field"},{"enabled":false,"outboundTag":"direct"}]`); same != base {
		t.Fatalf("key order, a comment or a disabled rule changed the hash: %s vs %s", same, base)
	}
	if changed := hash(`[{"type":"field","domain":["b.com"],"outboundTag":"blocked"}]`); changed == base {
		t.Fatal("a different domain kept the hash")
	}
	if none := hash(`[{"enabled":false,"outboundTag":"direct"}]`); none != "" {
		t.Fatalf("hash with no active rule = %q, want empty", none)
	}
}

// The core reads rule keys without regard to case, so "InboundTag" is an inbound tag
// and "Enabled" is not a switch it knows: both have to be refused, not passed on.
func TestActiveSharedRoutingRulesRefusesKeysTheCoreReadsInAnyCase(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`[{"InboundTag":["in-443"],"outboundTag":"blocked"}]`, `rule 1: write "InboundTag" as "inboundTag"`},
		{`[{"inboundtag":["in-443"],"outboundTag":"blocked"}]`, `rule 1: write "inboundtag" as "inboundTag"`},
		{`[{"outboundTag":"blocked"},{"Enabled":false,"outboundTag":"blocked"}]`, `rule 2: write "Enabled" as "enabled"`},
		{`[{"outboundTag":"direct","OutboundTag":"warp"}]`, `rule 1: write "OutboundTag" as "outboundTag"`},
	} {
		_, err := ActiveSharedRoutingRules([]byte(tc.raw))
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s: error = %v, want %q", tc.raw, err, tc.want)
		}
	}
}
