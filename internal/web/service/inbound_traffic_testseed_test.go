package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/proxy/vless"
	"google.golang.org/grpc"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

type trafficFakeCore struct {
	command.UnimplementedHandlerServiceServer
	mu      sync.Mutex
	events  []string
	seeds   map[string][]uint32
	failAdd map[string]error
}

func (c *trafficFakeCore) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	op, err := req.GetOperation().GetInstance()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch v := op.(type) {
	case *command.AddUserOperation:
		email := v.GetUser().GetEmail()
		if err := c.failAdd[email]; err != nil {
			c.events = append(c.events, "add-fail:"+req.GetTag()+":"+email)
			return nil, err
		}
		account, err := v.GetUser().GetAccount().GetInstance()
		if err != nil {
			return nil, err
		}
		c.seeds[req.GetTag()+"|"+email] = account.(*vless.Account).GetTestseed()
		c.events = append(c.events, "add:"+req.GetTag()+":"+email)
	case *command.RemoveUserOperation:
		c.events = append(c.events, "remove:"+req.GetTag()+":"+v.GetEmail())
	}
	return &command.AlterInboundResponse{}, nil
}

func (c *trafficFakeCore) RemoveInbound(_ context.Context, req *command.RemoveInboundRequest) (*command.RemoveInboundResponse, error) {
	c.mu.Lock()
	c.events = append(c.events, "disable:"+req.GetTag())
	c.mu.Unlock()
	return &command.RemoveInboundResponse{}, nil
}

func startTrafficFakeLocal(t testing.TB, core *trafficFakeCore) *runtime.Local {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	command.RegisterHandlerServiceServer(srv, core)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	return runtime.NewLocal(runtime.LocalDeps{
		APIPort: func() int { return ln.Addr().(*net.TCPAddr).Port },
	})
}

// Real Local fake-gRPC coverage for multi-client traffic batches: valid, absent,
// and invalid legacy seeds across two inbounds, barriers, failures, and immutability.
func TestTrafficBatchReAddsCarryTheInboundTestseed(t *testing.T) {
	setupBulkDB(t)
	core := &trafficFakeCore{
		seeds:   make(map[string][]uint32),
		failAdd: map[string]error{"fail@test": errors.New("injected add failure")},
	}
	local := startTrafficFakeLocal(t, core)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(local)

	seededA := model.Inbound{Id: 1, Tag: "seeded-a", Protocol: model.VLESS, SnapshotRevision: "rev-a", Settings: `{"clients":[],"decryption":"none","testseed":[800,400,800,128]}`}
	seededB := model.Inbound{Id: 2, Tag: "seeded-b", Protocol: model.VLESS, SnapshotRevision: "rev-b", Settings: `{"clients":[],"decryption":"none","TestSeed":[900,500,900,256]}`}
	plain := model.Inbound{Id: 3, Tag: "plain", Protocol: model.VLESS, SnapshotRevision: "rev-p", Settings: `{"clients":[],"decryption":"none"}`}
	legacyBad := model.Inbound{Id: 4, Tag: "legacy-bad", Protocol: model.VLESS, SnapshotRevision: "rev-bad", Settings: `{"clients":[],"decryption":"none","testseed":[900,500,0,256]}`}

	user := func(email, suffix string) map[string]any {
		return map[string]any{"email": email, "id": "33333333-3333-4333-8333-33333333" + suffix, "flow": "xtls-rprx-vision"}
	}

	// Build a mixed batch with contiguous runs separated by remove, disable, and inbound barriers.
	batch := newTrafficMutationBatch()
	batch.localPlans = []trafficLocalApplyPlan{
		{action: trafficAddUser, inbound: seededA, client: user("a1@test", "0001")},
		{action: trafficAddUser, inbound: seededA, client: user("a2@test", "0002")},
		{action: trafficRemoveUser, inbound: seededA, email: "barrier@test"},
		{action: trafficAddUser, inbound: seededA, client: user("fail@test", "0003")},
		{action: trafficAddUser, inbound: seededA, client: user("a3@test", "0004")},
		{action: trafficAddUser, inbound: seededB, client: user("b1@test", "0005")},
		{action: trafficAddUser, inbound: seededB, client: user("b2@test", "0006")},
		{action: trafficAddUser, inbound: plain, client: user("p1@test", "0007")},
		{action: trafficAddUser, inbound: legacyBad, client: user("bad1@test", "0008")},
		{action: trafficAddUser, inbound: legacyBad, client: user("bad2@test", "0009")},
		{action: trafficDisableInbound, inbound: seededB},
	}

	needRestart := (&InboundService{}).applyTrafficMutationBatch(batch)
	if !needRestart {
		t.Fatal("expected needRestart=true after injected add failure")
	}

	core.mu.Lock()
	defer core.mu.Unlock()
	wantSeeds := map[string][]uint32{
		"seeded-a|a1@test":     {800, 400, 800, 128},
		"seeded-a|a2@test":     {800, 400, 800, 128},
		"seeded-a|a3@test":     {800, 400, 800, 128},
		"seeded-b|b1@test":     {900, 500, 900, 256},
		"seeded-b|b2@test":     {900, 500, 900, 256},
		"plain|p1@test":        nil,
		"legacy-bad|bad1@test": nil,
		"legacy-bad|bad2@test": nil,
	}
	for key, want := range wantSeeds {
		got, seen := core.seeds[key]
		if !seen {
			t.Errorf("missing expected add %s (events=%v)", key, core.events)
			continue
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s testseed = %v, want %v", key, got, want)
		}
	}
	if _, exists := core.seeds["seeded-a|fail@test"]; exists {
		t.Fatal("failed add unexpectedly recorded a seed")
	}

	// Verify barriers were never crossed: remove sits after a1/a2 and before fail/a3;
	// disable:seeded-b sits after b1/b2.
	idx := func(event string) int {
		i := slices.Index(core.events, event)
		if i < 0 {
			t.Fatalf("missing event %q in %v", event, core.events)
		}
		return i
	}
	removeIdx := idx("remove:seeded-a:barrier@test")
	if idx("add:seeded-a:a1@test") > removeIdx || idx("add:seeded-a:a2@test") > removeIdx {
		t.Fatalf("pre-barrier adds crossed remove barrier: %v", core.events)
	}
	if idx("add-fail:seeded-a:fail@test") < removeIdx || idx("add:seeded-a:a3@test") < removeIdx {
		t.Fatalf("post-barrier adds crossed remove barrier: %v", core.events)
	}
	disableIdx := idx("disable:seeded-b")
	if idx("add:seeded-b:b1@test") > disableIdx || idx("add:seeded-b:b2@test") > disableIdx {
		t.Fatalf("seeded-b adds crossed disable barrier: %v", core.events)
	}

	// Original plan maps must stay untouched.
	for _, p := range batch.localPlans {
		if p.client != nil && p.client["testseed"] != nil {
			t.Fatalf("plan client map for %v was mutated", p.client["email"])
		}
	}

	// Duplicate email or UUID in contiguous plans must break the batch to keep serial order.
	dupBatch := []trafficLocalApplyPlan{
		{action: trafficAddUser, inbound: seededA, client: user("dup@test", "0010")},
		{action: trafficAddUser, inbound: seededA, client: user("DUP@test", "0011")},
	}
	if end := trafficAddBatchEnd(dupBatch, 0); end != 1 {
		t.Fatalf("duplicate email batch end = %d, want 1", end)
	}
	dupIDBatch := []trafficLocalApplyPlan{
		{action: trafficAddUser, inbound: seededA, client: user("u1@test", "0012")},
		{action: trafficAddUser, inbound: seededA, client: user("u2@test", "0012")},
	}
	if end := trafficAddBatchEnd(dupIDBatch, 0); end != 1 {
		t.Fatalf("duplicate UUID batch end = %d, want 1", end)
	}
}

