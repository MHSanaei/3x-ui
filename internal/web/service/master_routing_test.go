package service

import (
	"encoding/json"
	"errors"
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

const (
	masterA = "aaaaaaaa-0000-4000-8000-000000000001"
	masterB = "bbbbbbbb-0000-4000-8000-000000000002"
)

var directOutbound = json_util.RawMessage(`[{"protocol":"freedom","tag":"direct"}]`)

// initRoutingDB opens the test database without the routing state an earlier test left:
// on PostgreSQL every test of a package shares one schema, so nothing starts empty there.
func initRoutingDB(t *testing.T) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	for _, rows := range []any{&model.MasterRouting{}, &model.Node{}} {
		if err := db.Where("1 = 1").Delete(rows).Error; err != nil {
			t.Fatalf("clear %T: %v", rows, err)
		}
	}
	if err := db.Where("key IN ?", []string{"xrayTemplateConfig", sharedRoutingSettingKey}).Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("reset routing settings: %v", err)
	}
	InvalidateSettingsCache()
}

func coreAccepts(t *testing.T) *[][]map[string]any {
	t.Helper()
	var tested [][]map[string]any
	previous := testRoutingRulesWithCore
	testRoutingRulesWithCore = func(rules []map[string]any, _ []string) error {
		tested = append(tested, rules)
		return nil
	}
	t.Cleanup(func() { testRoutingRulesWithCore = previous })
	return &tested
}

func builtRoutingRules(t *testing.T) []map[string]any {
	t.Helper()
	cfg, err := (&XrayService{}).GetRedactedXrayConfig()
	if err != nil {
		t.Fatalf("build xray config: %v", err)
	}
	var routing struct {
		Rules []map[string]any `json:"rules"`
	}
	if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
		t.Fatalf("parse routing: %v", err)
	}
	return routing.Rules
}

func ruleSummary(rules []map[string]any) []string {
	out := make([]string, 0, len(rules))
	for _, rule := range rules {
		line, _ := json.Marshal(rule)
		out = append(out, string(line))
	}
	return out
}

