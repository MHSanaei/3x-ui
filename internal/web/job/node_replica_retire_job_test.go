package job

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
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
