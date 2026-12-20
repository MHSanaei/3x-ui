package service

import (
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Renewed and re-enabled clients of a VLESS inbound with settings.testseed must be
// re-added with that seed, as a restart would load them.
func TestTrafficBatchReAddsCarryTheInboundTestseed(t *testing.T) {
	setupBulkDB(t)
	probe := &coreReAddProbe{}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(probe)
	seeded := model.Inbound{Id: 1, Tag: "seeded", Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none","testseed":[800,400,800,128]}`}
	plain := model.Inbound{Id: 2, Tag: "plain", Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`}
	user := func(email string) map[string]any {
		return map[string]any{"email": email, "id": "33333333-3333-4333-8333-333333333333", "flow": "xtls-rprx-vision"}
	}
	batch := newTrafficMutationBatch()
	for _, p := range []struct {
		ib    model.Inbound
		email string
	}{{seeded, "s1"}, {seeded, "s2"}, {plain, "p1"}} {
		batch.localPlans = append(batch.localPlans, trafficLocalApplyPlan{action: trafficAddUser, inbound: p.ib, client: user(p.email)})
	}

	if (&InboundService{}).applyTrafficMutationBatch(batch) {
		t.Fatal("re-adds asked for an Xray restart")
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	want := map[string][]uint32{"s1": {800, 400, 800, 128}, "s2": {800, 400, 800, 128}, "p1": nil}
	if len(probe.addUsers) != len(want) {
		t.Fatalf("core got %d adds, want %d", len(probe.addUsers), len(want))
	}
	for _, u := range probe.addUsers {
		got, _ := u["testseed"].([]uint32)
		if email := u["email"].(string); !slices.Equal(got, want[email]) {
			t.Errorf("%s re-added with testseed %v, want %v", email, got, want[email])
		}
	}
	for _, p := range batch.localPlans {
		if p.client["testseed"] != nil {
			t.Fatal("the plan's client map was changed")
		}
	}
}