// BenchmarkTrafficBatchVLESSLargeSettings shows batching resolves an invalid
// legacy 20k-client seed once per run and skips decoding HTML-escaped unseeded JSON.
func BenchmarkTrafficBatchVLESSLargeSettings(b *testing.B) {
	clients := make([]map[string]any, 20000)
	for i := range clients {
		clients[i] = map[string]any{
			"id":      fmt.Sprintf("%08d-1111-4111-8111-111111111111", i),
			"email":   fmt.Sprintf("user&%d<x>@example.test", i),
			"flow":    "xtls-rprx-vision",
			"enable":  true,
			"limitIp": 2,
			"subId":   strings.Repeat("s", 16),
		}
	}
	unseededBytes, _ := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	invalidSeedBytes := strings.TrimSuffix(string(unseededBytes), "}") + `,"testseed":[900,500,0,256]}`

	core := &trafficFakeCore{seeds: make(map[string][]uint32)}
	local := startTrafficFakeLocal(b, core)
	prevMgr := runtime.GetManager()
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}})
	mgr.SetLocalRuntimeOverride(local)
	runtime.SetManager(mgr)
	b.Cleanup(func() { runtime.SetManager(prevMgr) })
	svc := &InboundService{}

	for _, fixture := range []struct {
		name     string
		settings string
	}{
		{"invalid_legacy_seed_20k", invalidSeedBytes},
		{"html_escaped_unseeded_20k", string(unseededBytes)},
	} {
		ib := model.Inbound{Id: 1, Tag: "bench-vless", Protocol: model.VLESS, SnapshotRevision: "rev", Settings: fixture.settings}
		for _, readds := range []int{1, 50} {
			batch := newTrafficMutationBatch()
			for i := range readds {
				batch.localPlans = append(batch.localPlans, trafficLocalApplyPlan{
					action:  trafficAddUser,
					inbound: ib,
					client:  map[string]any{"email": fmt.Sprintf("r%d@test", i), "id": fmt.Sprintf("%08d-2222-4222-8222-222222222222", i), "flow": "xtls-rprx-vision"},
				})
			}
			b.Run(fmt.Sprintf("%s/%d_readds", fixture.name, readds), func(b *testing.B) {
				b.ResetTimer()
				for b.Loop() {
					if svc.applyTrafficMutationBatch(batch) {
						b.Fatal("unexpected restart requested")
					}
				}
			})
		}
	}
}
