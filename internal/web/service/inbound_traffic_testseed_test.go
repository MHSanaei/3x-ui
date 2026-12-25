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
	"sync/atomic"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	xrayuuid "github.com/xtls/xray-core/common/uuid"
	"github.com/xtls/xray-core/proxy/vless"
	"google.golang.org/grpc"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type trafficFakeCore struct {
	command.UnimplementedHandlerServiceServer
	mu          sync.Mutex
	events      []string
	seeds       map[string][]uint32
	flows       map[string]string
	failAdd     map[string]error
	onAlter     func(tag, op, email string)
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (c *trafficFakeCore) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	op, err := req.GetOperation().GetInstance()
	if err != nil {
		return nil, err
	}
	cur := c.inFlight.Add(1)
	for {
		prev := c.maxInFlight.Load()
		if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer c.inFlight.Add(-1)

	switch v := op.(type) {
	case *command.AddUserOperation:
		email := v.GetUser().GetEmail()
		if c.onAlter != nil {
			c.onAlter(req.GetTag(), "add", email)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := c.failAdd[email]; err != nil {
			c.events = append(c.events, "add-fail:"+req.GetTag()+":"+email)
			return nil, err
		}
		account, err := v.GetUser().GetAccount().GetInstance()
		if err != nil {
			return nil, err
		}
		if va, ok := account.(*vless.Account); ok {
			c.seeds[req.GetTag()+"|"+email] = va.GetTestseed()
			if c.flows != nil {
				c.flows[req.GetTag()+"|"+email] = va.GetFlow()
			}
		}
		c.events = append(c.events, "add:"+req.GetTag()+":"+email)
	case *command.RemoveUserOperation:
		if c.onAlter != nil {
			c.onAlter(req.GetTag(), "remove", v.GetEmail())
		}
		c.mu.Lock()
		defer c.mu.Unlock()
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

func startTrafficFakeLocal(t testing.TB, core *trafficFakeCore, onPort func()) *runtime.Local {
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
		APIPort: func() int {
			if onPort != nil {
				onPort()
			}
			return ln.Addr().(*net.TCPAddr).Port
		},
	})
}

// Real Local fake-gRPC coverage asserting exact serial order across ProcessUUID-equivalent
// UUIDs, same-email collisions, snapshot changes, failures, barriers, and immutability.
func TestTrafficBatchReAddsCarryTheInboundTestseed(t *testing.T) {
	setupBulkDB(t)
	var apiTurns atomic.Int32
	core := &trafficFakeCore{
		seeds:   make(map[string][]uint32),
		failAdd: map[string]error{"fail@test": errors.New("injected add failure")},
	}
	local := startTrafficFakeLocal(t, core, func() { apiTurns.Add(1) })
	useTestRuntimeManager(t).SetLocalRuntimeOverride(local)

	// Confirm the two synthetic UUIDs are textually distinct yet collide under Xray-core's ProcessUUID.
	const routeUUID1 = "33333333-3333-4333-8333-333333330001"
	const routeUUID2 = "33333333-3333-4fff-8333-333333330001"
	u1, err := xrayuuid.ParseString(routeUUID1)
	if err != nil {
		t.Fatal(err)
	}
	u2, err := xrayuuid.ParseString(routeUUID2)
	if err != nil {
		t.Fatal(err)
	}
	if vless.ProcessUUID([16]byte(u1.Bytes())) != vless.ProcessUUID([16]byte(u2.Bytes())) {
		t.Fatal("test fixture UUIDs must share the same VLESS ProcessUUID key")
	}

	seededA1 := model.Inbound{Id: 1, Tag: "seeded-a", Protocol: model.VLESS, SnapshotRevision: "rev-a1", Settings: `{"clients":[],"decryption":"none","testseed":[800,400,800,128]}`}
	seededA2 := model.Inbound{Id: 1, Tag: "seeded-a", Protocol: model.VLESS, SnapshotRevision: "rev-a2", Settings: `{"clients":[],"decryption":"none","testseed":[700,300,700,128]}`}
	plain := model.Inbound{Id: 2, Tag: "plain", Protocol: model.VLESS, SnapshotRevision: "rev-p", Settings: `{"clients":[],"decryption":"none"}`}
	legacyBad := model.Inbound{Id: 3, Tag: "legacy-bad", Protocol: model.VLESS, SnapshotRevision: "rev-bad", Settings: `{"clients":[],"decryption":"none","testseed":[900,500,0,256]}`}
	vmessIb := model.Inbound{Id: 4, Tag: "vmess-ib", Protocol: model.VMESS, SnapshotRevision: "rev-v", Settings: `{"clients":[],"testseed":[800,400,800,128]}`}

	user := func(email, id string) map[string]any {
		return map[string]any{"email": email, "id": id, "flow": "xtls-rprx-vision"}
	}
	ownOverride := user("own@test", "33333333-3333-4333-8333-333333330005")
	ownOverride["testseed"] = []any{float64(100), float64(50), float64(100), float64(64)}

	batch := newTrafficMutationBatch()
	batch.localPlans = []trafficLocalApplyPlan{
		{action: trafficAddUser, inbound: seededA1, client: user("eq1@test", routeUUID1)},
		{action: trafficAddUser, inbound: seededA1, client: user("eq2@test", routeUUID2)},
		{action: trafficAddUser, inbound: seededA1, client: user("dup@test", "33333333-3333-4333-8333-333333330002")},
		{action: trafficAddUser, inbound: seededA1, client: user("dup@test", "33333333-3333-4333-8333-333333330003")},
		{action: trafficAddUser, inbound: seededA1, client: ownOverride},
		{action: trafficRemoveUser, inbound: seededA1, email: "barrier@test"},
		{action: trafficAddUser, inbound: seededA1, client: user("fail@test", "33333333-3333-4333-8333-333333330006")},
		{action: trafficAddUser, inbound: seededA2, client: user("a2@test", "33333333-3333-4333-8333-333333330007")},
		{action: trafficAddUser, inbound: plain, client: user("p1@test", "33333333-3333-4333-8333-333333330008")},
		{action: trafficAddUser, inbound: legacyBad, client: user("bad1@test", "33333333-3333-4333-8333-333333330009")},
		{action: trafficAddUser, inbound: legacyBad, client: user("bad2@test", "33333333-3333-4333-8333-333333330010")},
		{action: trafficAddUser, inbound: vmessIb, client: map[string]any{"email": "v1@test", "id": "33333333-3333-4333-8333-333333330011"}},
		{action: trafficDisableInbound, inbound: plain},
	}

	if !(&InboundService{}).applyTrafficMutationBatch(batch) {
		t.Fatal("expected needRestart=true after injected add failure")
	}

	core.mu.Lock()
	defer core.mu.Unlock()
	wantEvents := []string{
		"add:seeded-a:eq1@test",
		"add:seeded-a:eq2@test",
		"add:seeded-a:dup@test",
		"add:seeded-a:dup@test",
		"add:seeded-a:own@test",
		"remove:seeded-a:barrier@test",
		"add-fail:seeded-a:fail@test",
		"add:seeded-a:a2@test",
		"add:plain:p1@test",
		"add:legacy-bad:bad1@test",
		"add:legacy-bad:bad2@test",
		"add:vmess-ib:v1@test",
		"disable:plain",
	}
	if !slices.Equal(core.events, wantEvents) {
		t.Fatalf("event order = %v\nwant exact serial order = %v", core.events, wantEvents)
	}
	if core.maxInFlight.Load() != 1 {
		t.Fatalf("max concurrent AlterInbound = %d, want 1 (serial)", core.maxInFlight.Load())
	}
	if apiTurns.Load() != int32(len(wantEvents)) {
		t.Fatalf("per-operation API lock turns = %d, want %d", apiTurns.Load(), len(wantEvents))
	}

	wantSeeds := map[string][]uint32{
		"seeded-a|eq1@test":    {800, 400, 800, 128},
		"seeded-a|eq2@test":    {800, 400, 800, 128},
		"seeded-a|dup@test":    {800, 400, 800, 128},
		"seeded-a|own@test":    {100, 50, 100, 64},
		"seeded-a|a2@test":     {700, 300, 700, 128},
		"plain|p1@test":        nil,
		"legacy-bad|bad1@test": nil,
		"legacy-bad|bad2@test": nil,
	}
	for key, want := range wantSeeds {
		if got := core.seeds[key]; !slices.Equal(got, want) {
			t.Errorf("%s testseed = %v, want %v", key, got, want)
		}
	}
	for i, p := range batch.localPlans {
		if p.client == nil || i == 4 {
			continue
		}
		if p.client["testseed"] != nil {
			t.Fatalf("plan %d client map for %v was mutated", i, p.client["email"])
		}
	}
}

// Each serial traffic add must release its local API turn before the next add starts,
// allowing an exclusive inbound mutation to proceed between slow adds.
func TestTrafficBatchSerialAddReleasesLocalLockBetweenAdds(t *testing.T) {
	setupBulkDB(t)
	inFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondStarted := make(chan struct{})
	core := &trafficFakeCore{seeds: make(map[string][]uint32)}
	core.onAlter = func(_, _, email string) {
		switch email {
		case "slow1@test":
			close(inFirst)
			<-releaseFirst
		case "slow2@test":
			close(secondStarted)
		}
	}
	local := startTrafficFakeLocal(t, core, nil)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(local)

	ib := model.Inbound{Id: 1, Tag: "seeded", Protocol: model.VLESS, SnapshotRevision: "rev-1", Settings: `{"clients":[],"decryption":"none","testseed":[800,400,800,128]}`}
	batch := newTrafficMutationBatch()
	batch.localPlans = []trafficLocalApplyPlan{
		{action: trafficAddUser, inbound: ib, client: map[string]any{"email": "slow1@test", "id": "33333333-3333-4333-8333-333333330001", "flow": "xtls-rprx-vision"}},
		{action: trafficAddUser, inbound: ib, client: map[string]any{"email": "slow2@test", "id": "33333333-3333-4333-8333-333333330002", "flow": "xtls-rprx-vision"}},
	}

	batchDone := make(chan bool, 1)
	go func() {
		batchDone <- (&InboundService{}).applyTrafficMutationBatch(batch)
	}()

	<-inFirst
	// Start an exclusive DelInbound while slow1 holds its turn; once slow1 releases,
	// DelInbound runs without waiting for slow2, proving per-op turn release.
	delDone := make(chan error, 1)
	go func() {
		delDone <- local.DelInbound(context.Background(), &model.Inbound{Tag: "other-ib", Protocol: model.VLESS})
	}()
	// Let slow1 complete; secondStarted cannot fire before slow1 releases its turn.
	select {
	case <-secondStarted:
		t.Fatal("slow2 started while slow1 was still in flight")
	default:
	}
	close(releaseFirst)
	if err := <-delDone; err != nil {
		t.Fatalf("concurrent DelInbound failed: %v", err)
	}
	if <-batchDone {
		t.Fatal("unexpected restart requested")
	}
}

// BenchmarkTrafficBatchVLESSLargeSettings measures serial AddUserWithResolvedTestseed
// across 1 vs 50 adds on 20k-client legacy-invalid and HTML-escaped unseeded settings.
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
	local := startTrafficFakeLocal(b, core, nil)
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

func TestApplyInboundUserOpsResolvesVLESSTestseedOnce(t *testing.T) {
	t.Run("inherits inbound seed preserves override and conflict retry", func(t *testing.T) {
		var retryTriggered atomic.Bool
		core := &trafficFakeCore{
			seeds: make(map[string][]uint32),
		}
		core.onAlter = func(_ string, op, email string) {
			if op == "add" && email == "retry@test" && retryTriggered.CompareAndSwap(false, true) {
				core.mu.Lock()
				core.failAdd[email] = errors.New("User retry@test already exists.")
				core.mu.Unlock()
			} else if op == "remove" && email == "retry@test" {
				core.mu.Lock()
				delete(core.failAdd, email)
				core.mu.Unlock()
			}
		}
		core.failAdd = make(map[string]error)
		local := startTrafficFakeLocal(t, core, nil)

		inboundSeed := []uint32{900, 500, 900, 256}
		overrideSeed := []uint32{100, 200, 300, 400}
		ib := &model.Inbound{
			Tag:      "vless-seed-ops",
			Protocol: model.VLESS,
			Settings: `{"decryption":"none","testseed":[900,500,900,256],"clients":[]}`,
		}
		diff := &xray.HotDiff{
			AddedUsers: []xray.UserOp{
				{Tag: ib.Tag, Protocol: "vless", Email: "inherit@test", User: map[string]any{"email": "inherit@test", "id": "11111111-1111-4111-8111-111111111111", "flow": "xtls-rprx-vision"}},
				{Tag: ib.Tag, Protocol: "vless", Email: "override@test", User: map[string]any{"email": "override@test", "id": "22222222-2222-4222-8222-222222222222", "flow": "xtls-rprx-vision", "TestSeed": []any{float64(100), float64(200), float64(300), float64(400)}}},
				{Tag: ib.Tag, Protocol: "vless", Email: "retry@test", User: map[string]any{"email": "retry@test", "id": "33333333-3333-4333-8333-333333333333", "flow": "xtls-rprx-vision"}},
			},
		}
		if !applyInboundUserOpsDiff(local, ib, diff) {
			t.Fatal("applyInboundUserOpsDiff failed")
		}
		if !retryTriggered.Load() {
			t.Fatal("conflict retry branch was not exercised")
		}
		core.mu.Lock()
		defer core.mu.Unlock()
		if got := core.seeds[ib.Tag+"|inherit@test"]; !slices.Equal(got, inboundSeed) {
			t.Fatalf("inherit seed = %v, want %v", got, inboundSeed)
		}
		if got := core.seeds[ib.Tag+"|override@test"]; !slices.Equal(got, overrideSeed) {
			t.Fatalf("override seed = %v, want %v", got, overrideSeed)
		}
		if got := core.seeds[ib.Tag+"|retry@test"]; !slices.Equal(got, inboundSeed) {
			t.Fatalf("retry seed = %v, want %v", got, inboundSeed)
		}
	})

	t.Run("large unseeded and seeded updates avoid per-user settings rescans", func(t *testing.T) {
		clients := make([]map[string]any, 10000)
		for i := range clients {
			clients[i] = map[string]any{
				"id":      fmt.Sprintf("%08d-1111-4111-8111-111111111111", i),
				"email":   fmt.Sprintf("scale-%d@example.test", i),
				"flow":    "xtls-rprx-vision",
				"enable":  true,
				"comment": "contains testseed keyword to exercise parser fast-path",
			}
		}
		unseededRaw, _ := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
		seededRaw, _ := json.Marshal(map[string]any{"clients": clients, "decryption": "none", "testseed": []uint32{900, 500, 900, 256}})

		const addedCount = 150
		addedOps := make([]xray.UserOp, addedCount)
		for i := range addedCount {
			email := fmt.Sprintf("new-%d@test", i)
			addedOps[i] = xray.UserOp{
				Tag:      "vless-scale-ops",
				Protocol: "vless",
				Email:    email,
				User:     map[string]any{"email": email, "id": fmt.Sprintf("%08d-2222-4222-8222-222222222222", i), "flow": "xtls-rprx-vision"},
			}
		}

		for _, tc := range []struct {
			name     string
			settings string
			wantSeed []uint32
		}{
			{name: "unseeded_with_keyword", settings: string(unseededRaw), wantSeed: nil},
			{name: "seeded_default", settings: string(seededRaw), wantSeed: []uint32{900, 500, 900, 256}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				core := &trafficFakeCore{seeds: make(map[string][]uint32)}
				local := startTrafficFakeLocal(t, core, nil)
				ib := &model.Inbound{Tag: "vless-scale-ops", Protocol: model.VLESS, Settings: tc.settings}
				diff := &xray.HotDiff{AddedUsers: addedOps}
				// Verify single-pass parsing via BenchmarkResult (allocs/bytes not proportional to addedCount * len(settings)).
				res := testing.Benchmark(func(b *testing.B) {
					b.ReportAllocs()
					for range b.N {
						if !applyInboundUserOpsDiff(local, ib, diff) {
							b.Fatal("applyInboundUserOpsDiff failed")
						}
					}
				})
				bytesPerOp := res.AllocedBytesPerOp()
				// Unfixed per-user JSON parsing allocates >150 * 4x settings (~1.2 GiB/op); single-pass stays well under 40x settings.
				maxAllowed := int64(len(tc.settings)) * 40
				if bytesPerOp > maxAllowed {
					t.Fatalf("alloc bytes/op = %d exceeds bounded single-resolve budget %d (settings=%d added=%d)",
						bytesPerOp, maxAllowed, len(tc.settings), addedCount)
				}
				core.mu.Lock()
				gotSeed := core.seeds[ib.Tag+"|new-0@test"]
				core.mu.Unlock()
				if !slices.Equal(gotSeed, tc.wantSeed) {
					t.Fatalf("seed = %v, want %v", gotSeed, tc.wantSeed)
				}
			})
		}
	})
}
