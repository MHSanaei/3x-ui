package service

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func initDisabledOutboundsDB(t *testing.T) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	for _, rows := range []any{&model.MasterRouting{}, &model.Node{}, &model.Inbound{}, &model.OutboundSubscription{}} {
		if err := db.Where("1 = 1").Delete(rows).Error; err != nil {
			t.Fatalf("clear %T: %v", rows, err)
		}
	}
	if err := db.Where("key IN ?", []string{"xrayTemplateConfig", "panelOutbound"}).Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("reset settings: %v", err)
	}
	InvalidateSettingsCache()
}

type builtTargets struct {
	outbounds []string
	rules     []string
	balancers []string
	raw       string
}

// buildTargets stores the template and returns the tags the generated core config still routes to.
func buildTargets(t *testing.T, template string) builtTargets {
	t.Helper()
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatalf("store template: %v", err)
	}
	cfg, err := (&XrayService{}).GetRedactedXrayConfig()
	if err != nil {
		t.Fatalf("build xray config: %v", err)
	}
	var outbounds []struct {
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
		t.Fatalf("parse outbounds: %v", err)
	}
	var routing struct {
		Rules []struct {
			RuleTag string `json:"ruleTag"`
		} `json:"rules"`
		Balancers []struct {
			Tag string `json:"tag"`
		} `json:"balancers"`
	}
	if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
		t.Fatalf("parse routing: %v", err)
	}
	built := builtTargets{raw: string(cfg.OutboundConfigs)}
	for _, ob := range outbounds {
		built.outbounds = append(built.outbounds, ob.Tag)
	}
	for _, rule := range routing.Rules {
		built.rules = append(built.rules, rule.RuleTag)
	}
	for _, balancer := range routing.Balancers {
		built.balancers = append(built.balancers, balancer.Tag)
	}
	return built
}

