package service

import (
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func seedXrayTemplate(t *testing.T, template string) {
	t.Helper()
	s := &SettingService{}
	if err := s.saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatalf("saveSetting: %v", err)
	}
}

func routingRulesFromTemplate(t *testing.T, template string) []map[string]any {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal([]byte(template), &cfg); err != nil {
		t.Fatalf("unmarshal template: %v", err)
	}
	return routingRulesFromCfg(cfg)
}

func TestPropagateInboundTagRename_UpdatesRoutingRule(t *testing.T) {
	setupSettingTestDB(t)
	seedXrayTemplate(t, `{
		"routing": {
			"rules": [
				{"type":"field","inboundTag":["in-21368-tcp"],"outboundTag":"direct"},
				{"type":"field","inboundTag":["api"],"outboundTag":"api"}
			]
		},
		"outbounds": [{"tag":"direct","protocol":"freedom"}]
	}`)

	svc := &XraySettingService{}
	changed, err := svc.PropagateInboundTagRename("in-21368-tcp", "in-33000-tcp")
	if err != nil {
		t.Fatalf("PropagateInboundTagRename: %v", err)
	}
	if !changed {
		t.Fatal("expected routing template to change")
	}

	got, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	rules := routingRulesFromTemplate(t, got)
	if len(rules) != 2 {
		t.Fatalf("rules len = %d, want 2", len(rules))
	}
	if tags := readInboundTags(rules[1]["inboundTag"]); tags[0] != "in-33000-tcp" {
		t.Fatalf("renamed rule inboundTag = %v, want [in-33000-tcp]", tags)
	}
	if tags := readInboundTags(rules[0]["inboundTag"]); tags[0] != "api" {
		t.Fatalf("api rule should stay untouched, got %v", tags)
	}
}

func TestPropagateInboundTagRename_UpdatesLoopbackOutbound(t *testing.T) {
	setupSettingTestDB(t)
	seedXrayTemplate(t, `{
		"routing": {"rules": []},
		"outbounds": [
			{"tag":"loop","protocol":"loopback","settings":{"inboundTag":"in-21368-tcp"}}
		]
	}`)

	svc := &XraySettingService{}
	if _, err := svc.PropagateInboundTagRename("in-21368-tcp", "in-33000-tcp"); err != nil {
		t.Fatalf("PropagateInboundTagRename: %v", err)
	}

	got, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	outbounds := outboundsFromCfg(cfg)
	settings := outbounds[0].(map[string]any)["settings"].(map[string]any)
	if settings["inboundTag"] != "in-33000-tcp" {
		t.Fatalf("loopback inboundTag = %v, want in-33000-tcp", settings["inboundTag"])
	}
}

func TestRemoveInboundTagReferences_DropsInboundOnlyRule(t *testing.T) {
	setupSettingTestDB(t)
	seedXrayTemplate(t, `{
		"routing": {
			"rules": [
				{"type":"field","inboundTag":["in-21368-tcp"],"outboundTag":"direct"},
				{"type":"field","inboundTag":["api"],"outboundTag":"api"}
			]
		}
	}`)

	svc := &XraySettingService{}
	changed, err := svc.RemoveInboundTagReferences("in-21368-tcp")
	if err != nil {
		t.Fatalf("RemoveInboundTagReferences: %v", err)
	}
	if !changed {
		t.Fatal("expected template to change")
	}

	got, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	rules := routingRulesFromTemplate(t, got)
	if len(rules) != 1 {
		t.Fatalf("rules len = %d, want 1 (api rule only)", len(rules))
	}
	if tags := readInboundTags(rules[0]["inboundTag"]); tags[0] != "api" {
		t.Fatalf("remaining rule = %v, want api rule", tags)
	}
}

func TestRemoveInboundTagReferences_KeepsRuleWithOtherMatchers(t *testing.T) {
	setupSettingTestDB(t)
	seedXrayTemplate(t, `{
		"routing": {
			"rules": [
				{"type":"field","inboundTag":["api"],"outboundTag":"api"},
				{
					"type":"field",
					"inboundTag":["in-21368-tcp"],
					"domain":["example.com"],
					"outboundTag":"direct"
				}
			]
		}
	}`)

	svc := &XraySettingService{}
	if _, err := svc.RemoveInboundTagReferences("in-21368-tcp"); err != nil {
		t.Fatalf("RemoveInboundTagReferences: %v", err)
	}

	got, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	rule := findRuleByOutbound(t, got, "direct")
	if _, ok := rule["inboundTag"]; ok {
		t.Fatalf("inboundTag should be removed, rule = %#v", rule)
	}
	if domain, _ := rule["domain"].([]any); len(domain) != 1 {
		t.Fatalf("domain matcher should remain, rule = %#v", rule)
	}
}

