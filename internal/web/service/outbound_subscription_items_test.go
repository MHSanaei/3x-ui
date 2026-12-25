package service

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// provider is a subscription server whose list a test changes between fetches.
type provider struct {
	sub   *model.OutboundSubscription
	links []string
}

func newProvider(t *testing.T, prefix string, links ...string) *provider {
	t.Helper()
	p := &provider{links: links}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Join(p.links, "\n"))
	}))
	t.Cleanup(server.Close)
	p.sub = &model.OutboundSubscription{Remark: prefix, Url: server.URL, AllowPrivate: true, TagPrefix: prefix, Enabled: true, UpdateInterval: 600}
	if err := database.GetDB().Create(p.sub).Error; err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	p.fetch(t, links...)
	return p
}

func (p *provider) fetch(t *testing.T, links ...string) {
	t.Helper()
	p.links = links
	if _, err := (&OutboundSubscriptionService{}).Refresh(p.sub.Id); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	(&XrayService{}).SetToNeedRestart()
	t.Cleanup(func() { (&XrayService{}).IsNeedRestartAndSetFalse() })
}

func (p *provider) reload(t *testing.T) *model.OutboundSubscription {
	t.Helper()
	sub, err := (&OutboundSubscriptionService{}).Get(p.sub.Id)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func vlessLink(user int, host, remark string) string {
	return fmt.Sprintf("vless://00000000-0000-4000-8000-%012d@%s:443?security=tls&type=tcp#%s", user, host, remark)
}

// importedItem finds the panel's item for the outbound with this tag, and whether it is enabled.
func importedItem(t *testing.T, tag string) (SubscriptionItem, bool) {
	t.Helper()
	panel, err := (&OutboundSubscriptionService{}).PanelOutbounds()
	if err != nil {
		t.Fatal(err)
	}
	for i, ob := range panel.Outbounds {
		if stringField(ob, "tag") == tag {
			return panel.Items[i], ob.(map[string]any)["enabled"] != false
		}
	}
	t.Fatalf("no imported outbound %q in %v", tag, panel.Outbounds)
	return SubscriptionItem{}, false
}

func switchItem(t *testing.T, item SubscriptionItem, enabled bool) error {
	t.Helper()
	template, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	err = (&XraySettingService{}).SaveXraySettingWithSwitches(template, []SubscriptionSwitch{{item.SubscriptionId, item.Key, enabled}})
	(&XrayService{}).SetToNeedRestart()
	return err
}

func mustSwitch(t *testing.T, tag string, enabled bool) {
	t.Helper()
	item, _ := importedItem(t, tag)
	if err := switchItem(t, item, enabled); err != nil {
		t.Fatalf("switch %q to %t: %v", tag, enabled, err)
	}
}

func templateWithRules(rules string) string {
	return `{"outbounds":[` + directOut + `],"routing":{"rules":[` + rules + `]}}`
}

func wantTargets(t *testing.T, when, template string, outbounds, rules []string) {
	t.Helper()
	got := buildTargets(t, template)
	if !slices.Equal(got.outbounds, outbounds) || !slices.Equal(got.rules, rules) {
		t.Fatalf("%s: outbounds = %v, rules = %v; want %v, %v", when, got.outbounds, got.rules, outbounds, rules)
	}
	if strings.Contains(got.raw, `"enabled"`) {
		t.Fatalf("%s: the panel-only key reached the core: %s", when, got.raw)
	}
}

func TestDisabledSubscriptionItemStaysOffAcrossRefreshes(t *testing.T) {
	initDisabledOutboundsDB(t)
	template := templateWithRules(`{"ruleTag":"to-hk","port":"443","outboundTag":"s-hk"},{"ruleTag":"to-jp","port":"80","outboundTag":"s-jp"}`)
	hk, jp := vlessLink(1, "1.1.1.1", "HK"), vlessLink(2, "8.8.8.8", "JP")
	wantTargets(t, "no subscription", template, []string{"direct"}, []string{"to-hk", "to-jp"})
	p := newProvider(t, "s-", hk, jp)
	wantTargets(t, "imported", template, []string{"direct", "s-hk", "s-jp"}, []string{"to-hk", "to-jp"})

	mustSwitch(t, "s-hk", false)
	wantTargets(t, "disabled", template, []string{"direct", "s-jp"}, []string{"to-jp"})

	p.fetch(t, vlessLink(2, "8.8.8.8", "Japan"), vlessLink(1, "1.1.1.1", "Hong Kong"))
	wantTargets(t, "reordered and renamed", template, []string{"direct", "s-jp"}, []string{"to-jp"})

	// The same name in the same place, but another server.
	p.fetch(t, vlessLink(2, "8.8.8.8", "Japan"), vlessLink(3, "9.9.9.9", "HK"))
	wantTargets(t, "replaced", template, []string{"direct", "s-jp", "s-hk-1"}, []string{"to-jp"})
	if _, enabled := importedItem(t, "s-hk-1"); !enabled {
		t.Fatal("another server inherited the switch")
	}

	p.fetch(t, vlessLink(3, "9.9.9.9", "HK"), vlessLink(1, "1.1.1.1", "Back"), jp)
	wantTargets(t, "returned", template, []string{"direct", "s-hk-1", "s-jp"}, []string{"to-jp"})

	mustSwitch(t, "s-hk", true)
	wantTargets(t, "enabled", template, []string{"direct", "s-hk-1", "s-hk", "s-jp"}, []string{"to-hk", "to-jp"})
	if held := p.reload(t).HeldItems; held != "" {
		t.Fatalf("an enabled item left %q behind", held)
	}
}

func TestSubscriptionSwitchIsScopedToItsSubscription(t *testing.T) {
	initDisabledOutboundsDB(t)
	template := templateWithRules("")
	link := vlessLink(1, "1.1.1.1", "HK")
	first, second := newProvider(t, "a-", link), newProvider(t, "b-", link)
	if err := (&OutboundSubscriptionService{}).Update(second.sub.Id, "", second.sub.Url, "b-", "", true, 600, true, true, false); err != nil {
		t.Fatal(err)
	}
	wantTargets(t, "both", template, []string{"b-hk", "direct", "a-hk"}, nil)
	mustSwitch(t, "a-hk", false)
	wantTargets(t, "only the first", template, []string{"b-hk", "direct"}, nil)

	if err := (&OutboundSubscriptionService{}).Update(first.sub.Id, "", first.sub.Url, "c-", "", true, 600, true, false, false); err != nil {
		t.Fatal(err)
	}
	wantTargets(t, "prefix edited", templateWithRules(`{"ruleTag":"moved","outboundTag":"c-hk"}`), []string{"b-hk", "direct"}, nil)
	first.fetch(t)
	wantTargets(t, "edited, then dropped", templateWithRules(`{"ruleTag":"moved","outboundTag":"c-hk"}`), []string{"b-hk", "direct"}, nil)
}

func TestAmbiguousSubscriptionItemCannotBeDisabled(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	link := vlessLink(1, "1.1.1.1", "HK")
	p := newProvider(t, "s-", link, vlessLink(1, "1.1.1.1", "Copy"))
	for _, tag := range []string{"s-hk", "s-copy"} {
		item, _ := importedItem(t, tag)
		if item.Issue != itemRepeated {
			t.Errorf("%s: issue = %q, want %q", tag, item.Issue, itemRepeated)
		}
		if err := switchItem(t, item, false); err == nil || !strings.Contains(err.Error(), "lists the same server more than once") {
			t.Errorf("%s: disabling a repeated link = %v, want a refusal", tag, err)
		}
	}

	p.fetch(t, link)
	mustSwitch(t, "s-hk", false)
	p.fetch(t, vlessLink(1, "1.1.1.1", "Copy"), link)
	wantTargets(t, "repeated after it was disabled", templateWithRules(""), []string{"direct"}, nil)
	mustSwitch(t, "s-hk", true)
	wantTargets(t, "every copy enabled", templateWithRules(""), []string{"direct", "s-hk", "s-hk-1"}, nil)

	if err := database.GetDB().Model(p.sub).Update("link_identities", nil).Error; err != nil {
		t.Fatal(err)
	}
	item, _ := importedItem(t, "s-hk")
	if item.Issue != itemUnknown || item.Key != "" {
		t.Errorf("item without a stored identity = %+v", item)
	}
	if err := switchItem(t, item, false); err == nil || !strings.Contains(err.Error(), "does not list this outbound any more") {
		t.Errorf("disabling an item without an identity = %v, want a refusal", err)
	}
}

func TestSubscriptionSwitchWorksOnARowFromAnOlderRelease(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	link := vlessLink(1, "1.1.1.1", "HK")
	p := newProvider(t, "s-", link)
	if err := database.GetDB().Model(p.sub).Update("held_items", nil).Error; err != nil {
		t.Fatal(err)
	}
	p.fetch(t, link, vlessLink(2, "8.8.8.8", "JP"))
	if err := database.GetDB().Model(p.sub).Update("held_items", nil).Error; err != nil {
		t.Fatal(err)
	}
	mustSwitch(t, "s-hk", false)
	if _, enabled := importedItem(t, "s-hk"); enabled {
		t.Fatal("the switch was not stored")
	}
}

func TestRefusedSaveStoresNeitherTemplateNorSwitch(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, `{"tag":"pool","selector":["s-"]}`)
	newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
	item, _ := importedItem(t, "s-hk")
	off := []SubscriptionSwitch{{item.SubscriptionId, item.Key, false}}
	stored, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(stored, `"tag":"direct"`, `"tag":"renamed"`, 1)
	for _, pin := range []string{"s-hk", "pool"} {
		if err := (&SettingService{}).SetPanelOutbound(pin); err != nil {
			t.Fatal(err)
		}
		err := (&XraySettingService{}).SaveXraySettingWithSwitches(changed, off)
		if want := fmt.Sprintf(`leaves %q unavailable, but it carries the panel's own traffic`, pin); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("save = %v, want it to contain %q", err, want)
		}
		if _, enabled := importedItem(t, "s-hk"); !enabled {
			t.Fatal("the refused save stored the switch")
		}
		if now, _ := (&SettingService{}).GetXrayConfigTemplate(); now != stored {
			t.Fatal("the refused save stored the template")
		}
	}
	if err := (&SettingService{}).SetPanelOutbound(""); err != nil {
		t.Fatal(err)
	}
	if err := (&XraySettingService{}).SaveXraySettingWithSwitches(changed, off); err != nil {
		t.Fatal(err)
	}
	now, err := (&SettingService{}).GetXrayConfigTemplate()
	if _, enabled := importedItem(t, "s-hk"); err != nil || enabled || !strings.Contains(now, `"renamed"`) {
		t.Fatalf("the accepted save is incomplete: enabled = %t, template = %s, %v", enabled, now, err)
	}
}