func TestMasterRoutingRunsAfterTheStatsRuleAndBeforeLocalRules(t *testing.T) {
	initRoutingDB(t)
	coreAccepts(t)
	svc := &MasterRoutingService{}

	before := ruleSummary(builtRoutingRules(t))
	// A later GUID first: the merge order must not depend on arrival order.
	if _, err := svc.AcceptContext(t.Context(), masterB, []byte(`[{"type":"field","domain":["b.example"],"outboundTag":"direct"}]`)); err != nil {
		t.Fatalf("accept from B: %v", err)
	}
	hash, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"type":"field","domain":["a.example"],"outboundTag":"blocked"},{"type":"field","enabled":false,"domain":["off.example"],"outboundTag":"blocked"}]`))
	if err != nil {
		t.Fatalf("accept from A: %v", err)
	}
	wantRules, _ := ActiveSharedRoutingRules([]byte(`[{"type":"field","domain":["a.example"],"outboundTag":"blocked"}]`))
	if hash != SharedRoutingHash(wantRules) {
		t.Fatalf("hash = %q, want the hash of the one active rule", hash)
	}

	got := ruleSummary(builtRoutingRules(t))
	want := []string{
		before[0],
		`{"domain":["a.example"],"outboundTag":"blocked","type":"field"}`,
		`{"domain":["b.example"],"outboundTag":"direct","type":"field"}`,
	}
	want = append(want, before[1:]...)
	if len(got) != len(want) {
		t.Fatalf("rules = %v\nwant    %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("rule %d = %s\nwant     %s\nall: %v", i, got[i], want[i], got)
		}
	}
}

func TestMergeMasterRoutingLeavesAPolicyFreeConfigUntouched(t *testing.T) {
	router := json_util.RawMessage(`{"domainStrategy":"AsIs",  "rules":[{"outboundTag":"blocked","protocol":["bittorrent"]}]}`)
	merged, err := mergeMasterRouting(router, nil, nil)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if string(merged) != string(router) {
		t.Fatalf("routing rewritten without any master rule:\n%s", merged)
	}
}

func TestMergeMasterRoutingKeepsAStatsRuleThatIsNotFirst(t *testing.T) {
	router := json_util.RawMessage(`{"rules":[{"outboundTag":"blocked","protocol":["bittorrent"]},{"inboundTag":["api"],"outboundTag":"api"}]}`)
	merged, err := mergeMasterRouting(router, directOutbound, []model.MasterRouting{{MasterGuid: masterA, Rules: `[{"network":"tcp,udp","outboundTag":"direct"}]`}})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	want := `{"rules":[{"outboundTag":"blocked","protocol":["bittorrent"]},{"inboundTag":["api"],"outboundTag":"api"},{"network":"tcp,udp","outboundTag":"direct"}]}`
	if string(merged) != want {
		t.Fatalf("merged = %s\nwant     %s", merged, want)
	}
}

// A ruleTag only names a rule, but the core refuses the whole config when two rules share one,
// and neither the master nor this node's admin can see the tags the other side uses.
func TestMergeMasterRoutingDropsARuleTagAlreadyInUse(t *testing.T) {
	router := json_util.RawMessage(`{"rules":[{"ruleTag":"ads","port":"1","outboundTag":"direct"}]}`)
	merged, err := mergeMasterRouting(router, directOutbound, []model.MasterRouting{
		{MasterGuid: masterA, Rules: `[{"ruleTag":"ads","port":"2","outboundTag":"direct"},{"ruleTag":"games","port":"3","outboundTag":"direct"}]`},
		{MasterGuid: masterB, Rules: `[{"ruleTag":"games","port":"4","outboundTag":"direct"}]`},
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	want := `{"rules":[{"outboundTag":"direct","port":"2"},{"outboundTag":"direct","port":"3","ruleTag":"games"},{"outboundTag":"direct","port":"4"},{"outboundTag":"direct","port":"1","ruleTag":"ads"}]}`
	if string(merged) != want {
		t.Fatalf("merged = %s\nwant     %s", merged, want)
	}
}

func TestMergeMasterRoutingFailsClosedOnAStoredPolicyItCannotRead(t *testing.T) {
	_, err := mergeMasterRouting(json_util.RawMessage(`{"rules":[]}`), directOutbound, []model.MasterRouting{{MasterGuid: masterA, Rules: `{broken`}})
	if err == nil || err.Error() != "routing rules from master "+masterA+" are unreadable" {
		t.Fatalf("error = %v", err)
	}
}

func TestMasterRoutingRefusesRulesThisNodeCannotRun(t *testing.T) {
	initRoutingDB(t)
	tested := coreAccepts(t)
	svc := &MasterRoutingService{}

	t.Run("an outbound this node does not have", func(t *testing.T) {
		_, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"domain":["a.example"],"outboundTag":"warp"}]`))
		if err == nil || err.Error() != `outbound "warp" does not exist on this node` {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("a balancer this node does not have", func(t *testing.T) {
		_, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"network":"tcp","balancerTag":"lb"}]`))
		if err == nil || err.Error() != `balancer "lb" does not exist on this node` {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("a master without an identity", func(t *testing.T) {
		_, err := svc.AcceptContext(t.Context(), "  ", []byte(`[{"network":"tcp","outboundTag":"direct"}]`))
		if err == nil || err.Error() != "masterGuid is required" {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("a rule that panics the core", func(t *testing.T) {
		_, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"ruleTag":"ads","attrs":{":path":"*"},"outboundTag":"direct"}]`))
		if err == nil || !strings.HasPrefix(err.Error(), `routing rule #1 (ads): attrs ":path"`) {
			t.Fatalf("error = %v", err)
		}
	})
	if len(*tested) != 0 {
		t.Fatalf("the core was asked about rules that never resolve: %v", *tested)
	}
	t.Run("rules the core refuses", func(t *testing.T) {
		testRoutingRulesWithCore = func([]map[string]any, []string) error {
			return errors.New("illegal domain rule: geosite:nope")
		}
		_, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"domain":["geosite:nope"],"outboundTag":"blocked"}]`))
		if err == nil || err.Error() != "the node's Xray refused the rules: illegal domain rule: geosite:nope" {
			t.Fatalf("error = %v", err)
		}
	})
	rows, err := svc.List()
	if err != nil || len(rows) != 0 {
		t.Fatalf("refused rules were stored: rows=%v err=%v", rows, err)
	}
}

// A node gets a database its master's rules name the way it gets one its own config names;
// the stand-in core refuses rules whose database is not on disk, as the real one does.
func TestMasterRoutingDownloadsAGeofileTheRulesNameBeforeAskingTheCore(t *testing.T) {
	const rules = `[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"blocked"}]`
	for _, tc := range []struct {
		name     string
		upstream fakeUpstream
		wantErr  string
		wantRows int
	}{
		{
			name:     "the upstream serves it",
			upstream: fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}},
			wantRows: 1,
		},
		{
			name:     "the upstream has nothing to serve",
			upstream: fakeUpstream{assets: map[string]string{"geoip.dat": "never uploaded"}, emptyRelease: true},
			wantErr:  "geo database geoip_IR.dat could not be downloaded: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initRoutingDB(t)
			binFolder := t.TempDir()
			t.Setenv("XUI_BIN_FOLDER", binFolder)
			unsetXrayAssetLocation(t)
			serveGeoipIR(t, tc.upstream)
			var onDisk []string
			previous := testRoutingRulesWithCore
			testRoutingRulesWithCore = func([]map[string]any, []string) error {
				raw, err := os.ReadFile(filepath.Join(binFolder, "geoip_IR.dat"))
				onDisk = append(onDisk, string(raw))
				return err
			}
			t.Cleanup(func() { testRoutingRulesWithCore = previous })
			svc := &MasterRoutingService{}

			_, err := svc.AcceptContext(t.Context(), masterA, []byte(rules))
			if tc.wantErr == "" {
				if err != nil || !slices.Equal(onDisk, []string{"iran ranges"}) {
					t.Fatalf("Accept = %v with the core seeing %q, want the downloaded database", err, onDisk)
				}
			} else if err == nil || !strings.HasPrefix(err.Error(), tc.wantErr) || len(onDisk) != 0 {
				t.Fatalf("Accept = %v with the core asked %d times, want an error starting %q and no core test", err, len(onDisk), tc.wantErr)
			}
			if rows, listErr := svc.List(); listErr != nil || len(rows) != tc.wantRows {
				t.Fatalf("stored rows = %v (%v), want %d", rows, listErr, tc.wantRows)
			}
		})
	}
}

func TestMasterRoutingTestsOnlyAChangedPolicyAndClearsOnAnEmptyOne(t *testing.T) {
	initRoutingDB(t)
	tested := coreAccepts(t)
	svc := &MasterRoutingService{}
	policy := []byte(`[{"domain":["a.example"],"outboundTag":"blocked"}]`)

	first, err := svc.AcceptContext(t.Context(), masterA, policy)
	if err != nil {
		t.Fatalf("first accept: %v", err)
	}
	second, err := svc.AcceptContext(t.Context(), masterA, policy)
	if err != nil || second != first {
		t.Fatalf("repeat accept = %q, %v; want %q", second, err, first)
	}
	if len(*tested) != 1 {
		t.Fatalf("core tests = %d, want 1: an unchanged policy must not spawn the core again", len(*tested))
	}

	// The outbound disappears after delivery: the master has to hear about it.
	template, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(template), &cfg); err != nil {
		t.Fatalf("parse template: %v", err)
	}
	cfg["outbounds"] = []any{map[string]any{"protocol": "freedom", "tag": "direct"}}
	edited, _ := json.Marshal(cfg)
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", string(edited)); err != nil {
		t.Fatalf("save template: %v", err)
	}
	if _, err := svc.AcceptContext(t.Context(), masterA, policy); err == nil || err.Error() != `outbound "blocked" does not exist on this node` {
		t.Fatalf("repeat accept after the outbound was removed: %v", err)
	}

	hash, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"enabled":false,"domain":["a.example"],"outboundTag":"blocked"}]`))
	if err != nil || hash != "" {
		t.Fatalf("clear = %q, %v; want an empty hash", hash, err)
	}
	var count int64
	if err := database.GetDB().Model(&model.MasterRouting{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("rows after clear = %d, %v", count, err)
	}
}