func TestRemoveInboundTagReferences_KeepsSourceScopedRule(t *testing.T) {
	setupSettingTestDB(t)
	seedXrayTemplate(t, `{
		"routing": {
			"rules": [
				{
					"type":"field",
					"inboundTag":["in-443-tcp"],
					"source":["10.0.0.0/8"],
					"outboundTag":"blocked"
				}
			]
		}
	}`)

	svc := &XraySettingService{}
	if _, err := svc.RemoveInboundTagReferences("in-443-tcp"); err != nil {
		t.Fatalf("RemoveInboundTagReferences: %v", err)
	}

	got, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	rule := findRuleByOutbound(t, got, "blocked")
	if _, ok := rule["inboundTag"]; ok {
		t.Fatalf("inboundTag should be trimmed, rule = %#v", rule)
	}
	if src, _ := rule["source"].([]any); len(src) != 1 {
		t.Fatalf("source-scoped rule was dropped instead of kept; rule = %#v", rule)
	}
}

func TestRemoveInboundTagReferences_RemovesOneTagFromMultiInboundRule(t *testing.T) {
	setupSettingTestDB(t)
	seedXrayTemplate(t, `{
		"routing": {
			"rules": [
				{"type":"field","inboundTag":["api"],"outboundTag":"api"},
				{
					"type":"field",
					"inboundTag":["in-21368-tcp","in-443-tcp"],
					"outboundTag":"direct"
				}
			]
		}
	}`)

	svc := &XraySettingService{}
	if _, err := svc.RemoveInboundTagReferences("in-21368-tcp"); err != nil {
		t.Fatalf("RemoveInboundTagReferences: %v", err)
	}

	got, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	rule := findRuleByOutbound(t, got, "direct")
	if tags := readInboundTags(rule["inboundTag"]); len(tags) != 1 || tags[0] != "in-443-tcp" {
		t.Fatalf("inboundTag = %v, want [in-443-tcp]", tags)
	}
}

// The core lowercases a protocol id before resolving the handler, so "Loopback"
// is the loopback outbound whose inboundTag has to follow the inbound it names.
func TestReplaceInboundTagInOutbounds_ReadsTheProtocolIDLikeTheCore(t *testing.T) {
	tests := []struct {
		name     string
		protocol any
		want     bool
		wantTag  any
	}{
		{"canonical loopback is rewritten", "loopback", true, "new-tag"},
		{"capitalised loopback is rewritten", "Loopback", true, "new-tag"},
		{"uppercase loopback is rewritten", "LOOPBACK", true, "new-tag"},
		{"another protocol keeps its tag", "vmess", false, "old-tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outbounds := []any{map[string]any{
				"protocol": tt.protocol,
				"settings": map[string]any{"inboundTag": "old-tag"},
			}}
			if got := replaceInboundTagInOutbounds(outbounds, "old-tag", "new-tag"); got != tt.want {
				t.Errorf("changed = %v, want %v", got, tt.want)
			}
			settings := outbounds[0].(map[string]any)["settings"].(map[string]any)
			if got := settings["inboundTag"]; got != tt.wantTag {
				t.Errorf("inboundTag = %v, want %v", got, tt.wantTag)
			}
		})
	}
}

func TestRemoveInboundTagFromOutbounds_ReadsTheProtocolIDLikeTheCore(t *testing.T) {
	tests := []struct {
		name     string
		protocol any
		want     bool
		wantTag  any
	}{
		{"canonical loopback is cleared", "loopback", true, nil},
		{"capitalised loopback is cleared", "Loopback", true, nil},
		{"uppercase loopback is cleared", "LOOPBACK", true, nil},
		{"another protocol keeps its tag", "vmess", false, "gone-tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outbounds := []any{map[string]any{
				"protocol": tt.protocol,
				"settings": map[string]any{"inboundTag": "gone-tag"},
			}}
			if got := removeInboundTagFromOutbounds(outbounds, "gone-tag"); got != tt.want {
				t.Errorf("changed = %v, want %v", got, tt.want)
			}
			settings := outbounds[0].(map[string]any)["settings"].(map[string]any)
			got, ok := settings["inboundTag"]
			if tt.wantTag == nil {
				if ok {
					t.Errorf("inboundTag = %v, want the key gone", got)
				}
				return
			}
			if !ok || got != tt.wantTag {
				t.Errorf("inboundTag = %v (present=%v), want %v", got, ok, tt.wantTag)
			}
		})
	}
}

func findRuleByOutbound(t *testing.T, template, outbound string) map[string]any {
	t.Helper()
	for _, rule := range routingRulesFromTemplate(t, template) {
		if rule["outboundTag"] == outbound {
			return rule
		}
	}
	t.Fatalf("no rule with outboundTag %q in %s", outbound, template)
	return nil
}

func TestPropagateInboundTagRename_WorksWithConflictDB(t *testing.T) {
	setupConflictDB(t)
	seedXrayTemplate(t, `{
		"routing": {
			"rules": [
				{"type":"field","inboundTag":["in-22435-tcp"],"outboundTag":"direct"}
			]
		},
		"outbounds": [{"tag":"direct","protocol":"freedom"}]
	}`)

	svc := &XraySettingService{}
	changed, err := svc.PropagateInboundTagRename("in-22435-tcp", "in-33000-tcp")
	if err != nil {
		t.Fatalf("PropagateInboundTagRename: %v", err)
	}
	if !changed {
		t.Fatal("expected template to change")
	}
}