func TestLastRunningOutboundOfASubscriptionIsProtected(t *testing.T) {
	initDisabledOutboundsDB(t)
	const off = `{"outbounds":[{"protocol":"freedom","tag":"direct","enabled":false}],"routing":{"rules":[]}}`
	p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
	if err := (&XraySettingService{}).SaveXraySetting(off); err != nil {
		t.Fatalf("the subscription still serves: %v", err)
	}
	item, _ := importedItem(t, "s-hk")
	if err := switchItem(t, item, false); err == nil || !strings.Contains(err.Error(), "at least one outbound must stay enabled") {
		t.Errorf("disabling the last outbound = %v, want a refusal", err)
	}
	if err := (&OutboundSubscriptionService{}).Delete(p.sub.Id); err == nil || !strings.Contains(err.Error(), "at least one outbound must stay enabled") {
		t.Errorf("deleting the last outbound = %v, want a refusal", err)
	}
	p.links = nil
	if _, err := (&OutboundSubscriptionService{}).Refresh(p.sub.Id); err == nil || !strings.Contains(err.Error(), "at least one outbound must stay enabled") {
		t.Errorf("a refresh that drops the last outbound = %v, want a refusal", err)
	}
	if _, enabled := importedItem(t, "s-hk"); !enabled || !strings.Contains(p.reload(t).LastError, "at least one outbound") {
		t.Errorf("enabled = %t, last error = %q; want the old list and the reason", enabled, p.reload(t).LastError)
	}
}

