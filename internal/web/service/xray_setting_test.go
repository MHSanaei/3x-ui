package service

import (
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/xtls/xray-core/app/router"
	"github.com/xtls/xray-core/infra/conf"
	"google.golang.org/protobuf/proto"
)

func TestShouldSkipLegacyUnencryptedOutboundRejection(t *testing.T) {
	prohibited := errors.New("vless without TLS or other encryption is prohibited unless the server address is a private IP or domain")
	public := []byte(`{"protocol":"vless","settings":{"address":"8.8.8.8","port":443}}`)
	cgnat := []byte(`{"protocol":"vless","settings":{"address":"100.64.1.2","port":443}}`)
	cgnatVnext := []byte(`{"protocol":"vless","settings":{"vnext":[{"address":"100.100.1.1","port":443}]}}`)
	benchmarkTrojan := []byte(`{"protocol":"trojan","settings":{"servers":[{"address":"198.18.0.9","port":443}]}}`)

	tests := []struct {
		name     string
		version  string
		outbound []byte
		err      error
		want     bool
	}{
		{name: "older core", version: "26.4.25", outbound: public, err: prohibited, want: true},
		{name: "boundary version", version: "26.7.11", outbound: public, err: prohibited, want: false},
		{name: "newer core", version: "26.10.0", outbound: public, err: prohibited, want: false},
		{name: "unknown version", version: "Unknown", outbound: public, err: prohibited, want: false},
		{name: "unparseable version", version: "26.7", outbound: public, err: prohibited, want: false},
		{name: "empty version", version: "", outbound: public, err: prohibited, want: false},
		{name: "unrelated validation error", version: "26.4.25", outbound: public, err: errors.New("invalid outbound"), want: false},
		{name: "cgnat on a core that still counts it private", version: "26.10.21", outbound: cgnat, err: prohibited, want: true},
		{name: "cgnat vnext on a core that still counts it private", version: "26.10.21", outbound: cgnatVnext, err: prohibited, want: true},
		{name: "benchmark range trojan on a core that still counts it private", version: "26.10.21", outbound: benchmarkTrojan, err: prohibited, want: true},
		{name: "cgnat on the core that narrowed private", version: "26.10.29", outbound: cgnat, err: prohibited, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldSkipLegacyUnencryptedOutboundRejection(tt.version, tt.outbound, tt.err); got != tt.want {
				t.Fatalf("shouldSkipLegacyUnencryptedOutboundRejection(%q, %s, %v) = %v, want %v", tt.version, tt.outbound, tt.err, got, tt.want)
			}
		})
	}
}

func TestCompareXrayCoreVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
		ok   bool
	}{
		{a: "26.7.11", b: "26.7.11", want: 0, ok: true},
		{a: "26.10.0", b: "26.7.11", want: 1, ok: true},
		{a: "v26.4.25", b: "26.7.11", want: -1, ok: true},
		{a: "Unknown", b: "26.7.11", want: 0, ok: false},
	}

	for _, tt := range tests {
		got, ok := compareXrayCoreVersions(tt.a, tt.b)
		if got != tt.want || ok != tt.ok {
			t.Errorf("compareXrayCoreVersions(%q, %q) = (%d, %v), want (%d, %v)", tt.a, tt.b, got, ok, tt.want, tt.ok)
		}
	}
}