func TestMasterRoutingRemoveDropsOneMaster(t *testing.T) {
	initRoutingDB(t)
	coreAccepts(t)
	svc := &MasterRoutingService{}
	for _, guid := range []string{masterA, masterB} {
		if _, err := svc.AcceptContext(t.Context(), guid, []byte(`[{"domain":["a.example"],"outboundTag":"blocked"}]`)); err != nil {
			t.Fatalf("accept %s: %v", guid, err)
		}
	}
	if err := svc.Remove(masterA); err != nil {
		t.Fatalf("remove: %v", err)
	}
	rows, err := svc.List()
	if err != nil || len(rows) != 1 || rows[0].MasterGuid != masterB {
		t.Fatalf("rows after removing A = %+v, %v", rows, err)
	}
}

// Runs the pinned core for real; CI's xray-e2e lane sets the binary.
func TestRoutingRulesAreTestedByTheInstalledCore(t *testing.T) {
	binary := os.Getenv("XRAY_E2E_BINARY")
	if binary == "" {
		t.Skip("XRAY_E2E_BINARY is not set")
	}
	binDir := t.TempDir()
	if err := os.Symlink(binary, filepath.Join(binDir, xray.GetBinaryName())); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_BIN_FOLDER", binDir)
	ok, _ := ActiveSharedRoutingRules([]byte(`[{"ip":["10.0.0.0/8"],"outboundTag":"blocked"},{"network":"udp","balancerTag":"lb"}]`))
	if err := testRoutingRulesWithCore(ok, []string{"lb"}); err != nil {
		t.Fatalf("valid rules refused: %v", err)
	}
	bad, _ := ActiveSharedRoutingRules([]byte(`[{"ip":["300.1.1.1/40"],"outboundTag":"blocked"}]`))
	err := testRoutingRulesWithCore(bad, nil)
	const want = "infra/conf: failed to build routing configuration > infra/conf: invalid field rule > common/geodata: illegal ip rule: 300.1.1.1/40 > common/geodata: unsupported address family"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v\nwant    %s", err, want)
	}
}