// Every way an imported target can go away, against every way to be pinned to it.
func TestPinToAnImportedOutboundThatGoesAwayIsNeverDialedDirectly(t *testing.T) {
	link := vlessLink(1, "1.1.1.1", "HK")
	for _, pin := range []string{"s-hk", "pool"} {
		t.Run(pin, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			target, hits := egressTarget(t)
			storeTemplate(t, directOut, `{"tag":"pool","selector":["s-"]}`)
			p := newProvider(t, "s-", link)
			if err := (&SettingService{}).SetPanelOutbound(pin); err != nil {
				t.Fatal(err)
			}
			requests := pinnedRequests(target, egressNode(t, target, pin), useEgressManager(t))
			svc := &OutboundSubscriptionService{}
			edits := map[string]func() error{
				"delete":  func() error { return svc.Delete(p.sub.Id) },
				"disable": func() error { return svc.Update(p.sub.Id, "", p.sub.Url, "s-", "", false, 600, true, false, false) },
				"prefix":  func() error { return svc.Update(p.sub.Id, "", p.sub.Url, "x-", "", true, 600, true, false, false) },
			}
			refused := func(when, consumer string) {
				t.Helper()
				for name, edit := range edits {
					if err := edit(); err == nil || !strings.Contains(err.Error(), consumer) {
						t.Errorf("%s: %s = %v, want a refusal that names %s", when, name, err, consumer)
					}
				}
			}
			refused("listed", "the panel's own traffic")

			// The panel reaches the provider through its own pin, so it could never undo this refresh.
			p.links = nil
			if _, err := svc.Refresh(p.sub.Id); err == nil || !strings.Contains(err.Error(), "the panel's own traffic") {
				t.Errorf("a refresh that cuts the panel off = %v, want a refusal", err)
			}
			if _, enabled := importedItem(t, "s-hk"); !enabled || !strings.Contains(p.reload(t).LastError, pin) {
				t.Errorf("enabled = %t, last error = %q; want the old list and the reason", enabled, p.reload(t).LastError)
			}
			if err := refuseLostEgress(pin); err != nil {
				t.Errorf("the refused refresh took the panel's egress: %v", err)
			}
			p.fetch(t, link, vlessLink(2, "8.8.8.8", "JP"))
			if sub := p.reload(t); sub.LastError != "" || !strings.Contains(sub.LinkIdentities, "s-jp") {
				t.Errorf("the provider recovered, but last error = %q", sub.LastError)
			}

			if err := (&SettingService{}).SetPanelOutbound("direct"); err != nil {
				t.Fatal(err)
			}
			delete(requests, "panel request")
			p.fetch(t)
			wantRefused(t, "left the subscription", requests, hits)
			if msg := p.reload(t).LastError; !strings.Contains(msg, pin) || !strings.Contains(msg, `node "tokyo"`) {
				t.Errorf("last error = %q, want the pin and its users", msg)
			}
			cfg, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			if !cfg.LostTargets[pin] {
				t.Errorf("lost targets = %v, want %q", cfg.LostTargets, pin)
			}
			delete(edits, "disable")
			delete(edits, "prefix")
			refused("missing", `node "tokyo"`)
			if err := svc.Update(p.sub.Id, "", p.sub.Url, "s-", "", false, 600, true, false, false); err != nil {
				t.Fatalf("switch the subscription off while its item is missing: %v", err)
			}
			(&XrayService{}).SetToNeedRestart()
			wantRefused(t, "missing, subscription off", requests, hits)
			if err := svc.Update(p.sub.Id, "", p.sub.Url, "s-", "", true, 600, true, false, false); err != nil {
				t.Fatal(err)
			}
			p.fetch(t)
			wantRefused(t, "missing for a second refresh", requests, hits)

			p.fetch(t, vlessLink(1, "1.1.1.1", "Renamed"))
			if err := refuseLostEgress(pin); err != nil {
				t.Errorf("the item is back, but its pin is refused: %v", err)
			}
			if sub := p.reload(t); sub.HeldItems != "" || sub.LastError != "" {
				t.Errorf("the item is back, but %q and %q are left", sub.HeldItems, sub.LastError)
			}

			p.fetch(t)
			if err := database.GetDB().Model(&model.Node{}).Where("1 = 1").Update("outbound_tag", "direct").Error; err != nil {
				t.Fatal(err)
			}
			p.fetch(t)
			if held := p.reload(t).HeldItems; held != "" {
				t.Errorf("nothing is pinned any more, but %q is held", held)
			}
			if err := svc.Delete(p.sub.Id); err != nil {
				t.Errorf("delete without pins: %v", err)
			}
		})
	}
}

func TestSwitchedOffNodeKeepsASubscriptionFromForgettingItsBalancer(t *testing.T) {
	initDisabledOutboundsDB(t)
	target, _ := egressTarget(t)
	storeTemplate(t, directOut, `{"tag":"pool","selector":["s-"]}`)
	p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
	node := egressNode(t, target, "pool")
	if err := (&NodeService{}).SetEnable(node.Id, false); err != nil {
		t.Fatal(err)
	}
	if err := (&OutboundSubscriptionService{}).Delete(p.sub.Id); err == nil || !strings.Contains(err.Error(), `node "tokyo"`) {
		t.Fatalf("delete = %v, want the node named: enabling it again would dial directly", err)
	}
}