func TestUnwrapXrayTemplateConfig(t *testing.T) {
	real := `{"log":{},"inbounds":[],"outbounds":[],"routing":{}}`

	t.Run("passes through a clean config", func(t *testing.T) {
		if got := UnwrapXrayTemplateConfig(real); got != real {
			t.Fatalf("clean config was modified: %s", got)
		}
	})

	t.Run("passes through invalid JSON unchanged", func(t *testing.T) {
		in := "not json at all"
		if got := UnwrapXrayTemplateConfig(in); got != in {
			t.Fatalf("invalid input was modified: %s", got)
		}
	})

	t.Run("unwraps one layer of response-shaped wrapper", func(t *testing.T) {
		wrapper := `{"inboundTags":["tag"],"outboundTestUrl":"x","xraySetting":` + real + `}`
		got := UnwrapXrayTemplateConfig(wrapper)
		if !equalJSON(t, got, real) {
			t.Fatalf("want %s, got %s", real, got)
		}
	})

	t.Run("unwraps multiple stacked layers", func(t *testing.T) {
		lvl1 := `{"xraySetting":` + real + `}`
		lvl2 := `{"xraySetting":` + lvl1 + `}`
		lvl3 := `{"xraySetting":` + lvl2 + `}`
		got := UnwrapXrayTemplateConfig(lvl3)
		if !equalJSON(t, got, real) {
			t.Fatalf("want %s, got %s", real, got)
		}
	})

	t.Run("handles an xraySetting stored as a JSON-encoded string", func(t *testing.T) {
		encoded, _ := json.Marshal(real) // becomes a quoted string
		wrapper := `{"xraySetting":` + string(encoded) + `}`
		got := UnwrapXrayTemplateConfig(wrapper)
		if !equalJSON(t, got, real) {
			t.Fatalf("want %s, got %s", real, got)
		}
	})

	t.Run("does not unwrap when top level already has real xray keys", func(t *testing.T) {
		// Pathological but defensible: if a user's actual config somehow
		// has both the real keys and an unrelated `xraySetting` key, we
		// must not strip it.
		in := `{"inbounds":[],"xraySetting":{"some":"thing"}}`
		got := UnwrapXrayTemplateConfig(in)
		if got != in {
			t.Fatalf("should have left real config alone, got %s", got)
		}
	})

	t.Run("stops at a reasonable depth", func(t *testing.T) {
		// Build a deeper-than-maxDepth chain that ends at something
		// non-wrapped, and confirm we end up at some valid JSON (we
		// don't loop forever and we don't blow the stack).
		s := real
		for range 16 {
			s = `{"xraySetting":` + s + `}`
		}
		got := UnwrapXrayTemplateConfig(s)
		if !strings.Contains(got, `"inbounds"`) && !strings.Contains(got, `"xraySetting"`) {
			t.Fatalf("unexpected tail: %s", got)
		}
	})
}

func equalJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var va, vb any
	if err := json.Unmarshal([]byte(a), &va); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &vb); err != nil {
		return false
	}
	ja, _ := json.Marshal(va)
	jb, _ := json.Marshal(vb)
	return string(ja) == string(jb)
}

// firstRuleOutbound parses the (post-hoisted) config and returns
// routing.rules[0].outboundTag, or "" if anything is missing.
func firstRuleOutbound(t *testing.T, raw string) string {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal cfg: %v", err)
	}
	routing, _ := cfg["routing"].(map[string]any)
	rules, _ := routing["rules"].([]any)
	if len(rules) == 0 {
		return ""
	}
	first, _ := rules[0].(map[string]any)
	tag, _ := first["outboundTag"].(string)
	return tag
}

func TestEnsureStatsRouting_HoistsApiRuleFromMiddle(t *testing.T) {
	// #4113 repro shape: admin added a cascade outbound and put a
	// catch-all routing rule above the api rule. stats query path
	// gets starved by the catch-all unless we hoist the api rule.
	in := `{
		"routing": {
			"rules": [
				{"type":"field","inboundTag":["inbound-vless"],"outboundTag":"vless-cascade"},
				{"type":"field","inboundTag":["api"],"outboundTag":"api"},
				{"type":"field","outboundTag":"blocked","ip":["geoip:private"]}
			]
		}
	}`
	out, err := EnsureStatsRouting(in)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got := firstRuleOutbound(t, out); got != "api" {
		t.Fatalf("api rule should be at index 0 after hoist, got first outboundTag = %q\nfull: %s", got, out)
	}
}

func TestEnsureStatsRouting_NoOpWhenAlreadyFirst(t *testing.T) {
	// Don't churn the JSON when nothing needs fixing — same string in,
	// same string out. Lets the diff in the panel UI stay quiet for
	// well-formed configs.
	in := `{"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"},{"type":"field","outboundTag":"blocked","ip":["geoip:private"]}]}}`
	out, err := EnsureStatsRouting(in)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if out != in {
		t.Fatalf("expected unchanged input, got: %s", out)
	}
}

func TestEnsureStatsRouting_InsertsDefaultWhenMissing(t *testing.T) {
	// Some admins delete the api rule by accident. Re-add a default
	// at the front so stats keep working after the next save.
	in := `{"routing":{"rules":[{"type":"field","outboundTag":"vless-cascade","inboundTag":["inbound-vless"]}]}}`
	out, err := EnsureStatsRouting(in)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got := firstRuleOutbound(t, out); got != "api" {
		t.Fatalf("default api rule should be inserted at index 0, got %q\nfull: %s", got, out)
	}
	// The original rule should still be there, just shifted.
	var cfg map[string]any
	json.Unmarshal([]byte(out), &cfg)
	rules := cfg["routing"].(map[string]any)["rules"].([]any)
	if len(rules) != 2 {
		t.Fatalf("expected 2 rules after insert, got %d: %v", len(rules), rules)
	}
}

