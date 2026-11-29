package service

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func initInboundFeaturesTestDB(t *testing.T) {
	t.Helper()
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	prevMgr := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{
		APIPort:        func() int { return 0 },
		SetNeedRestart: func() {},
	}))
	t.Cleanup(func() { runtime.SetManager(prevMgr) })
}

// TestUpdateAllSettingNodeRoutingRules rejects a policy that is not a JSON
// array of non-empty rule objects; blank means no policy.
func TestUpdateAllSettingNodeRoutingRules(t *testing.T) {
	initInboundFeaturesTestDB(t)
	svc := &SettingService{}
	all, err := svc.GetAllSetting()
	if err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	all.NodeRoutingRules = `{"not":"an array"}`
	if err := svc.UpdateAllSetting(all, SecretClears{}); err == nil ||
		err.Error() != "node routing rules must be a JSON array of routing rules" {
		t.Fatalf("non-array policy: err = %v, want the array validation error", err)
	}
	all.NodeRoutingRules = `[{}]`
	if err := svc.UpdateAllSetting(all, SecretClears{}); err == nil ||
		err.Error() != "node routing rule 0 is empty" {
		t.Fatalf("empty rule object: err = %v, want the empty-rule error", err)
	}
	all.NodeRoutingRules = `[{"type":"field","outboundTag":"direct"}]`
	if err := svc.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatalf("valid policy must save, got %v", err)
	}
}

// TestMergeMasterRoutingRules checks the node-side merge: blank or broken
// policy is a no-op, disabled rules drop, and panel-only keys are stripped.
func TestMergeMasterRoutingRules(t *testing.T) {
	base := `{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"},{"type":"field","domain":["x.test"],"outboundTag":"direct"}]}`

	if got := mergeMasterRoutingRules(json_util.RawMessage(base), ""); string(got) != base {
		t.Fatalf("blank policy changed the config: %s", got)
	}
	if got := mergeMasterRoutingRules(json_util.RawMessage(base), "{broken"); string(got) != base {
		t.Fatalf("broken policy changed the config: %s", got)
	}

	policy := `[{"type":"field","network":"udp","outboundTag":"direct","comment":"panel key","enabled":false},{"type":"field","domain":["y.test"],"outboundTag":"direct"}]`
	got := mergeMasterRoutingRules(json_util.RawMessage(base), policy)
	var merged struct {
		Rules []map[string]any `json:"rules"`
	}
	if err := json.Unmarshal(got, &merged); err != nil {
		t.Fatalf("merge produced unparseable routing: %v", err)
	}
	if len(merged.Rules) != 3 {
		t.Fatalf("merged rule count = %d, want 3 (api + 1 enabled policy + original)", len(merged.Rules))
	}
	for _, r := range merged.Rules {
		if n, _ := r["network"].(string); n == "udp" {
			t.Fatalf("disabled policy rule leaked into merged config: %v", r)
		}
	}
	if merged.Rules[0]["outboundTag"] != "api" {
		t.Fatalf("api stats rule not preserved ahead of policy rules: %v", merged.Rules[0])
	}
	first := merged.Rules[1]
	if first["outboundTag"] != "direct" {
		t.Fatalf("policy rule not second: %v", first)
	}
	if _, has := first["comment"]; has {
		t.Fatalf("panel-only key survived the merge: %v", first)
	}
	if _, has := first["enabled"]; has {
		t.Fatalf("panel-only enabled key survived the merge: %v", first)
	}
}