func TestPinToATagThatNeverExistedKeepsWorking(t *testing.T) {
	initDisabledOutboundsDB(t)
	target, hits := egressTarget(t)
	storeTemplate(t, directOut, "")
	p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
	if err := (&SettingService{}).SetPanelOutbound("typo"); err != nil {
		t.Fatal(err)
	}
	requests := pinnedRequests(target, egressNode(t, target, "typo"), useEgressManager(t))
	p.fetch(t)
	wantArrives(t, "after a refresh", requests, hits)
	if err := (&OutboundSubscriptionService{}).Delete(p.sub.Id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	(&XrayService{}).SetToNeedRestart()
	wantArrives(t, "after the deletion", requests, hits)
}

func TestPinnedTagIsNotHandedToAnUnrelatedServer(t *testing.T) {
	awg := func(key, remark string) string {
		return "vpn://" + base64.RawURLEncoding.EncodeToString([]byte("[Interface]\nPrivateKey = "+key+
			"\nAddress = 10.8.0.2/32\n\n# "+remark+"\n[Peer]\nPublicKey = Y2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2M=\nAllowedIPs = 0.0.0.0/0\nEndpoint = 1.1.1.1:51820\n"))
	}
	tests := []struct {
		name, original, replacement string
		tags                        []string
		refused                     bool
	}{
		{name: "rotated AmneziaWG key of the same server", original: awg("YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWE=", "HK"), replacement: awg("YmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJiYmI=", "Other"), tags: []string{"s-hk"}},
		{name: "rotated credentials of the same server", replacement: vlessLink(9, "1.1.1.1", "Other"), tags: []string{"s-hk"}},
		{name: "rotated credentials in another place", replacement: vlessLink(8, "8.8.8.8", "New") + "\n" + vlessLink(9, "1.1.1.1", "Other"), tags: []string{"s-new", "s-hk"}},
		{name: "new account beside the server that stayed", replacement: vlessLink(9, "1.1.1.1", "Other") + "\n" + vlessLink(1, "1.1.1.1", "HK"), tags: []string{"s-other", "s-hk"}},
		{name: "another spelling of one of two accounts", original: vlessLink(1, "1.1.1.1", "HK") + "\n" + vlessLink(2, "1.1.1.1", "Two"), replacement: vlessLink(9, "1.1.1.1", "New") + "\n" + strings.Replace(vlessLink(1, "1.1.1.1", "HK"), "#", "&unused=1#", 1), tags: []string{"s-new", "s-hk"}},
		{name: "another protocol at the same address", replacement: "trojan://pw@1.1.1.1:443?security=tls&type=tcp#Other", tags: []string{"s-other"}, refused: true},
		{name: "another address under the same remark", replacement: vlessLink(9, "9.9.9.9", "HK"), tags: []string{"s-hk-1"}, refused: true},
		{name: "another server in the same place", replacement: vlessLink(9, "9.9.9.9", "Other"), tags: []string{"s-other"}, refused: true},
		{name: "two new accounts at the same server", replacement: vlessLink(8, "1.1.1.1", "A") + "\n" + vlessLink(9, "1.1.1.1", "B"), tags: []string{"s-a", "s-b"}, refused: true},
		{name: "one of two accounts at the same server rotated", original: vlessLink(1, "1.1.1.1", "HK") + "\n" + vlessLink(2, "1.1.1.1", "Two"), replacement: vlessLink(9, "1.1.1.1", "Three"), tags: []string{"s-three"}, refused: true},
	}
	for _, geodata := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s, geodata %t", tt.name, geodata), func(t *testing.T) {
				initDisabledOutboundsDB(t)
				storeTemplate(t, directOut, "")
				target, _ := egressTarget(t)
				p := newProvider(t, "s-", cmp.Or(tt.original, vlessLink(1, "1.1.1.1", "HK")))
				if geodata {
					template, err := (&SettingService{}).GetXrayConfigTemplate()
					if err != nil {
						t.Fatal(err)
					}
					if err := (&SettingService{}).saveSetting("xrayTemplateConfig", strings.Replace(template, "{", `{"geodata":{"outbound":"s-hk"},`, 1)); err != nil {
						t.Fatal(err)
					}
				} else {
					egressNode(t, target, "s-hk")
				}
				p.fetch(t, tt.replacement)
				wantImported(t, tt.replacement, tt.tags...)
				if lost := strings.Contains(p.reload(t).HeldItems, `"s-hk"`); lost != tt.refused {
					t.Fatalf("held = %q, want the pinned tag held: %t", p.reload(t).HeldItems, tt.refused)
				}
				if !geodata {
					if err := refuseLostEgress("s-hk"); (err != nil) != tt.refused {
						t.Fatalf("refused = %v, want %t", err, tt.refused)
					}
				}
			})
		}
	}
}

func wantImported(t *testing.T, when string, want ...string) {
	t.Helper()
	tags, err := (&OutboundSubscriptionService{}).AllActiveOutboundTags()
	if err != nil || !slices.Equal(tags, want) {
		t.Fatalf("%s: tags = %v, %v; want %v", when, tags, err, want)
	}
}

func TestMissingPinnedTagWaitsForItsOwnServer(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	hk := vlessLink(1, "1.1.1.1", "HK")
	p := newProvider(t, "s-", hk)
	target, hits := egressTarget(t)
	requests := pinnedRequests(target, egressNode(t, target, "s-hk"), useEgressManager(t))
	delete(requests, "panel request")

	p.fetch(t)
	wantRefused(t, "gone", requests, hits)
	stranger := vlessLink(9, "9.9.9.9", "HK")
	// The old address proves nothing once its server has been away.
	for _, link := range []string{stranger, vlessLink(8, "1.1.1.1", "HK")} {
		p.fetch(t, link)
		wantImported(t, "an unrelated server with the old name", "s-hk-1")
		wantRefused(t, "an unrelated server with the old name", requests, hits)
	}
	newProvider(t, "s-", vlessLink(7, "7.7.7.7", "HK"))
	wantImported(t, "another subscription", "s-hk-1", "s-hk-2")
	wantRefused(t, "another subscription", requests, hits)

	p.fetch(t, stranger, hk)
	wantImported(t, "returned", "s-hk-1", "s-hk", "s-hk-2")
	if err := refuseLostEgress("s-hk"); err != nil {
		t.Fatalf("the server is back, but its pin is refused: %v", err)
	}
	if held := p.reload(t).HeldItems; held != "" {
		t.Fatalf("held = %q, want nothing", held)
	}
}