func TestEnsureStatsRouting_NoRoutingBlock(t *testing.T) {
	// Pathological but possible: empty config or one without a routing
	// section. Don't crash, and create the section with the api rule.
	in := `{"log":{}}`
	out, err := EnsureStatsRouting(in)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got := firstRuleOutbound(t, out); got != "api" {
		t.Fatalf("api rule should be created when routing was missing, got %q\nfull: %s", got, out)
	}
}

func TestEnsureStatsRouting_InvalidJsonReturnsAsIs(t *testing.T) {
	// SaveXraySetting calls CheckXrayConfig before this helper, so
	// invalid JSON shouldn't reach us in practice — but be defensive
	// about garbage in (return same garbage out plus an error) so the
	// caller can choose to skip the hoist instead of corrupting input.
	in := "definitely not json"
	out, err := EnsureStatsRouting(in)
	if err == nil {
		t.Fatalf("expected error for invalid json, got none")
	}
	if out != in {
		t.Fatalf("expected raw passthrough on error, got %q", out)
	}
}

func TestEnsureStatsRouting_AcceptsInboundTagAsString(t *testing.T) {
	// Some manually-edited configs use a single string instead of an
	// array for inboundTag. Make sure we still recognize the api rule.
	in := `{"routing":{"rules":[{"type":"field","inboundTag":["other"],"outboundTag":"vless-cascade"},{"type":"field","inboundTag":"api","outboundTag":"api"}]}}`
	out, err := EnsureStatsRouting(in)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got := firstRuleOutbound(t, out); got != "api" {
		t.Fatalf("api rule with string-form inboundTag should hoist to front, got %q\nfull: %s", got, out)
	}
}

