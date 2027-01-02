package rift

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestDeriveSealedAEADKey_DomainSeparatedSalt(t *testing.T) {
	shared := bytes.Repeat([]byte{0x42}, 32)
	k1, err := deriveSealedAEADKey(shared, []byte("abc"), "def")
	if err != nil {
		t.Fatalf("deriveSealedAEADKey(k1): %v", err)
	}
	k2, err := deriveSealedAEADKey(shared, []byte("ab"), "cdef")
	if err != nil {
		t.Fatalf("deriveSealedAEADKey(k2): %v", err)
	}
	if bytes.Equal(k1, k2) {
		t.Fatal("HKDF salt boundary collision: distinct (nonce, ts) pairs produced identical key")
	}
}

func TestImportHappSlashBase64AndDNSAndClashMatchWarnings(t *testing.T) {
	// Happ JSON with RemoteDNSDomain/DomesticDNSIP + non-ASCII name producing '/' in std base64.
	happJSON := `{"Name":"Тест???","DirectSites":["geosite:ru"],"RemoteDNSDomain":"https://dns.quad9.net/dns-query","DomesticDNSIP":"77.88.8.8","GlobalProxy":"true"}`
	stdB64 := base64.StdEncoding.EncodeToString([]byte(happJSON))
	if !strings.Contains(stdB64, "/") {
		// Pad with a comment value guaranteed to produce '/' in standard base64 (0xFC..0xFF -> '/').
		happJSON = `{"Name":"Тест???\u00ff\u00ff","DirectSites":["geosite:ru"],"RemoteDNSDomain":"https://dns.quad9.net/dns-query","DomesticDNSIP":"77.88.8.8","GlobalProxy":"true"}`
		stdB64 = base64.StdEncoding.EncodeToString([]byte(happJSON))
	}
	resHapp, err := ImportRoutingSource(context.Background(), "happ://routing/onadd/"+stdB64)
	if err != nil {
		t.Fatalf("ImportRoutingSource happ deeplink: %v", err)
	}
	if resHapp.DNS == nil || resHapp.DNS.Remote != "https://dns.quad9.net/dns-query" || resHapp.DNS.Direct != "77.88.8.8" {
		t.Fatalf("expected Happ DNS preserved, got %+v", resHapp.DNS)
	}
	if len(resHapp.Warnings) == 0 || !strings.Contains(resHapp.Warnings[0], "GlobalProxy") {
		t.Fatalf("expected GlobalProxy warning, got %v", resHapp.Warnings)
	}

	// Clash YAML with 2-field MATCH rule and unsupported RULE-SET rule.
	clashYAML := "proxy-groups:\n  - name: Base\n    type: select\n    proxies: [NL-1]\nrules:\n  - GEOSITE,ru,DIRECT\n  - RULE-SET,ads,REJECT\n  - MATCH,Base\n"
	resClash, err := ImportRoutingSource(context.Background(), clashYAML)
	if err != nil {
		t.Fatalf("ImportRoutingSource clash: %v", err)
	}
	if resClash.Routing == nil || resClash.Routing.Grouped == nil || len(resClash.Routing.Grouped.Rules) != 3 {
		t.Fatalf("expected 3 rules (GEOSITE + MATCH IPv4/IPv6), got %+v", resClash.Routing)
	}
	if resClash.Routing.Grouped.Rules[1].Match != "ip_cidr:0.0.0.0/0" || resClash.Routing.Grouped.Rules[1].Target != "base" ||
		resClash.Routing.Grouped.Rules[2].Match != "ip_cidr:::/0" || resClash.Routing.Grouped.Rules[2].Target != "base" {
		t.Fatalf("unexpected MATCH rule mapping: %+v", resClash.Routing.Grouped.Rules[1:])
	}
	if len(resClash.Warnings) == 0 || !strings.Contains(resClash.Warnings[0], "RULE-SET (1)") {
		t.Fatalf("expected skipped RULE-SET warning, got %v", resClash.Warnings)
	}
}