func TestCopiesOfARepeatedServerAreHeldApart(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	hk := vlessLink(1, "1.1.1.1", "HK")
	p := newProvider(t, "s-", hk, hk)
	wantImported(t, "repeated", "s-hk", "s-hk-1")
	target, _ := egressTarget(t)
	if err := database.GetDB().Model(egressNode(t, target, "s-hk-1")).Update("name", "osaka").Error; err != nil {
		t.Fatal(err)
	}
	egressNode(t, target, "s-hk")
	want := func(when string, first, second bool) {
		t.Helper()
		if err := refuseLostEgress("s-hk"); (err != nil) != first {
			t.Errorf("%s: first copy refused = %v, want %t", when, err, first)
		}
		if err := refuseLostEgress("s-hk-1"); (err != nil) != second {
			t.Errorf("%s: second copy refused = %v, want %t", when, err, second)
		}
	}
	p.fetch(t)
	want("both gone", true, true)
	p.fetch(t, hk)
	want("listed once", false, true)
	p.fetch(t, hk, hk)
	want("listed twice again", false, false)
	wantImported(t, "listed twice again", "s-hk", "s-hk-1")
}

// A pin leaves the switch in charge: new credentials are a new server, which has its own switch.
func TestPinnedDisabledTagIsNotGivenToNewCredentials(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
	mustSwitch(t, "s-hk", false)
	target, _ := egressTarget(t)
	egressNode(t, target, "s-hk")
	p.fetch(t, vlessLink(9, "1.1.1.1", "HK"))
	if stored := p.reload(t).LastFetchedOutbounds; !strings.Contains(stored, `"tag":"s-hk-1"`) {
		t.Fatalf("stored = %s, want a tag of its own", stored)
	}
	wantImported(t, "rotated", "s-hk-1")
	if err := refuseLostEgress("s-hk"); err == nil {
		t.Fatal("the pin to the disabled outbound is not refused")
	}
}

// Geodata updates go to an outbound by tag, every other pin to the balancer of that name first.
func TestBalancerNamedLikeAnImportedOutbound(t *testing.T) {
	for _, geodata := range []bool{false, true} {
		t.Run(fmt.Sprintf("geodata %t", geodata), func(t *testing.T) {
			initDisabledOutboundsDB(t)
			storeTemplate(t, directOut, `{"tag":"s-hk","selector":["direct"]}`)
			p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
			want, held := "s-hk", 0
			if geodata {
				want, held = "s-hk-1", 1
				template, err := (&SettingService{}).GetXrayConfigTemplate()
				if err != nil {
					t.Fatal(err)
				}
				if err := (&SettingService{}).saveSetting("xrayTemplateConfig", strings.Replace(template, "{", `{"geodata":{"outbound":"s-hk"},`, 1)); err != nil {
					t.Fatal(err)
				}
			} else {
				target, _ := egressTarget(t)
				egressNode(t, target, "s-hk")
			}
			p.fetch(t, vlessLink(9, "9.9.9.9", "HK"))
			wantImported(t, "another server", want)
			if items, err := readHeldItems(p.reload(t).HeldItems); err != nil || len(items) != held {
				t.Fatalf("held = %v, %v; want %d", items, err, held)
			}
		})
	}
}

func TestStaleCopyDoesNotTakeAHeldTag(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled %t", disabled), func(t *testing.T) {
			initDisabledOutboundsDB(t)
			storeTemplate(t, directOut, "")
			p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
			if disabled {
				mustSwitch(t, "s-hk", false)
			}
			target, _ := egressTarget(t)
			egressNode(t, target, "s-hk")
			p.fetch(t)
			// Rows of different subscriptions could share a tag before tags were kept apart.
			stale := &model.OutboundSubscription{
				Url: "https://provider.example/sub", Enabled: true, Priority: -1,
				LastFetchedOutbounds: `[{"protocol":"freedom","tag":"s-hk"}]`,
			}
			if err := database.GetDB().Create(stale).Error; err != nil {
				t.Fatal(err)
			}
			(&XrayService{}).SetToNeedRestart()
			wantImported(t, "stale copy", "s-hk-1")
			if err := refuseLostEgress("s-hk"); err == nil {
				t.Fatal("the pin follows the stale copy")
			}
		})
	}
}

