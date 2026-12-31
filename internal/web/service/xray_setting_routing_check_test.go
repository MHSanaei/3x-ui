package service

import (
	"strings"
	"testing"
)

const templateWithBrokenRule = `{"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"rules":[
	{"type":"field","inboundTag":["api"],"outboundTag":"api"},
	{"type":"field","comment":"block ads","attrs":{":path":"*"},"outboundTag":"direct"},
	{"type":"field","inboundTag":["in-1"],"outboundTag":"direct"}]}}`

// Saved unchecked, the rule kept every later change from the core, crashed a running one through
// the routing API and stopped the next start, with nothing that named it.
func TestSaveXraySettingNamesTheRoutingRuleTheCoreRefuses(t *testing.T) {
	setupSettingTestDB(t)
	err := (&XraySettingService{}).SaveXraySetting(templateWithBrokenRule)
	if err == nil || !strings.Contains(err.Error(), `routing rule #2 (block ads): attrs ":path"`) {
		t.Fatalf("SaveXraySetting = %v, want it to name rule 2", err)
	}
}

// The panel's own edits must go on with a broken rule already stored: refusing them would leave
// the renamed inbound's rules pointing at a tag that is gone.
func TestInboundTagSyncWorksBesideAStoredBrokenRule(t *testing.T) {
	setupSettingTestDB(t)
	seedXrayTemplate(t, templateWithBrokenRule)
	svc := &XraySettingService{}
	if changed, err := svc.PropagateInboundTagRename("in-1", "in-2"); err != nil || !changed {
		t.Fatalf("rename: changed=%v err=%v", changed, err)
	}
	if changed, err := svc.RemoveInboundTagReferences("in-2"); err != nil || !changed {
		t.Fatalf("remove: changed=%v err=%v", changed, err)
	}
	got, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	rules := routingRulesFromTemplate(t, got)
	if len(rules) != 2 || rules[1]["comment"] != "block ads" {
		t.Fatalf("rules = %v, want the api rule and the untouched broken one", rules)
	}
}
