package job

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestNodeReplicaRetirementWaitsForCleanObservedNodeAndDoesNotStarveConfig(t *testing.T) {
	initNodeConfigSyncTestDB(t)
	db := database.GetDB()
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })

	var retireCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
		case "/panel/api/clients/retireReplica":
			retireCalls.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"obj":{"retireOutcome":"applied","nodePending":false}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	node := &model.Node{
		Name:                "job-retire-peer",
		Scheme:              parsed.Scheme,
		Address:             parsed.Hostname(),
		Port:                port,
		BasePath:            "/",
		ApiToken:            "test-token",
		Enable:              true,
		AllowPrivateAddress: true,
		Status:              "online",
		Guid:                "job-peer-guid",
		ConfigDirty:         true,
		CreatedAt:           time.Now().UnixMilli(),
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodePendingReplicaRetirement{
		NodeId:        node.Id,
		Email:         "job-retire@example.test",
		ClientId:      1,
		Generation:    "job-gen-1",
		Identity:      strings.Repeat("c", 64),
		MasterGuid:    "job-master-guid",
		NodeGuid:      node.Guid,
		NodeCreatedAt: node.CreatedAt,
		QueuedAt:      time.Now().UnixMilli(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	service.NotifyReplicaRetirementsPending(node.Id)

	job := NewNodeTrafficSyncJob()
	defer job.Close()

	// Dirty node: dispatchReplicaRetirements must not fire while config_dirty is true.
	job.dispatch.Lock()
	job.dispatchReplicaRetirements(mgr, []*model.Node{node}, time.Now())
	job.dispatch.Unlock()
	job.workers.Wait()
	if retireCalls.Load() != 0 {
		t.Fatalf("replica retirement dispatched on dirty node")
	}

	// Clean node: dispatchReplicaRetirements executes bounded worker and clears queue.
	if err := db.Model(node).Update("config_dirty", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Take(node, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	job.dispatch.Lock()
	job.dispatchReplicaRetirements(mgr, []*model.Node{node}, time.Now())
	job.dispatch.Unlock()
	job.workers.Wait()

	if retireCalls.Load() != 1 {
		t.Fatalf("retireCalls = %d, want 1", retireCalls.Load())
	}
	var remaining int64
	if err := db.Model(&model.NodePendingReplicaRetirement{}).Where("node_id = ?", node.Id).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("remaining retirements = %d (err=%v), want 0", remaining, err)
	}
}

func TestNodeReplicaRetirementSharedFenceWaitsForCleanObservation(t *testing.T) {
	initNodeConfigSyncTestDB(t)
	db := database.GetDB()
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })

	var retireCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
		case "/panel/api/inbounds/trafficSnapshot":
			rev := strings.Repeat("a", 64)
			_, _ = w.Write([]byte(`{"success":true,"obj":{"version":1,"revision":"` + rev + `","structureRevision":"` + rev + `","structure":{"inbounds":[],"attachments":[]},"inboundTraffic":[],"clients":[]}}`))
		case "/panel/api/clients/retireReplica":
			retireCalls.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"obj":{"retireOutcome":"applied","nodePending":false}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	node := &model.Node{
		Name:                "job-retire-shared-fence",
		Scheme:              parsed.Scheme,
		Address:             parsed.Hostname(),
		Port:                port,
		BasePath:            "/",
		ApiToken:            "test-token",
		Enable:              true,
		AllowPrivateAddress: true,
		Status:              "online",
		Guid:                "job-shared-fence-guid",
		ConfigDirty:         true,
		ConfigDirtyAt:       time.Now().UnixMilli(),
		CreatedAt:           time.Now().UnixMilli(),
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodePendingReplicaRetirement{
		NodeId:        node.Id,
		Email:         "shared-retire@example.test",
		ClientId:      1,
		Generation:    "shared-gen-1",
		Identity:      strings.Repeat("e", 64),
		MasterGuid:    "job-master-guid",
		NodeGuid:      node.Guid,
		NodeCreatedAt: node.CreatedAt,
		QueuedAt:      time.Now().UnixMilli(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	service.NotifyReplicaRetirementsPending(node.Id)

	job := NewNodeTrafficSyncJob()
	job.UseSharedConfigFences()
	defer job.Close()

	// Reconcile clears config_dirty and leaves the shared fence awaiting its first clean observation.
	fence, release := service.AcquireNodeConfigFence(node)
	cfg := &nodeConfigPollState{}
	job.syncConfig(t.Context(), mgr, node, cfg, fence)
	release()
	if err := db.Take(node, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if node.ConfigDirty {
		t.Fatalf("expected config_dirty cleared after syncConfig")
	}
	if fence.IsObservedClean() {
		t.Fatalf("expected shared fence to await first clean observation after syncConfig")
	}

	// Production shared-fence mode must keep replica retirement gated until observed clean.
	// An old-enrollment sample acquiring/releasing for the same numeric node ID must not
	// detach or replace the live zero-lease awaitingObservation fence.
	staleSample := *node
	staleSample.CreatedAt = node.CreatedAt - 5000
	staleSample.Guid = "job-old-incarnation-guid"
	staleFence, staleRelease := service.AcquireNodeConfigFence(&staleSample)
	if staleFence == fence {
		t.Fatalf("stale enrollment sample unexpectedly shared the current enrollment's fence")
	}
	staleRelease()
	service.PruneSharedNodeConfigFences(map[int]*model.Node{node.Id: node})
	if cur := service.ExistingNodeConfigFence(node); cur != fence || cur.IsObservedClean() {
		t.Fatalf("live zero-lease awaitingObservation fence was detached after stale sample acquire/prune")
	}
	if service.ExistingNodeConfigFence(&staleSample) != nil {
		t.Fatalf("obsolete enrollment fence was not pruned after release")
	}
	job.dispatch.Lock()
	job.dispatchReplicaRetirements(mgr, []*model.Node{node}, time.Now())
	job.dispatch.Unlock()
	job.workers.Wait()
	if retireCalls.Load() != 0 {
		t.Fatalf("replica retirement bypassed shared-fence observation gate: calls=%d", retireCalls.Load())
	}

	// Complete one clean observation so the shared fence marks IsObservedClean() == true.
	auth, err := fence.Capture(t.Context(), node)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := service.ScheduledRemote(t.Context(), mgr, node)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := rt.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	moveStamp, err := service.ReadNodeMovePollStamp(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := job.inboundService.MergeScheduledNodeTraffic(t.Context(), node, snap, job.inboundService.BeginNodeOnlinePoll(node.Id), time.Now(), moveStamp, auth, false, nil); err != nil {
		t.Fatalf("clean observation merge: %v", err)
	}
	if !fence.IsObservedClean() {
		t.Fatalf("expected shared fence observed clean after clean snapshot merge")
	}

	// Once observed clean, replica retirement dispatches and clears the queue.
	job.dispatch.Lock()
	job.dispatchReplicaRetirements(mgr, []*model.Node{node}, time.Now())
	job.dispatch.Unlock()
	job.workers.Wait()
	if retireCalls.Load() != 1 {
		t.Fatalf("retireCalls after clean observation = %d, want 1", retireCalls.Load())
	}

	// Race check in production shared-fence mode: concurrent acquire/release, retirement dispatch, and prune.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, rel := service.AcquireNodeConfigFence(node)
			_ = f.IsObservedClean()
			rel()
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		service.PruneSharedNodeConfigFences(map[int]*model.Node{node.Id: node})
	}()
	wg.Wait()

	// Deleting the node prunes its shared fence once active leases release.
	_, hold := service.AcquireNodeConfigFence(node)
	service.PruneSharedNodeConfigFences(map[int]*model.Node{})
	if service.ExistingNodeConfigFence(node) == nil {
		t.Fatalf("shared fence pruned while lease was still held")
	}
	hold()
	if service.ExistingNodeConfigFence(node) != nil {
		t.Fatalf("shared fence was not pruned immediately when final lease released")
	}
}