func TestPinMadeDuringAFetchKeepsItsServer(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
	target, _ := egressTarget(t)
	node := egressNode(t, target, "")
	pinned := false
	if err := database.GetDB().Callback().Query().After("gorm:query").Register("test:pin_after_read", func(tx *gorm.DB) {
		if tx.Statement.Table != "nodes" || pinned {
			return
		}
		pinned = true
		if err := database.GetDB().Model(node).Update("outbound_tag", "s-hk").Error; err != nil {
			t.Errorf("pin: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	p.links = []string{vlessLink(9, "9.9.9.9", "HK")}
	refresh := func() error {
		_, err := (&OutboundSubscriptionService{}).Refresh(p.sub.Id)
		return err
	}
	if err := refresh(); err == nil || !strings.Contains(err.Error(), `it gives "s-hk" to another outbound, but it carries node "tokyo"`) {
		t.Fatalf("refresh = %v, want a refusal that names the pin", err)
	}
	if sub := p.reload(t); !strings.Contains(sub.LastFetchedOutbounds, "1.1.1.1") || !strings.Contains(sub.LastError, "s-hk") {
		t.Fatalf("last error = %q; want the old list and the reason", sub.LastError)
	}
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	wantImported(t, "refreshed with the pin known", "s-hk-1")
	if err := refuseLostEgress("s-hk"); err == nil {
		t.Fatal("the pin dials directly")
	}
}

func TestHeldTagsStayBoundedByThePins(t *testing.T) {
	list := func(from, count int) []string {
		links := make([]string, count)
		for i := range links {
			links[i] = vlessLink(from+i, "8.8.8.8", fmt.Sprintf("n%d", from+i))
		}
		return links
	}
	hk, off := vlessLink(1, "1.1.1.1", "HK"), vlessLink(2, "2.2.2.2", "Off")
	const chain = `,{"protocol":"freedom","tag":"exit","streamSettings":{"sockopt":{"dialerProxy":"s-hk"}}}`
	tests := []struct {
		pin, balancers string
		size           int
		held           []string
	}{
		{pin: "s-hk", size: 2000, held: []string{"s-hk"}},
		{pin: "exit", size: 50, held: []string{"s-hk"}},
		{pin: "pool", size: 50, balancers: `{"tag":"pool","selector":["exit"]}`, held: []string{"s-hk"}},
		{pin: "pool", size: 50, balancers: `{"tag":"pool","selector":["none"],"fallbackTag":"s-hk"}`, held: []string{"s-hk"}},
	}
	for _, tt := range tests {
		t.Run(tt.pin+tt.balancers, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			storeTemplate(t, directOut+chain, tt.balancers)
			p := newProvider(t, "s-", append(list(100, tt.size-2), hk, off)...)
			mustSwitch(t, "s-off", false)
			target, _ := egressTarget(t)
			node := egressNode(t, target, tt.pin)
			want := func(when string, missing []string) {
				t.Helper()
				held, err := readHeldItems(p.reload(t).HeldItems)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, item := range held {
					if !item.Disabled {
						got = append(got, item.Tag)
					} else if item.Tag != "s-off" {
						t.Errorf("%s: %q is disabled", when, item.Tag)
					}
				}
				if !slices.Equal(got, missing) || len(held) != len(missing)+1 {
					t.Fatalf("%s: held = %v with %d entries, want %v and the disabled one", when, got, len(held), missing)
				}
			}
			for cycle := range 3 {
				p.fetch(t, list(10_000*(cycle+1), tt.size-2)...)
				want("other servers", tt.held)
				p.fetch(t)
				want("empty list", tt.held)
				if err := refuseLostEgress(tt.pin); err == nil {
					t.Fatal("the pin dials directly")
				}
			}
			if err := database.GetDB().Model(node).Update("outbound_tag", "direct").Error; err != nil {
				t.Fatal(err)
			}
			p.fetch(t)
			want("pin moved", nil)
		})
	}
}

// One witness is enough to refuse an emptied balancer, whichever subscription emptied it.
func TestEmptiedBalancerHoldsOneWitness(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, `{"tag":"pool","selector":["a-","b-"]}`)
	a := newProvider(t, "a-", vlessLink(1, "1.1.1.1", "One"), vlessLink(2, "1.1.1.1", "Two"))
	b := newProvider(t, "b-", vlessLink(3, "3.3.3.3", "One"), vlessLink(4, "3.3.3.3", "Two"))
	target, _ := egressTarget(t)
	egressNode(t, target, "pool")
	want := func(when string, refused bool, heldA, heldB int) {
		t.Helper()
		if err := refuseLostEgress("pool"); (err != nil) != refused {
			t.Errorf("%s: refused = %v, want %t", when, err, refused)
		}
		for name, p := range map[string]struct {
			*provider
			held int
		}{"a": {a, heldA}, "b": {b, heldB}} {
			if held, err := readHeldItems(p.reload(t).HeldItems); err != nil || len(held) != p.held {
				t.Errorf("%s: %s holds %v, %v; want %d", when, name, held, err, p.held)
			}
		}
	}
	a.fetch(t)
	want("one subscription empty", false, 0, 0)
	b.fetch(t)
	want("both empty", true, 0, 1)
	for range 8 {
		b.fetch(t)
		want("still empty", true, 0, 1)
		if held := b.reload(t).HeldItems; !strings.Contains(held, `"b-one"`) {
			t.Fatalf("held = %s, want the same witness every time", held)
		}
	}
	a.fetch(t, vlessLink(5, "5.5.5.5", "New"))
	want("a new member", false, 0, 1)
	b.fetch(t)
	want("cleaned", false, 0, 0)
}

func TestImportedTagWithTheLoopbackPrefixCanBeDisabled(t *testing.T) {
	initDisabledOutboundsDB(t)
	template := templateWithRules(`{"ruleTag":"to-hk","outboundTag":"_bl_-hk"}`)
	storeTemplate(t, directOut, "")
	link := vlessLink(1, "1.1.1.1", "HK")
	p := newProvider(t, "_bl_", link)
	wantTargets(t, "enabled", template, []string{"direct", "_bl_-hk"}, []string{"to-hk"})
	storeTemplate(t, directOut, "")
	mustSwitch(t, "_bl_-hk", false)
	wantTargets(t, "disabled", template, []string{"direct"}, nil)
	if err := refuseLostEgress("_bl_-hk"); err == nil {
		t.Fatal("a pin to the disabled outbound is not refused")
	}
	p.fetch(t, link)
	wantTargets(t, "refreshed", template, []string{"direct"}, nil)
	storeTemplate(t, directOut, "")
	mustSwitch(t, "_bl_-hk", true)
	const off = `{"outbounds":[{"protocol":"freedom","tag":"direct","enabled":false}],"routing":{"rules":[]}}`
	if err := (&XraySettingService{}).SaveXraySetting(off); err != nil {
		t.Fatal(err)
	}
	item, _ := importedItem(t, "_bl_-hk")
	if err := switchItem(t, item, false); err == nil || !strings.Contains(err.Error(), "at least one outbound must stay enabled") {
		t.Fatalf("disabling the last outbound = %v, want a refusal", err)
	}
}

func TestSwitchMadeDuringAFetchWins(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	link := vlessLink(1, "1.1.1.1", "HK")
	p := newProvider(t, "s-", link)
	stale := p.reload(t)
	mustSwitch(t, "s-hk", false)
	p.links = []string{link, vlessLink(2, "8.8.8.8", "JP")}
	if _, _, err := (&OutboundSubscriptionService{}).fetchAndStore(stale); err == nil || !strings.Contains(err.Error(), "concurrently") {
		t.Fatalf("a fetch older than the switch = %v, want a refusal", err)
	}
	if _, enabled := importedItem(t, "s-hk"); enabled {
		t.Fatal("the fetch undid the switch")
	}
}

func TestSwitchMadeDuringAPrefixEditWins(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"))
	item, _ := importedItem(t, "s-hk")
	switched := false
	if err := database.GetDB().Callback().Query().After("gorm:query").Register("test:switch_after_read", func(tx *gorm.DB) {
		if tx.Statement.Table != "outbound_subscriptions" || switched {
			return
		}
		switched = true
		if err := switchItem(t, item, false); err != nil {
			t.Errorf("switch: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	svc := &OutboundSubscriptionService{}
	edit := func() error { return svc.Update(p.sub.Id, "", p.sub.Url, "x-", "", true, 600, true, false, false) }
	if err := edit(); err == nil || !strings.Contains(err.Error(), "changed meanwhile") {
		t.Fatalf("an edit older than the switch = %v, want a refusal", err)
	}
	if err := edit(); err != nil {
		t.Fatal(err)
	}
	if _, enabled := importedItem(t, "x-hk"); enabled {
		t.Fatal("the edit undid the switch")
	}
}

func TestHeldItemEndsThoughAnUnrelatedPinIsLost(t *testing.T) {
	initDisabledOutboundsDB(t)
	target, _ := egressTarget(t)
	storeTemplate(t, directOut+","+proxyOff, "")
	jp := vlessLink(2, "8.8.8.8", "JP")
	p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"), jp)
	mustSwitch(t, "s-jp", false)
	unrelated := egressNode(t, target, "proxy")
	if err := database.GetDB().Model(unrelated).Updates(map[string]any{"name": "osaka", "enable": false}).Error; err != nil {
		t.Fatal(err)
	}
	pinned := egressNode(t, target, "s-hk")
	p.fetch(t, jp)
	if _, enabled := importedItem(t, "s-jp"); enabled {
		t.Error("holding the missing item forgot the disabled one")
	}
	if msg := p.reload(t).LastError; !strings.Contains(msg, `node "tokyo"`) || strings.Contains(msg, `node "osaka"`) {
		t.Errorf("last error = %q, want only the node this subscription served", msg)
	}
	if err := database.GetDB().Model(pinned).Update("outbound_tag", "direct").Error; err != nil {
		t.Fatal(err)
	}
	p.fetch(t, jp)
	if sub := p.reload(t); strings.Contains(sub.HeldItems, "s-hk") || sub.LastError != "" {
		t.Errorf("held = %q, last error = %q; want neither for s-hk once its pin moved", sub.HeldItems, sub.LastError)
	}
}

func TestDisabledItemThatLeftTheListCanBeEnabled(t *testing.T) {
	initDisabledOutboundsDB(t)
	template := templateWithRules(`{"ruleTag":"to-hk","outboundTag":"s-hk"}`)
	storeTemplate(t, directOut, "")
	jp := vlessLink(2, "8.8.8.8", "JP")
	p := newProvider(t, "s-", vlessLink(1, "1.1.1.1", "HK"), jp)
	mustSwitch(t, "s-hk", false)
	p.fetch(t, jp)
	panel, err := (&OutboundSubscriptionService{}).PanelOutbounds()
	if err != nil || len(panel.Unlisted) != 1 || panel.Unlisted[0].Tag != "s-hk" {
		t.Fatalf("unlisted = %+v, %v; want s-hk", panel.Unlisted, err)
	}
	wantTargets(t, "held", template, []string{"direct", "s-jp"}, nil)
	storeTemplate(t, directOut, "")
	if err := switchItem(t, panel.Unlisted[0].SubscriptionItem, true); err != nil {
		t.Fatal(err)
	}
	wantTargets(t, "released", template, []string{"direct", "s-jp"}, []string{"to-hk"})
	p.fetch(t, vlessLink(3, "9.9.9.9", "HK"), jp)
	wantTargets(t, "tag free again", template, []string{"direct", "s-hk", "s-jp"}, []string{"to-hk"})
}

func TestPanelOutboundsKeepItemsBesideTheirOutbounds(t *testing.T) {
	initDisabledOutboundsDB(t)
	storeTemplate(t, directOut, "")
	hk, jp := vlessLink(1, "1.1.1.1", "HK"), vlessLink(2, "8.8.8.8", "JP")
	last := newProvider(t, "a-", hk, jp)
	first := newProvider(t, "b-", jp)
	if err := database.GetDB().Model(first.sub).Update("prepend", true).Error; err != nil {
		t.Fatal(err)
	}
	mustSwitch(t, "a-hk", false)
	last.fetch(t, jp)
	panel, err := (&OutboundSubscriptionService{}).PanelOutbounds()
	if err != nil {
		t.Fatal(err)
	}
	var tags []string
	for _, ob := range panel.Outbounds {
		tags = append(tags, stringField(ob, "tag"))
	}
	if !slices.Equal(tags, []string{"b-jp", "a-jp"}) || panel.Prepended != 1 {
		t.Fatalf("tags = %v, prepended = %d", tags, panel.Prepended)
	}
	items := panel.Items
	if items[0].SubscriptionId != first.sub.Id || items[1].SubscriptionId != last.sub.Id || items[0].Key != items[1].Key {
		t.Fatalf("items = %+v, want the same link in both subscriptions, in order", items)
	}
	encoded, err := json.Marshal(items)
	if err != nil || strings.Contains(string(encoded), "00000000-0000-4000") {
		t.Fatalf("items = %s, %v; they must not carry the credentials", encoded, err)
	}
}

// The imported server sends everything to a destination of its own, so a direct dial shows in the other.
func TestImportedEgressAcrossRefreshAndSwitchOnARealCore(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray built from go.mod's xray-core")
	}
	initDisabledOutboundsDB(t)
	binDir := t.TempDir()
	if err := os.Symlink(bin, filepath.Join(binDir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_BIN_FOLDER", binDir)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	service := &XrayService{}
	t.Cleanup(func() { _ = service.StopXray() })
	direct, directHits := egressTarget(t)
	var p *provider
	var importedHits atomic.Int64
	imported := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		importedHits.Add(1)
		// Once pinned, the panel also fetches the subscription from here.
		_, _ = io.WriteString(w, strings.Join(p.links, "\n"))
	}))
	t.Cleanup(imported.Close)

	var otherHits atomic.Int64
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	otherPort := other.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			conn, err := other.Accept()
			if err != nil {
				return
			}
			otherHits.Add(1)
			_ = conn.Close()
		}
	}()

	serverPort := freeLoopbackPort(t)
	storeTemplateOnPort(t, freeLoopbackPort(t), directOut+
		`,{"protocol":"freedom","tag":"exit","settings":{"redirect":"`+strings.TrimPrefix(imported.URL, "http://")+`","finalRules":[{"action":"allow"}]}}`, `{"tag":"pool","selector":["s-"]}`)
	template, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	template = strings.Replace(template, `"inbounds":[`, fmt.Sprintf(`"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"shadowsocks","tag":"provider","settings":{"method":"aes-256-gcm","password":"pw","network":"tcp"}},`, serverPort), 1)
	template = strings.Replace(template, `"rules":[`, `"rules":[{"type":"field","inboundTag":["provider"],"outboundTag":"exit"},`, 1)
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}
	link := "ss://" + base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:pw")) + fmt.Sprintf("@127.0.0.1:%d#HK", serverPort)
	p = newProvider(t, "s-", link)
	apply := func(when string) {
		t.Helper()
		if err := service.RestartXray(true); err != nil {
			t.Fatalf("%s: restart xray: %v", when, err)
		}
	}
	arrives := func(when string) {
		t.Helper()
		importedHits.Store(0)
		waitForBridge(t, direct)
		if importedHits.Load() == 0 || directHits.Load() != 0 {
			t.Fatalf("%s: imported server %d, direct %d; want only the imported server", when, importedHits.Load(), directHits.Load())
		}
	}
	for _, pin := range []string{"s-hk", "pool"} {
		if err := (&SettingService{}).SetPanelOutbound(pin); err != nil {
			t.Fatal(err)
		}
		apply("pinned to " + pin)
		arrives("pinned to " + pin)

		sub := p.reload(t)
		p.links = nil
		if _, err := (&OutboundSubscriptionService{}).Refresh(p.sub.Id); err == nil || !strings.Contains(err.Error(), "the panel's own traffic") {
			t.Fatalf("%s: a refresh through the imported server that drops it = %v, want a refusal", pin, err)
		}
		apply("refresh refused")
		arrives("refresh refused, pinned to " + pin)

		// Only a node was pinned when the item left; the panel is moved to the missing tag afterwards.
		if err := (&SettingService{}).SetPanelOutbound(""); err != nil {
			t.Fatal(err)
		}
		node := egressNode(t, direct, pin)
		if _, err := (&OutboundSubscriptionService{}).Refresh(p.sub.Id); err != nil {
			t.Fatalf("%s: refresh: %v", pin, err)
		}
		if err := (&SettingService{}).SetPanelOutbound(pin); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Delete(node).Error; err != nil {
			t.Fatal(err)
		}
		service.SetToNeedRestart()
		get := func(when string) {
			t.Helper()
			resp, err := (&SettingService{}).NewProxiedHTTPClient(2 * time.Second).Get(direct)
			if err == nil {
				_ = resp.Body.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "refused") || directHits.Load() != 0 {
				t.Fatalf("%s: %s = %v, %d direct requests; want a refusal", pin, when, err, directHits.Load())
			}
		}
		get("item gone, not applied")
		apply("item gone")
		get("item gone and applied")
		p.links = []string{strings.Replace(link, fmt.Sprintf(":%d#", serverPort), fmt.Sprintf(":%d#", otherPort), 1)}
		// The panel cannot fetch through the missing server, so its pin moves for the refresh alone.
		if err := (&SettingService{}).SetPanelOutbound(""); err != nil {
			t.Fatal(err)
		}
		node = egressNode(t, direct, pin)
		if _, err := (&OutboundSubscriptionService{}).Refresh(p.sub.Id); err != nil {
			t.Fatalf("%s: refresh: %v", pin, err)
		}
		if err := (&SettingService{}).SetPanelOutbound(pin); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Delete(node).Error; err != nil {
			t.Fatal(err)
		}
		service.SetToNeedRestart()
		if pin == "s-hk" {
			get("another server with the old name, not applied")
			apply("another server with the old name")
			get("another server with the old name, applied")
			if otherHits.Load() != 0 {
				t.Fatalf("%d requests reached the other server", otherHits.Load())
			}
		}

		if err := database.GetDB().Save(sub).Error; err != nil {
			t.Fatal(err)
		}
		service.SetToNeedRestart()
		apply("item back")
		arrives("back, pinned to " + pin)
	}
}
