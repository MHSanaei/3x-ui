package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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

// A pin can meet a disabled outbound after the save that disabled it, for example when a node is
// enabled later. The panel must reach a closed bridge then, never the direct connection.
func TestPinToDisabledOutboundIsClosed(t *testing.T) {
	const direct = `{"protocol":"freedom","tag":"direct"}`
	const proxyOff = `{"protocol":"freedom","tag":"proxy","enabled":false}`
	tests := []struct {
		name     string
		template string
		pin      string
	}{
		{"disabled outbound", `{"outbounds":[` + direct + `,` + proxyOff + `],"routing":{"rules":[]}}`, "proxy"},
		{
			"outbound chained through it",
			`{"outbounds":[` + direct + `,` + proxyOff + `,{"protocol":"freedom","tag":"exit","streamSettings":{"sockopt":{"dialerProxy":"proxy"}}}],"routing":{"rules":[]}}`,
			"exit",
		},
		{
			"balancer sharing its tag with a running outbound",
			`{"outbounds":[` + direct + `,` + proxyOff + `],"routing":{"rules":[],"balancers":[{"tag":"direct","selector":["proxy"]}]}}`,
			"direct",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initDisabledOutboundsDB(t)
			settings := &SettingService{}
			if err := settings.saveSetting("xrayTemplateConfig", tt.template); err != nil {
				t.Fatalf("store template: %v", err)
			}
			if err := settings.SetPanelOutbound(tt.pin); err != nil {
				t.Fatalf("pin panel: %v", err)
			}
			node := &model.Node{Name: "tokyo", Address: "node.example", Port: 2053, OutboundTag: tt.pin}
			if err := database.GetDB().Create(node).Error; err != nil {
				t.Fatalf("create node: %v", err)
			}
			if err := (&NodeService{}).SetEnable(node.Id, true); err != nil {
				t.Fatalf("enable node: %v", err)
			}
			cfg, err := (&XrayService{}).GetRedactedXrayConfig()
			if err != nil {
				t.Fatalf("GetRedactedXrayConfig: %v", err)
			}
			for _, bridge := range []string{PanelEgressInboundTag, NodeEgressInboundTag(node.Id)} {
				if !slices.ContainsFunc(cfg.InboundConfigs, func(in xray.InboundConfig) bool { return in.Tag == bridge }) {
					t.Fatalf("no %q bridge, so the panel would dial directly", bridge)
				}
				if got := bridgeTarget(t, cfg, bridge); got != closedEgressTag {
					t.Errorf("%q routes to %q, want the closed target %q", bridge, got, closedEgressTag)
				}
			}
			if outboundTagExists(cfg.OutboundConfigs, closedEgressTag) {
				t.Errorf("%q exists, so the bridges are not closed", closedEgressTag)
			}
		})
	}
}

func bridgeTarget(t *testing.T, cfg *xray.Config, bridge string) string {
	t.Helper()
	var routing struct {
		Rules []struct {
			InboundTag  []string `json:"inboundTag"`
			OutboundTag string   `json:"outboundTag"`
			BalancerTag string   `json:"balancerTag"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
		t.Fatalf("parse routing: %v", err)
	}
	for _, rule := range routing.Rules {
		if slices.Contains(rule.InboundTag, bridge) {
			return rule.OutboundTag + rule.BalancerTag
		}
	}
	t.Fatalf("no rule for bridge %q", bridge)
	return ""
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