func TestDisabledOutboundLeavesTheGeneratedConfig(t *testing.T) {
	const direct = `{"protocol":"freedom","tag":"direct"}`
	tests := []struct {
		name      string
		outbounds string
		routing   string
		want      builtTargets
	}{
		{
			name:      "its rule goes, the next rule for the same traffic stays",
			outbounds: direct + `,{"protocol":"freedom","tag":"proxy","enabled":false},{"protocol":"freedom","tag":"backup","enabled":true}`,
			routing: `"rules":[{"ruleTag":"first","domain":["a.example"],"outboundTag":"proxy"},
				{"ruleTag":"next","domain":["a.example"],"outboundTag":"backup"}]`,
			want: builtTargets{outbounds: []string{"direct", "backup"}, rules: []string{"next"}},
		},
		{
			name: "a chain through it goes with it, however deep, instead of dialing direct",
			outbounds: direct + `,{"protocol":"freedom","tag":"hop","enabled":false},
				{"protocol":"freedom","tag":"mid","streamSettings":{"sockopt":{"dialerProxy":"hop"}}},
				{"protocol":"freedom","tag":"end","streamSettings":{"xhttpSettings":{"downloadSettings":{"sockopt":{"dialerProxy":"mid"}}}}}`,
			routing: `"rules":[{"ruleTag":"chained","port":"443","outboundTag":"end"},{"ruleTag":"kept","port":"80","outboundTag":"direct"}]`,
			want:    builtTargets{outbounds: []string{"direct"}, rules: []string{"kept"}},
		},
		{
			name:      "a balancer keeps the members it has left",
			outbounds: direct + `,{"protocol":"freedom","tag":"eu-1","enabled":false},{"protocol":"freedom","tag":"eu-2"}`,
			routing: `"balancers":[{"tag":"eu","selector":["eu-"]}],
				"rules":[{"ruleTag":"balanced","port":"443","balancerTag":"eu"}]`,
			want: builtTargets{outbounds: []string{"direct", "eu-2"}, rules: []string{"balanced"}, balancers: []string{"eu"}},
		},
		{
			name:      "a balancer with no member left goes, or the core would route its traffic to the default outbound",
			outbounds: direct + `,{"protocol":"freedom","tag":"eu-1","enabled":false}`,
			routing: `"balancers":[{"tag":"eu","selector":["eu-"]}],
				"rules":[{"ruleTag":"balanced","port":"443","balancerTag":"eu"},{"ruleTag":"kept","port":"80","outboundTag":"direct"}]`,
			want: builtTargets{outbounds: []string{"direct"}, rules: []string{"kept"}},
		},
		{
			name:      "an emptied balancer survives on a live fallback",
			outbounds: direct + `,{"protocol":"freedom","tag":"eu-1","enabled":false},{"protocol":"freedom","tag":"spare"}`,
			routing: `"balancers":[{"tag":"eu","selector":["eu-1"],"fallbackTag":"spare"}],
				"rules":[{"ruleTag":"balanced","port":"443","balancerTag":"eu"}]`,
			want: builtTargets{outbounds: []string{"direct", "spare"}, rules: []string{"balanced"}, balancers: []string{"eu"}},
		},
		{
			name: "a loopback fallback dies with the balancer behind it",
			outbounds: direct + `,{"protocol":"freedom","tag":"eu-1","enabled":false},{"protocol":"freedom","tag":"us-1","enabled":false},
				{"protocol":"loopback","tag":"_bl_us","settings":{"inboundTag":"_bl_us"}}`,
			routing: `"balancers":[{"tag":"eu","selector":["eu-1"],"fallbackTag":"_bl_us"},{"tag":"us","selector":["us-1"]}],
				"rules":[{"ruleTag":"loop","inboundTag":["_bl_us"],"balancerTag":"us"},{"ruleTag":"balanced","port":"443","balancerTag":"eu"},
					{"ruleTag":"kept","port":"80","outboundTag":"direct"}]`,
			want: builtTargets{outbounds: []string{"direct"}, rules: []string{"kept"}},
		},
		{
			name: "a generated loopback cannot be switched off",
			outbounds: direct + `,{"protocol":"freedom","tag":"us-1"},
				{"protocol":"loopback","tag":"_bl_us","enabled":false,"settings":{"inboundTag":"_bl_us"}}`,
			routing: `"balancers":[{"tag":"us","selector":["us-1"]}],"rules":[{"ruleTag":"loop","inboundTag":["_bl_us"],"balancerTag":"us"}]`,
			want:    builtTargets{outbounds: []string{"direct", "us-1", "_bl_us"}, rules: []string{"loop"}, balancers: []string{"us"}},
		},
		{
			name:      "the next enabled outbound becomes the default",
			outbounds: `{"protocol":"freedom","tag":"proxy","enabled":false},{"protocol":"blackhole","tag":"blocked"},` + direct,
			routing:   `"rules":[{"ruleTag":"kept","port":"80","outboundTag":"direct"}]`,
			want:      builtTargets{outbounds: []string{"blocked", "direct"}, rules: []string{"kept"}},
		},
		{
			name:      "an amneziawg outbound is dropped before it is bridged",
			outbounds: direct + `,{"protocol":"amneziawg","tag":"awg","enabled":false,"settings":{}}`,
			routing:   `"rules":[{"ruleTag":"awg","port":"443","outboundTag":"awg"}]`,
			want:      builtTargets{outbounds: []string{"direct"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			got := buildTargets(t, `{"outbounds":[`+tt.outbounds+`],"routing":{`+tt.routing+`}}`)
			if !slices.Equal(got.outbounds, tt.want.outbounds) {
				t.Errorf("outbounds = %v, want %v", got.outbounds, tt.want.outbounds)
			}
			if !slices.Equal(got.rules, tt.want.rules) {
				t.Errorf("rules = %v, want %v", got.rules, tt.want.rules)
			}
			if !slices.Equal(got.balancers, tt.want.balancers) {
				t.Errorf("balancers = %v, want %v", got.balancers, tt.want.balancers)
			}
			if strings.Contains(got.raw, `"enabled"`) {
				t.Errorf("the panel-only key reached the core: %s", got.raw)
			}
		})
	}
}

func TestDisabledOutboundTagIsNotTakenOverBySubscription(t *testing.T) {
	initDisabledOutboundsDB(t)
	sub := &model.OutboundSubscription{Url: "https://sub.example", Enabled: true, LastFetchedOutbounds: `[{"protocol":"freedom","tag":"proxy"},{"protocol":"freedom","tag":"sub-2","streamSettings":{"sockopt":{"dialerProxy":"proxy"}}}]`}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	got := buildTargets(t, `{"outbounds":[{"protocol":"freedom","tag":"direct"},{"protocol":"freedom","tag":"proxy","enabled":false}],
		"routing":{"rules":[{"ruleTag":"proxied","port":"443","outboundTag":"proxy"}]}}`)
	if want := []string{"direct", "proxy-1"}; !slices.Equal(got.outbounds, want) {
		t.Errorf("outbounds = %v, want %v", got.outbounds, want)
	}
	if len(got.rules) != 0 {
		t.Errorf("rules = %v, want none: the rule names the disabled outbound, not the subscription's", got.rules)
	}
}

func TestBalancerWithReverseMemberOutlivesDisabledOutbound(t *testing.T) {
	initDisabledOutboundsDB(t)
	inbound := &model.Inbound{
		Enable: true, Port: 23451, Protocol: model.VLESS, Tag: "portal", StreamSettings: `{"network":"tcp"}`,
		Settings: `{"clients":[{"id":"6f1a3a0e-6b0f-4c59-9c0e-0a4b0b6f2f11","email":"bridge","enable":true,"reverse":{"tag":"home"}}],"decryption":"none"}`,
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	clients, err := ParseInboundSettingsClients(inbound.Settings)
	if err != nil {
		t.Fatalf("parse clients: %v", err)
	}
	if err := (&ClientService{}).SyncInbound(nil, inbound.Id, clients); err != nil {
		t.Fatalf("sync clients: %v", err)
	}
	got := buildTargets(t, `{"outbounds":[{"protocol":"freedom","tag":"direct"},{"protocol":"freedom","tag":"proxy","enabled":false}],
		"routing":{"balancers":[{"tag":"mix","selector":["proxy","home"]}],"rules":[{"ruleTag":"balanced","port":"443","balancerTag":"mix"}]}}`)
	if want := []string{"balanced"}; !slices.Equal(got.rules, want) {
		t.Errorf("rules = %v, want %v: the client's reverse tag is still a member", got.rules, want)
	}
}

func TestSaveRefusesUnsafeOutboundDisable(t *testing.T) {
	const (
		proxyOff = `{"protocol":"freedom","tag":"direct"},{"protocol":"freedom","tag":"proxy","enabled":false}`
		rules    = `"rules":[{"type":"field","port":"443","outboundTag":"proxy"}]`
	)
	pinPanel := func(tag string) func(*testing.T) {
		return func(t *testing.T) {
			if err := (&SettingService{}).SetPanelOutbound(tag); err != nil {
				t.Fatalf("pin panel outbound: %v", err)
			}
		}
	}
	create := func(row any) func(*testing.T) {
		return func(t *testing.T) {
			if err := database.GetDB().Create(row).Error; err != nil {
				t.Fatalf("create %T: %v", row, err)
			}
		}
	}
	tests := []struct {
		name     string
		template string
		setup    func(*testing.T)
		wantErr  string
	}{
		{name: "an unpinned outbound can be disabled", template: `{"outbounds":[` + proxyOff + `],"routing":{` + rules + `}}`},
		{
			name:     "every outbound disabled",
			template: `{"outbounds":[{"protocol":"freedom","tag":"direct","enabled":false}],"routing":{"rules":[]}}`,
			wantErr:  "at least one outbound must stay enabled",
		},
		{
			name:     "the only outbound disabled and untagged",
			template: `{"outbounds":[{"protocol":"freedom","enabled":false}],"routing":{"rules":[]}}`,
			wantErr:  "at least one outbound must stay enabled",
		},
		{
			name: "panel traffic", template: `{"outbounds":[` + proxyOff + `],"routing":{` + rules + `}}`,
			setup: pinPanel("proxy"), wantErr: `leaves "proxy" unavailable, but it carries the panel's own traffic;`,
		},
		{
			name: "panel traffic through a balancer left empty",
			template: `{"outbounds":[` + proxyOff + `],"routing":{"rules":[],
				"balancers":[{"tag":"pool","selector":["proxy"]}]}}`,
			setup: pinPanel("pool"), wantErr: `leaves "pool" unavailable, but it carries the panel's own traffic;`,
		},
		{
			name: "node traffic", template: `{"outbounds":[` + proxyOff + `],"routing":{` + rules + `}}`,
			setup:   create(&model.Node{Name: "tokyo", Address: "node.example", Port: 2053, Enable: true, OutboundTag: "proxy"}),
			wantErr: `leaves "proxy" unavailable, but it carries node "tokyo";`,
		},
		{
			name: "a node that is switched off uses nothing", template: `{"outbounds":[` + proxyOff + `],"routing":{` + rules + `}}`,
			setup: func(t *testing.T) {
				create(&model.Node{Name: "tokyo", Address: "node.example", Port: 2053, OutboundTag: "proxy"})(t)
				if err := database.GetDB().Model(&model.Node{}).Where("name = ?", "tokyo").Update("enable", false).Error; err != nil {
					t.Fatalf("switch node off: %v", err)
				}
				storeTemplate(t, directOut+","+proxyOn, "")
			},
		},
		{
			name: "mtproto traffic", template: `{"outbounds":[` + proxyOff + `],"routing":{` + rules + `}}`,
			setup: create(&model.Inbound{
				Enable: true, Port: 23452, Protocol: model.MTProto, Tag: "tg",
				Settings: `{"routeThroughXray":true,"routeXrayPort":23999,"outboundTag":"proxy"}`,
			}),
			wantErr: `leaves "proxy" unavailable, but it carries inbound "tg";`,
		},
		{
			name: "geodata downloads", template: `{"geodata":{"outbound":"proxy"},"outbounds":[` + proxyOff + `],"routing":{` + rules + `}}`,
			wantErr: `leaves "proxy" unavailable, but it carries geodata updates;`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			if tt.setup != nil {
				tt.setup(t)
			}
			err := (&XraySettingService{}).SaveXraySetting(tt.template)
			stored, readErr := (&SettingService{}).GetXrayConfigTemplate()
			if readErr != nil {
				t.Fatalf("read template: %v", readErr)
			}
			kept := strings.Contains(stored, `"enabled":false`)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("save refused: %v", err)
				}
				if !kept {
					t.Fatalf("the saved template lost the switch: %s", stored)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("save error = %v, want it to contain %q", err, tt.wantErr)
			}
			if kept {
				t.Fatalf("the refused template was stored")
			}
		})
	}
}