func TestUpdateInbound_PropagatesRoutingRuleOnPortChange(t *testing.T) {
	setupConflictDB(t)
	seedXrayTemplate(t, `{
		"routing": {
			"rules": [
				{"type":"field","inboundTag":["api"],"outboundTag":"api"},
				{"type":"field","inboundTag":["in-22435-tcp"],"outboundTag":"direct"}
			]
		},
		"outbounds": [{"tag":"direct","protocol":"freedom"}]
	}`)
	seedInboundConflict(t, "in-22435-tcp", "0.0.0.0", 22435, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`)

	var existing model.Inbound
	if err := database.GetDB().Where("tag = ?", "in-22435-tcp").First(&existing).Error; err != nil {
		t.Fatalf("read seeded row: %v", err)
	}

	svc := &InboundService{}
	update := existing
	update.Port = 33000
	update.Tag = "in-22435-tcp"
	got, needRestart, err := svc.UpdateInbound(&update)
	if err != nil {
		t.Fatalf("UpdateInbound: %v", err)
	}
	if got.Tag != "in-33000-tcp" {
		t.Fatalf("returned tag = %q, want in-33000-tcp", got.Tag)
	}
	if !needRestart {
		t.Fatal("expected needRestart after routing template sync on tag rename")
	}

	xraySvc := &XraySettingService{}
	template, err := xraySvc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	rule := findRuleByOutbound(t, template, "direct")
	if tags := readInboundTags(rule["inboundTag"]); tags[0] != "in-33000-tcp" {
		t.Fatalf("routing inboundTag = %v, want [in-33000-tcp]", tags)
	}
}

func TestDelInbound_RemovesInboundOnlyRoutingRule(t *testing.T) {
	setupConflictDB(t)
	seedXrayTemplate(t, `{
		"routing": {
			"rules": [
				{"type":"field","inboundTag":["api"],"outboundTag":"api"},
				{"type":"field","inboundTag":["in-22435-tcp"],"outboundTag":"direct"},
				{"type":"field","inboundTag":["in-443-tcp"],"outboundTag":"blocked"}
			]
		}
	}`)
	seedInboundConflict(t, "in-22435-tcp", "0.0.0.0", 22435, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`)

	var existing model.Inbound
	if err := database.GetDB().Where("tag = ?", "in-22435-tcp").First(&existing).Error; err != nil {
		t.Fatalf("read seeded row: %v", err)
	}

	svc := &InboundService{}
	if _, err := svc.DelInbound(existing.Id); err != nil {
		t.Fatalf("DelInbound: %v", err)
	}

	xraySvc := &XraySettingService{}
	template, err := xraySvc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	rules := routingRulesFromTemplate(t, template)
	for _, rule := range rules {
		if rule["outboundTag"] == "direct" {
			t.Fatalf("direct rule should be removed, got %#v", rule)
		}
	}
	findRuleByOutbound(t, template, "blocked")
}

// The core reads a string inboundTag as a comma list, so a rename or a delete has to as well.
func TestInboundTagSyncReadsCommaSeparatedTags(t *testing.T) {
	setupSettingTestDB(t)
	seedXrayTemplate(t, `{"routing":{"rules":[
		{"type":"field","inboundTag":["api"],"outboundTag":"api"},
		{"type":"field","inboundTag":"in-1,in-2","outboundTag":"direct"}]}}`)
	svc := &XraySettingService{}
	if refs, _, err := inboundTagRefCounts(mustTemplate(t, svc), "in-2"); err != nil || refs != 1 {
		t.Fatalf("references to in-2 = %d (err %v), want 1", refs, err)
	}
	if changed, err := svc.PropagateInboundTagRename("in-2", "in-3"); err != nil || !changed {
		t.Fatalf("rename: changed=%v err=%v", changed, err)
	}
	if changed, err := svc.RemoveInboundTagReferences("in-1"); err != nil || !changed {
		t.Fatalf("remove: changed=%v err=%v", changed, err)
	}
	rule := findRuleByOutbound(t, mustTemplate(t, svc), "direct")
	if tags := readInboundTags(rule["inboundTag"]); len(tags) != 1 || tags[0] != "in-3" {
		t.Fatalf("inboundTag = %v, want [in-3]", rule["inboundTag"])
	}

	before := []byte(`{"rules":[{"inboundTag":"in-1,relay","outboundTag":"a"}]}`)
	after := []byte(`{"rules":[{"inboundTag":"in-1,relay","outboundTag":"b"}]}`)
	if !routingRulesChanged(before, after, map[string]bool{"relay": true}, false) {
		t.Fatal("a changed rule for in-1,relay was not seen as one for relay")
	}
}

func mustTemplate(t *testing.T, svc *XraySettingService) string {
	t.Helper()
	template, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("GetXrayConfigTemplate: %v", err)
	}
	return template
}
