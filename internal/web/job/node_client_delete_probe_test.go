package job

import (
	"encoding/json"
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

// A set-aside deletion no longer keeps its node pending, so nothing reconciles the node:
// the probe that settles it once the operator removed the client must run on its own.
func TestCleanNodeProbesTheClientDeletionSetAsideForTheOperator(t *testing.T) {
	initNodeConfigSyncTestDB(t)
	db := database.GetDB()
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })

	var binds, deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapBoundClientDelete)
		reply := map[string]any{"success": true}
		switch {
		case r.URL.Path == "/panel/api/inbounds/catalog" || r.URL.Path == "/panel/api/inbounds/list":
			reply["obj"] = []any{}
		case r.URL.Path == "/panel/api/clients/get":
			binds.Add(1)
			reply["obj"] = map[string]any{"deleteRecordId": 0}
		case r.Method == http.MethodDelete && r.URL.Path == "/panel/api/clients/del":
			deletes.Add(1)
			reply["obj"] = map[string]string{"deleteOutcome": "verified_absent"}
		default:
			t.Errorf("unexpected node request %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer srv.Close()
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	node := &model.Node{
		Name: "clean-peer", Scheme: parsed.Scheme, Address: parsed.Hostname(), Port: port, BasePath: "/", ApiToken: "test-token",
		Enable: true, AllowPrivateAddress: true, Status: "online", Guid: "clean-peer-guid", CreatedAt: time.Now().UnixMilli(),
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	ticket := model.NodePendingClientDelete{
		NodeId: node.Id, Email: "removed-on-the-node@example.test", Generation: "set-aside", QueuedAt: time.Now().UnixMilli(),
		Identity: strings.Repeat("a", 64), RecoveryState: "receiver_identity_mismatch",
		LastAttemptAt: time.Now().Add(-6 * time.Minute).UnixNano(),
	}
	if err := db.Create(&ticket).Error; err != nil {
		t.Fatal(err)
	}

	job := NewNodeTrafficSyncJob()
	defer job.Close()
	job.dispatch.Lock()
	job.dispatchCleanNodeCleanup(mgr, []*model.Node{node}, time.Now())
	job.dispatch.Unlock()
	job.workers.Wait()

	var remaining int64
	if err := db.Model(&model.NodePendingClientDelete{}).Where("node_id = ?", node.Id).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if binds.Load() != 1 || deletes.Load() != 1 || remaining != 0 {
		t.Fatalf("clean node probe: asked %d, verified %d, still queued %d; want 1, 1, 0", binds.Load(), deletes.Load(), remaining)
	}
	if service.NodeHasDueClientDeletes(node.Id, time.Now().Add(time.Hour)) {
		t.Fatal("the emptied queue is still scheduled for a probe")
	}
}