func TestSaveJudgesOnlyWhatItDisables(t *testing.T) {
	const outbounds = `{"protocol":"freedom","tag":"direct"},{"protocol":"freedom","tag":"proxy","enabled":false}`
	stored := `{"outbounds":[` + outbounds + `,{"protocol":"freedom","tag":"geo"}],"routing":{"rules":[]}}`
	tests := []struct {
		name     string
		template string
		wantErr  string
	}{
		{
			name:     "an unrelated edit passes with a pin already closed",
			template: `{"outbounds":[` + outbounds + `,{"protocol":"freedom","tag":"geo"}],"routing":{"rules":[{"type":"field","port":"25","outboundTag":"direct"}]}}`,
		},
		{
			name:     "a new pin to a disabled outbound is refused",
			template: `{"geodata":{"outbound":"proxy"},"outbounds":[` + outbounds + `,{"protocol":"freedom","tag":"geo"}],"routing":{"rules":[]}}`,
			wantErr:  "geodata updates",
		},
		{
			name:     "another pinned outbound is still protected",
			template: `{"outbounds":[` + outbounds + `,{"protocol":"freedom","tag":"geo","enabled":false}],"routing":{"rules":[]}}`,
			wantErr:  `leaves "geo" unavailable, but it carries node "osaka"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			if err := (&SettingService{}).saveSetting("xrayTemplateConfig", stored); err != nil {
				t.Fatalf("store template: %v", err)
			}
			nodes := []*model.Node{
				{Name: "tokyo", Address: "a.example", Port: 2053, Enable: true, OutboundTag: "proxy"},
				{Name: "osaka", Address: "b.example", Port: 2053, Enable: true, OutboundTag: "geo"},
			}
			if err := database.GetDB().Create(&nodes).Error; err != nil {
				t.Fatalf("create nodes: %v", err)
			}
			err := (&XraySettingService{}).SaveXraySetting(tt.template)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("save refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("save error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestSaveRefusesToTakeAPinnedTargetAway(t *testing.T) {
	const (
		direct  = `{"protocol":"freedom","tag":"direct"}`
		proxy   = `{"protocol":"freedom","tag":"proxy"}`
		off     = `{"protocol":"freedom","tag":"proxy","enabled":false}`
		renamed = `{"protocol":"freedom","tag":"proxy-2"}`
		pool    = `{"tag":"pool","selector":["direct"]}`
	)
	template := func(outbounds, balancers, geodata string) string {
		return fmt.Sprintf(`{"geodata":{"outbound":%q},"outbounds":[%s],"routing":{"rules":[],"balancers":[%s]}}`, geodata, outbounds, balancers)
	}
	create := func(t *testing.T, row any) {
		t.Helper()
		if err := database.GetDB().Create(row).Error; err != nil {
			t.Fatalf("create %T: %v", row, err)
		}
	}
	node := func(enable bool) func(*testing.T, string) {
		return func(t *testing.T, tag string) {
			create(t, &model.Node{Name: "tokyo", Address: "node.example", Port: 2053, Enable: true, OutboundTag: tag})
			if err := database.GetDB().Model(&model.Node{}).Where("name = ?", "tokyo").Update("enable", enable).Error; err != nil {
				t.Fatalf("set node enable: %v", err)
			}
		}
	}
	mtproto := func(enable bool) func(*testing.T, string) {
		return func(t *testing.T, tag string) {
			create(t, &model.Inbound{
				Enable: enable, Port: 23452, Protocol: model.MTProto, Tag: "tg",
				Settings: fmt.Sprintf(`{"routeThroughXray":true,"routeXrayPort":23999,"outboundTag":%q}`, tag),
			})
		}
	}
	pinPanel := func(t *testing.T, tag string) {
		if err := (&SettingService{}).SetPanelOutbound(tag); err != nil {
			t.Fatalf("pin panel: %v", err)
		}
	}
	twoSubs := []string{`[{"protocol":"freedom","tag":"exit","sendThrough":"127.0.0.1"}]`, `[{"protocol":"freedom","tag":"exit","sendThrough":"127.0.0.2"}]`}
	tests := []struct {
		name          string
		subscribed    []string
		pin           func(*testing.T, string)
		tag           string
		geodata       string
		before, after string
		balancers     string
		wantErr       string
	}{
		{name: "panel, deleted", pin: pinPanel, tag: "proxy", before: direct + "," + proxy, after: direct, wantErr: `removes "proxy", but it carries the panel's own traffic;`},
		{name: "panel, renamed", pin: pinPanel, tag: "proxy", before: direct + "," + proxy, after: direct + "," + renamed, wantErr: `removes "proxy", but it carries the panel's own traffic;`},
		{name: "panel, disabled then deleted", pin: pinPanel, tag: "proxy", before: direct + "," + off, after: direct, wantErr: `removes "proxy", but it carries the panel's own traffic;`},
		{name: "panel, deleted while another outbound is disabled", pin: pinPanel, tag: "direct", before: direct + "," + off + "," + renamed, after: off + "," + renamed, wantErr: `removes "direct", but it carries the panel's own traffic;`},
		{name: "panel, balancer deleted", pin: pinPanel, tag: "pool", before: direct, after: direct, balancers: pool, wantErr: `removes "pool", but it carries the panel's own traffic;`},
		{name: "enabled node, deleted", pin: node(true), tag: "proxy", before: direct + "," + proxy, after: direct, wantErr: `removes "proxy", but it carries node "tokyo";`},
		{name: "disabled node, disabled outbound renamed", pin: node(false), tag: "proxy", before: direct + "," + off, after: direct + "," + renamed, wantErr: `removes "proxy", but it carries node "tokyo";`},
		{name: "MTProto, deleted", pin: mtproto(true), tag: "proxy", before: direct + "," + proxy, after: direct, wantErr: `removes "proxy", but it carries inbound "tg";`},
		{name: "disabled MTProto, renamed", pin: mtproto(false), tag: "proxy", before: direct + "," + proxy, after: direct + "," + renamed, wantErr: `removes "proxy", but it carries inbound "tg";`},
		{name: "geodata, renamed", geodata: "proxy", before: direct + "," + proxy, after: direct + "," + renamed, wantErr: `removes "proxy", but it carries geodata updates;`},
		{
			name: "a subscription takes the deleted tag over", subscribed: []string{`[{"protocol":"freedom","tag":"proxy"}]`},
			pin: node(false), tag: "proxy", before: direct + "," + off, after: direct,
			wantErr: `gives "proxy" to another outbound, but it carries node "tokyo";`,
		},
		{
			name: "a new outbound takes a subscription's tag over", subscribed: twoSubs[:1],
			pin: pinPanel, tag: "exit", before: direct, after: direct + `,{"protocol":"freedom","tag":"exit"}`,
			wantErr: `gives "exit" to another outbound, but it carries the panel's own traffic;`,
		},
		{
			name: "a new outbound shifts the tag to another subscription", subscribed: twoSubs,
			pin: pinPanel, tag: "exit-1", before: direct, after: direct + `,{"protocol":"freedom","tag":"exit"}`,
			wantErr: `gives "exit-1" to another outbound, but it carries the panel's own traffic;`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			for i, outbounds := range tt.subscribed {
				create(t, &model.OutboundSubscription{Url: "https://provider.example/sub", Priority: i, Enabled: true, LastFetchedOutbounds: outbounds})
			}
			before := template(tt.before, tt.balancers, tt.geodata)
			if err := (&SettingService{}).saveSetting("xrayTemplateConfig", before); err != nil {
				t.Fatalf("store template: %v", err)
			}
			if tt.pin != nil {
				tt.pin(t, tt.tag)
			}
			save := (&XraySettingService{}).SaveXraySetting
			if err := save(template(tt.after, "", tt.geodata)); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("save error = %v, want it to contain %q", err, tt.wantErr)
			}
			if stored, err := (&SettingService{}).GetXrayConfigTemplate(); err != nil || stored != before {
				t.Fatalf("the refused save changed the stored template to %s (%v)", stored, err)
			}

			// The advice in the error has to work: with no pin left on the tag, the same change is saved.
			db := database.GetDB()
			pinPanel(t, "")
			if err := db.Model(&model.Node{}).Where("1 = 1").Update("outbound_tag", "direct").Error; err != nil {
				t.Fatalf("move node pin: %v", err)
			}
			if err := db.Model(&model.Inbound{}).Where("1 = 1").Update("settings", `{"routeThroughXray":true,"outboundTag":"direct"}`).Error; err != nil {
				t.Fatalf("move MTProto pin: %v", err)
			}
			if err := save(template(tt.after, "", "")); err != nil {
				t.Fatalf("still refused after the pin moved: %v", err)
			}
		})
	}
}

