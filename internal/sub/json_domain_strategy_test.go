package sub

import "testing"

func TestSubJsonDomainStrategy(t *testing.T) {
	seedSubDB(t)
	seedSubInbound(t, "s1", "tcpin", 4951, 1, dnsTestStream)

	const directRule = `[{"type":"field","ip":["geoip:private"],"outboundTag":"direct"}]`
	const profile = `{"DomainStrategy":"IPOnDemand","BlockSites":["geosite:category-ads-all"]}`

	for _, tc := range []struct {
		name, rules, profile, strategy, want string
	}{
		{"unset keeps the template value", directRule, "", "", "AsIs"},
		{"setting replaces the template value", directRule, "", "IPIfNonMatch", "IPIfNonMatch"},
		{"routing profile keeps its own strategy", "", profile, "IPIfNonMatch", "IPOnDemand"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			js := NewSubJsonService("", tc.rules, "", tc.profile, NewSubService(""))
			js.SetDomainStrategy(tc.strategy)

			routing, _ := onlySubJsonDoc(t, js, "s1")["routing"].(map[string]any)
			if routing["domainStrategy"] != tc.want {
				t.Fatalf("domainStrategy = %v, want %s", routing["domainStrategy"], tc.want)
			}
		})
	}
}