// A target this panel's admin deletes after delivery must not reach the core: it refuses a
// whole config for a missing balancer, and a rule to a missing outbound hides the rules below it.
func TestMasterRoutingRuleDoesNotOutliveItsTarget(t *testing.T) {
	editTemplate := func(t *testing.T, edit func(cfg map[string]any)) {
		t.Helper()
		template, err := (&SettingService{}).GetXrayConfigTemplate()
		if err != nil {
			t.Fatalf("read template: %v", err)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(template), &cfg); err != nil {
			t.Fatalf("parse template: %v", err)
		}
		edit(cfg)
		edited, _ := json.Marshal(cfg)
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", string(edited)); err != nil {
			t.Fatalf("save template: %v", err)
		}
	}
	setBalancers := func(balancers ...any) func(map[string]any) {
		return func(cfg map[string]any) { cfg["routing"].(map[string]any)["balancers"] = balancers }
	}
	cases := []struct {
		name          string
		before, after func(cfg map[string]any)
		policy        string
		gone, kept    string
	}{
		{
			name:   "balancer deleted",
			before: setBalancers(map[string]any{"tag": "lb", "selector": []string{"direct"}}),
			after:  setBalancers(),
			policy: `[{"domain":["a.example"],"balancerTag":"lb"},{"domain":["b.example"],"outboundTag":"blocked"}]`,
			gone:   `{"balancerTag":"lb","domain":["a.example"]}`,
			kept:   `{"domain":["b.example"],"outboundTag":"blocked"}`,
		},
		{
			name:   "outbound deleted",
			before: func(map[string]any) {},
			after: func(cfg map[string]any) {
				cfg["outbounds"] = []any{map[string]any{"protocol": "freedom", "tag": "direct"}}
			},
			policy: `[{"domain":["a.example"],"outboundTag":"blocked"},{"domain":["b.example"],"outboundTag":"direct"}]`,
			gone:   `{"domain":["a.example"],"outboundTag":"blocked"}`,
			kept:   `{"domain":["b.example"],"outboundTag":"direct"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			initRoutingDB(t)
			coreAccepts(t)
			editTemplate(t, tc.before)
			if _, err := (&MasterRoutingService{}).AcceptContext(t.Context(), masterA, []byte(tc.policy)); err != nil {
				t.Fatalf("accept: %v", err)
			}
			editTemplate(t, tc.after)

			got := ruleSummary(builtRoutingRules(t))
			if slices.Contains(got, tc.gone) {
				t.Fatalf("the built config still carries the rule whose target is gone: %v", got)
			}
			if !slices.Contains(got, tc.kept) {
				t.Fatalf("the master's other rule went with it: %v", got)
			}
		})
	}
}

// A stored template whose routing section is null must not crash the config build.
func TestMergeMasterRoutingSurvivesANullRoutingSection(t *testing.T) {
	merged, err := mergeMasterRouting(json_util.RawMessage(`null`), directOutbound, []model.MasterRouting{{MasterGuid: masterA, Rules: `[{"port":"9","outboundTag":"direct"}]`}})
	if err != nil || string(merged) != `{"rules":[{"outboundTag":"direct","port":"9"}]}` {
		t.Fatalf("merged = %s, %v", merged, err)
	}
}