// A pin that already named nothing keeps its old behaviour and must not block unrelated edits.
func TestSaveIgnoresAPinThatAlreadyNamedNothing(t *testing.T) {
	initDisabledOutboundsDB(t)
	target, hits := egressTarget(t)
	manager := useEgressManager(t)
	storeTemplate(t, directOut+","+proxyOn, "")
	if err := (&SettingService{}).SetPanelOutbound("ghost"); err != nil {
		t.Fatalf("pin panel: %v", err)
	}
	requests := pinnedRequests(target, egressNode(t, target, "ghost"), manager)
	stored, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stored), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["outbounds"] = json.RawMessage("[" + directOut + "]")
	edited, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&XraySettingService{}).SaveXraySetting(string(edited)); err != nil {
		t.Fatalf("deleting an unpinned outbound is refused: %v", err)
	}
	wantArrives(t, "pin to a tag that never existed", requests, hits)
}

func TestRunningReverseTagsSkipsWhatTheLocalCoreDoesNotServe(t *testing.T) {
	initDisabledOutboundsDB(t)
	node := &model.Node{Name: "tokyo", Address: "a.example", Port: 2053}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	portal := func(port int, tag string, enable, clientEnable bool, nodeID *int) *model.Inbound {
		return &model.Inbound{
			Port: port, Protocol: model.VLESS, Tag: tag, Enable: enable, NodeID: nodeID,
			Settings: fmt.Sprintf(`{"clients":[{"email":%q,"enable":%t,"reverse":{"tag":%q}}]}`, tag, clientEnable, tag+"-home"),
		}
	}
	for _, inbound := range []*model.Inbound{
		portal(23461, "live", true, true, nil),
		portal(23462, "off", false, true, nil),
		portal(23463, "remote", true, true, &node.Id),
		portal(23464, "client-off", true, false, nil),
	} {
		if err := database.GetDB().Select("*").Omit("id").Create(inbound).Error; err != nil {
			t.Fatalf("create inbound: %v", err)
		}
	}
	got, err := (&InboundService{}).GetRunningReverseTags()
	if err != nil {
		t.Fatalf("GetRunningReverseTags: %v", err)
	}
	if want := []string{"live-home"}; !slices.Equal(got, want) {
		t.Fatalf("tags = %v, want %v", got, want)
	}
}