func TestValidateRemoteConfigExactRiftContract(t *testing.T) {
	validJSON := `{
		"version": 1,
		"default_mode": "rule",
		"routing": {
			"preferred_mode": "grouped",
			"standard": {
				"route_order": "block-proxy-direct",
				"direct": ["geosite:private", "geosite:ru"],
				"proxy": ["geosite:openai", "geosite:youtube"],
				"direct_ips": ["geoip:private", "geoip:ru"]
			},
			"grouped": {
				"groups": [
					{"id": "main", "name": "Base", "type": "select", "filter": ".*", "default": "auto"},
					{"id": "ai", "name": "AI", "type": "url-test", "filter": "US|NL", "interval_sec": 300}
				],
				"rules": [
					{"match": "geosite:openai", "target": "ai"},
					{"match": "geosite:ru", "target": "DIRECT"}
				]
			}
		},
		"theme": {
			"bgGradient": {"from": "#0F172A", "to": "#1E1B4B", "angle": 135},
			"borderColor": "#38BDF855",
			"titleColor": "#F8FAFC",
			"subtitleColor": "#94A3B8",
			"accentColor": "#38BDF8",
			"cardBgColor": "#1E293B",
			"cardBorderColor": "#334155",
			"cardActiveBorderColor": "#38BDF8",
			"cardTitleColor": "#F8FAFC",
			"badgeRadius": "pill",
			"progressFromColor": "#38BDF8",
			"progressToColor": "#818CF8",
			"bannerBgColor": "#172554CC",
			"bannerTextColor": "#E0F2FE"
		},
		"buttons": [
			{"id": "support", "label": "Support", "url": "https://support.example.invalid", "icon": "life-buoy", "style": "accent", "placement": "header"}
		]
	}`
	if _, err := ValidateRemoteConfigJSON(validJSON, MaxRemoteConfigBytes); err != nil {
		t.Fatalf("expected valid Rift config, got: %v", err)
	}

	// Negative validation assertions verify exact offending field and reason.
	negCases := []struct {
		name    string
		jsonStr string
		wantErr string
	}{
		{"invalid hex color", `{"version":1,"theme":{"accentColor":"red"}}`, "theme.accentColor"},
		{"invalid badgeRadius", `{"version":1,"theme":{"badgeRadius":"rounded"}}`, "badgeRadius"},
		{"invalid RE2 regex", `{"version":1,"routing":{"grouped":{"groups":[{"id":"g1","name":"G1","type":"select","filter":"[unclosed"}]}}}`, "invalid RE2 regex"},
		{"loopback button URL", `{"version":1,"buttons":[{"id":"b1","label":"Local","url":"https://127.0.0.1/admin"}]}`, "loopback"},
		{"reserved group id", `{"version":1,"routing":{"grouped":{"groups":[{"id":"proxy","name":"P","type":"select"}]}}}`, "reserved action name"},
		{"dangling rule target", `{"version":1,"routing":{"grouped":{"groups":[{"id":"ai","name":"AI","type":"select"}],"rules":[{"match":"domain:a.example","target":"missing_grp"}]}}}`, "does not match any group"},
		{"invalid dns rule server scheme", `{"version":1,"dns":{"rules":[{"id":"r1","enabled":true,"domains":["geosite:ru"],"server":"udp://1.1.1.1"}]}}`, "dns.rules[0].server"},
		{"invalid dns rule server spaces", `{"version":1,"dns":{"rules":[{"id":"r1","enabled":true,"domains":["geosite:ru"],"server":"8.8.8.8 bad"}]}}`, "dns.rules[0].server"},
		{"cgnat button URL", `{"version":1,"buttons":[{"id":"b1","label":"CGNAT","url":"https://100.64.0.1/panel"}]}`, "blocked IP"},
		{"nat64 loopback button URL", `{"version":1,"buttons":[{"id":"b1","label":"NAT64","url":"https://[64:ff9b::127.0.0.1]/panel"}]}`, "blocked IP"},
		{"localhost trailing dot", `{"version":1,"buttons":[{"id":"b1","label":"Dot","url":"https://localhost./panel"}]}`, "public hostname"},
		{"subdomain of localhost", `{"version":1,"buttons":[{"id":"b1","label":"Sub","url":"https://app.localhost/panel"}]}`, "public hostname"},
		{"embedded credentials URL", `{"version":1,"buttons":[{"id":"b1","label":"Creds","url":"https://user:pass@sub.example.invalid/panel"}]}`, "credentials"},
		{"ipv6 zone id URL", `{"version":1,"buttons":[{"id":"b1","label":"Zone","url":"https://[fe80::1%25eth0]/panel"}]}`, "public hostname"},
		{"benchmark 198.18 IP URL", `{"version":1,"buttons":[{"id":"b1","label":"Bench","url":"https://198.18.0.1/panel"}]}`, "blocked IP"},
		{"zero network 0.1.2.3 URL", `{"version":1,"buttons":[{"id":"b1","label":"Zero","url":"https://0.1.2.3/panel"}]}`, "blocked IP"},
		{"multicast 224.0.0.1 URL", `{"version":1,"buttons":[{"id":"b1","label":"Mcast","url":"https://224.0.0.1/panel"}]}`, "blocked IP"},
		{"broadcast 255.255.255.255 URL", `{"version":1,"buttons":[{"id":"b1","label":"Bcast","url":"https://255.255.255.255/panel"}]}`, "blocked IP"},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateRemoteConfigJSON(tc.jsonStr, MaxRemoteConfigBytes)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestRSK1RejectsHTTPAndImporterEdgeCases(t *testing.T) {
	// H3: EncodeRSK1 must reject http:// endpoints just like Rift client Decode.
	if _, err := EncodeRSK1(RSKPayload{Endpoints: []string{"http://sub.example.invalid/sub/abc"}}); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("expected https:// rejection in EncodeRSK1, got err=%v", err)
	}

	// H5 + M4: Clash group named PROXY must not shadow built-in PROXY; secondary slug collisions must resolve cleanly.
	clashReserved := `
proxy-groups:
  - name: "PROXY"
    type: select
    proxies: ["NL-1"]
  - name: "A"
    type: select
    proxies: ["NL-1"]
  - name: "A_2"
    type: select
    proxies: ["NL-1"]
  - name: "A!"
    type: select
    proxies: ["NL-1"]
rules:
  - DOMAIN,api.example.invalid,PROXY
  - MATCH,DIRECT
dns:
  nameserver-policy:
    "+.ru":
      - "77.88.8.8"
`
	res, err := ImportRoutingSource(context.Background(), clashReserved)
	if err != nil {
		t.Fatalf("ImportRoutingSource clashReserved: %v", err)
	}
	if res.Routing == nil || res.Routing.Grouped == nil || len(res.Routing.Grouped.Groups) != 4 {
		t.Fatalf("expected 4 groups, got %+v", res.Routing)
	}
	if res.Routing.Grouped.Groups[0].ID != "grp_proxy" {
		t.Fatalf("PROXY group id = %q, want grp_proxy", res.Routing.Grouped.Groups[0].ID)
	}
	if res.Routing.Grouped.Rules[0].Target != "grp_proxy" {
		t.Fatalf("rule targeting PROXY group got %q, want grp_proxy", res.Routing.Grouped.Rules[0].Target)
	}
	// MATCH emits both IPv4 and IPv6 catch-alls.
	if len(res.Routing.Grouped.Rules) != 3 || res.Routing.Grouped.Rules[1].Match != "ip_cidr:0.0.0.0/0" || res.Routing.Grouped.Rules[2].Match != "ip_cidr:::/0" {
		t.Fatalf("unexpected MATCH expansion: %+v", res.Routing.Grouped.Rules)
	}
	// M9: nameserver-policy without default nameservers still creates DNS.Rules.
	if res.DNS == nil || len(res.DNS.Rules) != 1 || res.DNS.Rules[0].Server != "77.88.8.8" || res.DNS.Rules[0].Domains[0] != "domain:ru" {
		t.Fatalf("unexpected nameserver-policy DNS conversion: %+v", res.DNS)
	}

	// M7: Happ JSON with boolean GlobalProxy and snake_case block_sites.
	happBool := `{"DirectSites":["geosite:ru"],"block_sites":["geosite:category-ads-all"],"GlobalProxy":true}`
	resHapp, err := ImportRoutingSource(context.Background(), happBool)
	if err != nil {
		t.Fatalf("ImportRoutingSource happBool: %v", err)
	}
	if len(resHapp.Routing.Standard.Direct) != 1 || len(resHapp.Routing.Standard.Block) != 1 {
		t.Fatalf("snake_case block_sites dropped: %+v", resHapp.Routing.Standard)
	}
	if len(resHapp.Warnings) == 0 {
		t.Fatalf("expected GlobalProxy=true warning")
	}

	// M12: RemoteConfig preserves top-level proxyGroups round-trip.
	compact, rc, err := BuildEffectiveRemoteConfig(HeaderSettings{
		ConfigJSON: `{"version":2,"proxyGroups":[{"name":"Custom","type":"select","proxies":["NL-1"]}]}`,
	})
	if err != nil || rc == nil || len(rc.ProxyGroups) != 1 || !strings.Contains(string(compact), `"proxyGroups"`) {
		t.Fatalf("proxyGroups lost in BuildEffectiveRemoteConfig: err=%v compact=%s", err, string(compact))
	}
}

func TestImporterValidationWarningsAndHeaderErrors(t *testing.T) {
	// Invalid Rift JSON surfaces Rift validation error rather than Happ fallback error.
	if _, err := ImportRoutingSource(context.Background(), `{"version":1,"theme":{"accentColor":"not-hex"}}`); err == nil || !strings.Contains(err.Error(), "theme.accentColor") {
		t.Fatalf("expected Rift validation error, got %v", err)
	}

	// Happ JSON rejects unsupported DNS schemes and invalid flex field types.
	if _, err := ImportRoutingSource(context.Background(), `{"DirectSites":["geosite:ru"],"RemoteDns":"udp://1.1.1.1"}`); err == nil || !strings.Contains(err.Error(), "unsupported DNS scheme") {
		t.Fatalf("expected Happ DNS validation error, got %v", err)
	}
	if _, err := ImportRoutingSource(context.Background(), `{"DirectSites":12345}`); err == nil || !strings.Contains(err.Error(), "expected string array") {
		t.Fatalf("expected flexStringList type error, got %v", err)
	}
	if _, err := ImportRoutingSource(context.Background(), `{"DirectSites":["geosite:ru"],"GlobalProxy":{}}`); err == nil || !strings.Contains(err.Error(), "expected boolean") {
		t.Fatalf("expected flexBool type error, got %v", err)
	}

	// Clash YAML warns on truncated groups, malformed rules, unsupported enhanced-mode, and invalid DNS servers.
	var sb strings.Builder
	sb.WriteString("proxy-groups:\n")
	for i := 0; i < MaxGroups+2; i++ {
		fmt.Fprintf(&sb, "  - name: G%d\n    type: select\n    proxies: [DIRECT]\n", i)
	}
	sb.WriteString("rules:\n  - BADLINE\n  - DOMAIN,ok.example,DIRECT\ndns:\n  enhanced-mode: redir-host\n  nameserver:\n    - udp://1.1.1.1\n  nameserver-policy:\n    \"+.ru\": \"dhcp://en0\"\n")
	res, err := ImportRoutingSource(context.Background(), sb.String())
	if err != nil {
		t.Fatalf("ImportRoutingSource Clash warnings: %v", err)
	}
	joinedWarnings := strings.Join(res.Warnings, " | ")
	for _, want := range []string{"Proxy groups truncated", "MALFORMED", "redir-host", "Skipped unsupported remote DNS", "nameserver-policy"} {
		if !strings.Contains(joinedWarnings, want) {
			t.Fatalf("expected warning containing %q, got: %s", want, joinedWarnings)
		}
	}

	// YAML alias bomb guard rejects nested exponential anchors and > maxYAMLAliasRefs flat aliases,
	// while accepting comments/strings containing '&' or '*' with zero false positives.
	nestedBomb := "a: &a [x, x]\nb: &b [*a, *a]\nrules:\n  - DOMAIN,a.example,DIRECT\n"
	if _, err := ImportRoutingSource(context.Background(), nestedBomb); err == nil || !strings.Contains(err.Error(), "nested anchor/alias") {
		t.Fatalf("expected nested YAML alias bomb rejection, got %v", err)
	}
	var bomb strings.Builder
	bomb.WriteString("proxy-groups:\n  - name: Base\n    type: select\n    proxies: [&a DIRECT")
	for i := 0; i <= maxYAMLAliasRefs; i++ {
		bomb.WriteString(", *a")
	}
	bomb.WriteString("]\n")
	if _, err := ImportRoutingSource(context.Background(), bomb.String()); err == nil || !strings.Contains(err.Error(), "anchor/alias") {
		t.Fatalf("expected alias bomb rejection, got %v", err)
	}
	var benign strings.Builder
	for i := 0; i < maxYAMLAliasRefs+10; i++ {
		fmt.Fprintf(&benign, "# comment &param%d *glob%d\n", i, i)
	}
	benign.WriteString("rules:\n  - DOMAIN,ok.example,DIRECT\n")
	if _, err := ImportRoutingSource(context.Background(), benign.String()); err != nil {
		t.Fatalf("benign YAML with &/* in comments falsely rejected: %v", err)
	}

	// Deeply nested Clash YAML flow sequence bomb (including apostrophe quote-desync bypass) is rejected before parser recursion.
	deepFlow := "a: " + strings.Repeat("[", 4000) + "1" + strings.Repeat("]", 4000) + "\n"
	if _, err := ImportRoutingSource(context.Background(), deepFlow); err == nil || !strings.Contains(err.Error(), "nesting depth") {
		t.Fatalf("expected deep YAML flow nesting rejection, got %v", err)
	}
	apostropheBypass := "k: it's\na: " + strings.Repeat("[", 4000) + "1" + strings.Repeat("]", 4000) + "\nz: x'y\n"
	if _, err := ImportRoutingSource(context.Background(), apostropheBypass); err == nil || !strings.Contains(err.Error(), "nesting depth") {
		t.Fatalf("expected apostrophe-wrapped YAML flow bomb rejection, got %v", err)
	}
	quotedBrackets := "proxy-groups:\n  - name: \"" + strings.Repeat("[", 50) + "\"\n    type: select\n    proxies: [DIRECT]\n"
	if _, err := ImportRoutingSource(context.Background(), quotedBrackets); err != nil {
		t.Fatalf("benign quoted brackets falsely rejected: %v", err)
	}
	var deepBlock strings.Builder
	for i := 0; i <= maxYAMLDepth+2; i++ {
		deepBlock.WriteString(strings.Repeat("  ", i))
		fmt.Fprintf(&deepBlock, "k%d:\n", i)
	}
	deepBlock.WriteString(strings.Repeat("  ", maxYAMLDepth+3) + "v: 1\n")
	if _, err := ImportRoutingSource(context.Background(), deepBlock.String()); err == nil || !strings.Contains(err.Error(), "nesting depth") {
		t.Fatalf("expected deep YAML block nesting rejection, got %v", err)
	}

	// ComputeHeaders returns error for url delivery without hostedConfigURL and oversized inline without hostedConfigURL.
	if _, _, _, err := ComputeHeaders(HeaderSettings{ConfigDelivery: "url", HideConfig: true}, ""); err == nil || !strings.Contains(err.Error(), "hosted config URL") {
		t.Fatalf("expected url delivery error with empty hostedConfigURL, got %v", err)
	}
	bigRules := make([]GroupedRuleSpec, 0, 1200)
	for i := 0; i < 1200; i++ {
		bigRules = append(bigRules, GroupedRuleSpec{Match: fmt.Sprintf("domain:host-%04d-%s.example", i, strings.Repeat("x", 32)), Target: "PROXY"})
	}
	bigRaw, _ := json.Marshal(RemoteConfig{Version: 1, Routing: &RemoteRoutingConfig{PreferredMode: "grouped", Grouped: &GroupedRoutingConfig{Rules: bigRules}}})
	if _, _, _, err := ComputeHeaders(HeaderSettings{ConfigDelivery: "inline", ConfigJSON: string(bigRaw)}, ""); err == nil || !strings.Contains(err.Error(), "no hosted URL is available") {
		t.Fatalf("expected oversized inline error without hostedConfigURL, got %v", err)
	}
}

func TestImportHappJSONAndClashYAML(t *testing.T) {
	// 1. GitHub blob URL normalization
	blob := "https://github.com/hydraponique/roscomvpn-routing/blob/main/HAPP/DEFAULT.JSON"
	wantRaw := "https://raw.githubusercontent.com/hydraponique/roscomvpn-routing/main/HAPP/DEFAULT.JSON"
	if got := NormalizeGitHubBlobURL(blob); got != wantRaw {
		t.Fatalf("NormalizeGitHubBlobURL = %q, want %q", got, wantRaw)
	}

	// 2. Happ DEFAULT.JSON
	happJSON := `{
		"Name": "RU Default",
		"RouteOrder": "block-proxy-direct",
		"DirectSites": ["geosite:ru", "domain:gosuslugi.ru"],
		"ProxySites": ["geosite:openai", "geosite:youtube"],
		"BlockSites": ["geosite:category-ads-all"],
		"DirectIp": ["geoip:private", "geoip:ru"]
	}`
	res, err := ImportRoutingSource(context.Background(), happJSON)
	if err != nil {
		t.Fatalf("ImportRoutingSource Happ JSON: %v", err)
	}
	if res.DetectedFormat != "happ_json" || res.Routing == nil || res.Routing.Standard == nil {
		t.Fatalf("unexpected Happ import result: %+v", res)
	}
	if len(res.Routing.Standard.Direct) != 2 || len(res.Routing.Standard.Proxy) != 2 || len(res.Routing.Standard.Block) != 1 {
		t.Fatalf("unexpected Standard counts: %+v", res.Routing.Standard)
	}

	// 3. Clash YAML (with explicit proxies list + filter)
	clashYAML := `
proxy-groups:
  - name: "Base"
    type: select
    proxies:
      - "NL-1"
      - "DE-1"
      - "DIRECT"
  - name: "AI Group"
    type: url-test
    filter: "US|NL"
    interval: 300
rules:
  - GEOSITE,openai,AI Group
  - GEOSITE,ru,DIRECT
  - DOMAIN-SUFFIX,example.org,PROXY
  - GEOSITE,category-ads-all,REJECT
`
	res2, err := ImportRoutingSource(context.Background(), clashYAML)
	if err != nil {
		t.Fatalf("ImportRoutingSource Clash YAML: %v", err)
	}
	if res2.DetectedFormat != "clash_yaml" || res2.Routing == nil || res2.Routing.Grouped == nil {
		t.Fatalf("unexpected Clash import result: %+v", res2)
	}
	if len(res2.Routing.Grouped.Groups) != 2 || len(res2.Routing.Grouped.Groups[0].Nodes) != 3 || res2.Routing.Grouped.Groups[0].Default != "NL-1" {
		t.Fatalf("expected explicit Clash proxies preserved in Nodes, got: %+v", res2.Routing.Grouped.Groups)
	}
	if res2.Routing.Grouped.Groups[1].ID != "ai_group" {
		t.Fatalf("unexpected Clash groups: %+v", res2.Routing.Grouped.Groups)
	}
	if len(res2.Routing.Grouped.Rules) != 4 || res2.Routing.Grouped.Rules[0].Target != "ai_group" || res2.Routing.Grouped.Rules[3].Target != "BLOCK" {
		t.Fatalf("unexpected Clash rules: %+v", res2.Routing.Grouped.Rules)
	}
}