// xray-core 26.10.17 (#7136) refuses a routing "script" beside rules, which SaveXraySetting always
// keeps for the api inbound, and a dns "script" beside fallback switches or domain-scoped servers.
func TestCheckXrayConfig_RefusesLuaScriptsTheCoreRefuses(t *testing.T) {
	const outbounds = `"outbounds":[{"protocol":"freedom","tag":"direct"}]`
	tests := []struct{ name, template, want string }{
		{"routing script", `{"routing":{"script":"route.lua"},` + outbounds + `}`, `routing: "script" cannot be used`},
		{"dns script beside a domain-scoped server", `{"dns":{"script":"dns.lua","servers":[{"address":"1.1.1.1","domains":["example.com"]}]},` + outbounds + `}`, `dns: "script" cannot be used`},
		{"dns script beside parallel queries", `{"dns":{"script":"dns.lua","enableParallelQuery":true,"servers":["1.1.1.1"]},` + outbounds + `}`, `dns: "script" cannot be used`},
		{"dns script beside plain servers", `{"dns":{"script":"dns.lua","servers":["1.1.1.1",{"address":"8.8.8.8"}]},` + outbounds + `}`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := (&XraySettingService{}).CheckXrayConfig(tc.template)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("CheckXrayConfig = %v, want the script the core accepts kept", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckXrayConfig = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// xray-core 26.10.29 (#7267) refuses these geodata settings when the core starts, stopping every inbound.
func TestCheckXrayConfig_RefusesGeodataTheCoreRefuses(t *testing.T) {
	const outbounds = `"outbounds":[{"protocol":"freedom","tag":"direct"}]`
	geodata := func(cron string, files ...string) string {
		assets := make([]string, len(files))
		for i, f := range files {
			assets[i] = `{"url":"https://example.com/` + f + `","file":"` + f + `"}`
		}
		return `{"geodata":{"cron":"` + cron + `","assets":[` + strings.Join(assets, ",") + `]},` + outbounds + `}`
	}
	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = "geo" + strconv.Itoa(i) + ".dat"
	}
	tests := []struct{ name, template, want string }{
		{"file that is not .dat", geodata("0 4 * * *", "custom.mmdb"), "file extension must be .dat"},
		{"more than 100 assets", geodata("0 4 * * *", tooMany...), "at most 100 assets"},
		{"cron the core cannot parse", geodata("every day", "custom.dat"), "invalid geodata cron"},
		{"interval under a minute", geodata("@every 30s", "custom.dat"), "at least 1 minute"},
		{"upper-case extension on a daily cron", geodata("0 4 * * *", "Custom.DAT"), ""},
		{"no cron leaves the assets unscheduled", geodata("", "custom.mmdb"), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := (&XraySettingService{}).CheckXrayConfig(tc.template)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("CheckXrayConfig = %v, want the geodata the core accepts kept", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckXrayConfig = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// A template saved under 26.10.10 can carry those scripts; the build drops them so the core still
// starts, and the vendored loader accepts the routing and dns sections it then emits.
func TestGetXrayConfig_DropsLuaScriptsTheCoreRefuses(t *testing.T) {
	setupConflictDB(t)
	template := `{"outbounds":[{"protocol":"freedom","tag":"direct"}],
		"routing":{"domainStrategy":"AsIs","script":"route.lua","rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},
		"dns":{"script":"dns.lua","servers":[{"address":"1.1.1.1","domains":["example.com"]}]}}`
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatalf("seed template: %v", err)
	}

	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	router := new(conf.RouterConfig)
	if err := json.Unmarshal(cfg.RouterConfig, router); err != nil {
		t.Fatalf("decode routing: %v", err)
	}
	if _, err := router.Build(); err != nil {
		t.Fatalf("xray-core refuses the emitted routing: %v", err)
	}
	dns := new(conf.DNSConfig)
	if err := json.Unmarshal(cfg.DNSConfig, dns); err != nil {
		t.Fatalf("decode dns: %v", err)
	}
	if _, err := dns.Build(); err != nil {
		t.Fatalf("xray-core refuses the emitted dns: %v", err)
	}
}

func TestGetXrayConfig_SourceAndDomainsAliasSemanticsPreserved(t *testing.T) {
	setupConflictDB(t)

	buildRouting := func(template string) *router.Config {
		t.Helper()
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
			t.Fatalf("saveSetting: %v", err)
		}
		cfg, err := (&XrayService{}).GetXrayConfig()
		if err != nil {
			t.Fatalf("GetXrayConfig: %v", err)
		}
		rc := new(conf.RouterConfig)
		if err := json.Unmarshal(cfg.RouterConfig, rc); err != nil {
			t.Fatalf("decode routing: %v", err)
		}
		built, err := rc.Build()
		if err != nil {
			t.Fatalf("router.Build: %v", err)
		}
		return built
	}

	beforeSave := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"},{"protocol":"freedom","tag":"v6-out"}],
		"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","ip":["198.51.100.0/24"],"source":["::0/0"],"domain":["domain:first.example"],"domains":["domain:second.example"],"domainMatcher":"mph","outboundTag":"v6-out"}]}}`)

	afterSave := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"},{"protocol":"freedom","tag":"v6-out"}],
		"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","ip":["198.51.100.0/24"],"sourceIP":["::0/0"],"domain":["domain:second.example"],"domainMatcher":"mph","outboundTag":"v6-out"}]}}`)

	if !proto.Equal(beforeSave, afterSave) {
		t.Fatalf("compiled router config changed after frontend canonicalization:\nbefore=%+v\nafter=%+v", beforeSave, afterSave)
	}
	if len(afterSave.Rule) != 1 || len(afterSave.Rule[0].SourceIp) != 1 || afterSave.Rule[0].SourceIp[0].GetCustom().GetCidr() == nil {
		t.Fatalf("expected 1 routing rule with ::0/0 source CIDR, got %+v", afterSave.Rule)
	}
	if len(afterSave.Rule[0].Domain) != 1 || afterSave.Rule[0].Domain[0].GetCustom().GetValue() != "second.example" {
		t.Fatalf("expected domains alias to override domain, got %+v", afterSave.Rule[0].Domain)
	}
	cidr := afterSave.Rule[0].SourceIp[0].GetCustom().GetCidr()
	ipNet := &net.IPNet{IP: cidr.Ip, Mask: net.CIDRMask(int(cidr.Prefix), len(cidr.Ip)*8)}
	if !ipNet.Contains(net.ParseIP("2001:db8::1")) || ipNet.Contains(net.ParseIP("192.0.2.1")) {
		t.Fatalf("expected ::0/0 rule to match IPv6 and exclude IPv4, got %s", ipNet.String())
	}

	t.Run("comma-bearing regexp quantifiers preserve compiled matcher across domain/domains canonicalization", func(t *testing.T) {
		canonical := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":["regexp:^a{1,3}[.]example$"],"outboundTag":"direct"}]}}`)
		for _, rawRule := range []string{
			`{"type":"field","domain":["regexp:^a{1,3}[.]example$"],"outboundTag":"direct"}`,
			`{"type":"field","domains":["regexp:^a{1,3}[.]example$"],"outboundTag":"direct"}`,
		} {
			orig := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[` + rawRule + `]}}`)
			if !proto.Equal(orig, canonical) {
				t.Fatalf("compiled router config changed for %s", rawRule)
			}
		}

		// Verify splitting on comma changes the compiled routing matcher semantics.
		brokenBuilt := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":["regexp:^a{1","3}[.]example$"],"outboundTag":"direct"}]}}`)
		if proto.Equal(canonical, brokenBuilt) {
			t.Fatalf("expected broken split regexp quantifier to alter compiled router config")
		}
	})

	t.Run("stored string aliases preserve literal comma and whitespace semantics across canonicalization", func(t *testing.T) {
		beforeString := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domains":"domain:a.example, domain:b.example","outboundTag":"direct"}]}}`)
		afterPreserved := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":"domain:a.example, domain:b.example","outboundTag":"direct"}]}}`)
		if !proto.Equal(beforeString, afterPreserved) {
			t.Fatalf("preserving stored string alias altered compiled router config")
		}

		// UI CSV trimming strips the leading space on the second element, producing a different Xray domain value.
		trimmedRewritten := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":["domain:a.example","domain:b.example"],"outboundTag":"direct"}]}}`)
		if proto.Equal(beforeString, trimmedRewritten) {
			t.Fatalf("expected UI-trimmed entries to differ from raw Xray StringList string decoding")
		}

		// A stored string containing `{1,2}` is split on every comma by Xray's StringList.UnmarshalJSON.
		beforeBraceString := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domains":"domain:a{1,2},domain:b.example","outboundTag":"direct"}]}}`)
		afterBracePreserved := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":"domain:a{1,2},domain:b.example","outboundTag":"direct"}]}}`)
		if !proto.Equal(beforeBraceString, afterBracePreserved) {
			t.Fatalf("preserving stored brace string alias altered compiled router config")
		}
		braceJoinedArray := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":["domain:a{1,2}","domain:b.example"],"outboundTag":"direct"}]}}`)
		if proto.Equal(beforeBraceString, braceJoinedArray) {
			t.Fatalf("expected brace-aware CSV array splitting to differ from Xray StringList string decoding")
		}
	})

	t.Run("empty domain entries preserve compiled domain condition across canonicalization", func(t *testing.T) {
		beforeEmptyArray := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domains":[""],"inboundTag":["test"],"outboundTag":"direct"}]}}`)
		afterEmptyArray := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":[""],"inboundTag":["test"],"outboundTag":"direct"}]}}`)
		afterEmptyString := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":"","inboundTag":["test"],"outboundTag":"direct"}]}}`)

		if !proto.Equal(beforeEmptyArray, afterEmptyArray) {
			t.Fatalf("preserving empty array entry altered compiled router config")
		}
		if !proto.Equal(beforeEmptyArray, afterEmptyString) {
			t.Fatalf("preserving empty string entry altered compiled router config")
		}
		if len(afterEmptyArray.Rule) != 1 || len(afterEmptyArray.Rule[0].Domain) != 1 {
			t.Fatalf("expected 1 compiled domain condition for empty string entry, got %+v", afterEmptyArray.Rule)
		}

		// Dropping domain or replacing [""] with [] removes the domain condition, broadening the rule to IP-only traffic.
		droppedDomain := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","inboundTag":["test"],"outboundTag":"direct"}]}}`)
		emptySlice := buildRouting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","domain":[],"inboundTag":["test"],"outboundTag":"direct"}]}}`)
		if proto.Equal(beforeEmptyArray, droppedDomain) {
			t.Fatalf("expected omitted domain condition to differ from domains: [\"\"]")
		}
		if proto.Equal(beforeEmptyArray, emptySlice) {
			t.Fatalf("expected domain: [] to differ from domains: [\"\"]")
		}
	})
}