// The panel's TypeScript reads the same cases, so neither side can drift from what the core gets.
func TestSharedOutboundAvailabilityCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/outbound_availability.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name        string          `json:"name"`
		Outbounds   json.RawMessage `json:"outbounds"`
		Balancers   []any           `json:"balancers"`
		ReverseTags []string        `json:"reverseTags"`
		Prepend     []any           `json:"prepend"`
		Append      []any           `json:"append"`
		Want        struct {
			Outbounds []string `json:"outbounds"`
			Balancers []string `json:"balancers"`
			Running   []string `json:"running"`
		} `json:"want"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tt := range cases {
		t.Run(tt.Name, func(t *testing.T) {
			router, err := json.Marshal(map[string]any{"balancers": tt.Balancers})
			if err != nil {
				t.Fatal(err)
			}
			cfg := &xray.Config{OutboundConfigs: json_util.RawMessage(tt.Outbounds), RouterConfig: router}
			disabled := dropDisabledOutbounds(cfg)
			mergeSubscriptionOutbounds(cfg, tt.Prepend, tt.Append)
			gone, err := suppressUnavailableTargets(cfg, disabled, tt.ReverseTags)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Sorted(maps.Keys(gone.outbounds)); !slices.Equal(got, tt.Want.Outbounds) {
				t.Errorf("lost outbounds = %v, want %v", got, tt.Want.Outbounds)
			}
			if got := slices.Sorted(maps.Keys(gone.balancers)); !slices.Equal(got, tt.Want.Balancers) {
				t.Errorf("lost balancers = %v, want %v", got, tt.Want.Balancers)
			}
			var left []any
			if err := json.Unmarshal(cfg.OutboundConfigs, &left); err != nil {
				t.Fatal(err)
			}
			var running []string
			for _, outbound := range left {
				running = append(running, cmp.Or(stringField(outbound, "tag"), stringField(outbound, "protocol")))
			}
			if !slices.Equal(running, tt.Want.Running) {
				t.Errorf("running = %v, want %v", running, tt.Want.Running)
			}
		})
	}
}

func TestSaveProtectsNodeTrafficProbeAndItsDialer(t *testing.T) {
	const (
		proxy  = `{"protocol":"socks","tag":"edge","settings":{"servers":[{"address":"proxy.example","port":1080}]},"streamSettings":{"sockopt":{"dialerProxy":"transport"}}}`
		dialer = `{"protocol":"freedom","tag":"transport"}`
	)
	template := func(routes, balancers string) string {
		return fmt.Sprintf(`{"outbounds":[{"protocol":"freedom","tag":"direct"},%s],"routing":{"rules":[],"balancers":[%s]}}`, routes, balancers)
	}
	for _, tc := range []struct{ name, routes, balancers string }{
		{"removed", dialer, ""},
		{"renamed", strings.Replace(proxy, `"edge"`, `"new"`, 1) + "," + dialer, ""},
		{"disabled", strings.Replace(proxy, `"tag":"edge"`, `"tag":"edge","enabled":false`, 1) + "," + dialer, ""},
		{"missing dialer", proxy, ""},
		{"disabled dialer", proxy + `,{"protocol":"freedom","tag":"transport","enabled":false}`, ""},
		{"replaced with direct", dialer + `,{"protocol":"freedom","tag":"edge"}`, ""},
		{"replaced with balancer", dialer, `{"tag":"edge","selector":["direct"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			before, after := template(proxy+","+dialer, ""), template(tc.routes, tc.balancers)
			svc := &XraySettingService{}
			if err := svc.saveSetting("xrayTemplateConfig", before); err != nil {
				t.Fatal(err)
			}
			node := &model.Node{Name: "tokyo", Address: "node.example", Port: 2053, Enable: true, TrafficCheckInterval: 300, TrafficProbeTag: "edge"}
			if err := database.GetDB().Create(node).Error; err != nil {
				t.Fatal(err)
			}
			const want = `traffic check for node "tokyo" requires proxy outbound "edge"`
			if err := svc.SaveXraySetting(after); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("save error = %v, want %q", err, want)
			}
			if got, err := svc.GetXrayConfigTemplate(); err != nil || got != before {
				t.Fatalf("refused edit changed template: %s (%v)", got, err)
			}
			if err := database.GetDB().Model(node).Update("traffic_check_interval", 0).Error; err != nil {
				t.Fatal(err)
			}
			if err := svc.SaveXraySetting(after); err != nil {
				t.Fatalf("still refused after turning off the check: %v", err)
			}
		})
	}
}
