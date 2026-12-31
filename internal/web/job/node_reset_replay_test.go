package job

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/op/go-logging"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// A reset the node missed is replayed by the next sync, ahead of the snapshot
// fetch so the merge already sees the zeroed counters.
func TestNodeTrafficSyncReplaysOwedResetBeforeSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rejected bool
	}{
		{"without reconcile", false},
		{"alongside rejected inbound", true},
	} {
		t.Run(tc.name, func(t *testing.T) { testNodeSyncResetBeforeSnapshot(t, tc.rejected) })
	}
}

func testNodeSyncResetBeforeSnapshot(t *testing.T, reject bool) {
	t.Helper()
	xuilogger.InitLogger(logging.ERROR)
	initNodeConfigSyncTestDB(t)
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })

	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch {
		case strings.HasSuffix(r.URL.Path, "inbounds/add"):
			calls = append(calls, "rejected")
		case strings.Contains(r.URL.Path, "clients/resetTraffic/"):
			calls = append(calls, "reset:"+r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		case strings.HasSuffix(r.URL.Path, "inbounds/list"):
			calls = append(calls, "snapshot")
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "inbounds/add") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "inbounds/list") || strings.HasSuffix(r.URL.Path, "inbounds/catalog") {
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	t.Cleanup(srv.Close)
	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	portNum, _ := strconv.Atoi(port)
	node := &model.Node{
		Name: "owes-reset", Scheme: "http", Address: host, Port: portNum, BasePath: "/", ApiToken: "tok",
		Enable: true, Status: "online", AllowPrivateAddress: true, TlsVerifyMode: "verify", ConfigDirty: reject,
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	hostOwedClient(t, node.Id, "owed@node")
	if err := database.GetDB().Create(&model.NodePendingReset{NodeId: node.Id, Email: "owed@node", QueuedAt: 1}).Error; err != nil {
		t.Fatalf("seed pending reset: %v", err)
	}

	job := NewNodeTrafficSyncJob()
	job.Run()
	job.workers.Wait()
	job.Close()

	mu.Lock()
	got := slices.Clone(calls)
	mu.Unlock()
	want := []string{"reset:owed@node", "snapshot"}
	// Reconciliation has its own lane. Only reset and snapshot calls must
	// be ordered relative to each other.
	var accountingCalls []string
	rejected := 0
	for _, call := range got {
		if call == "rejected" {
			rejected++
		} else {
			accountingCalls = append(accountingCalls, call)
		}
	}
	if !slices.Equal(accountingCalls, want) || (rejected == 1) != reject || rejected > 1 {
		t.Fatalf("node calls %v, want accounting order %v and rejected=%t", got, want, reject)
	}
	if reject {
		if _, _, dirty, _, err := (&service.NodeService{}).NodeSyncState(node.Id); err != nil || !dirty {
			t.Fatalf("failed push lost desired config pending state: dirty=%t err=%v", dirty, err)
		}
	}
	var left int64
	if err := database.GetDB().Model(&model.NodePendingReset{}).Count(&left).Error; err != nil {
		t.Fatalf("count pending: %v", err)
	}
	if left != 0 {
		t.Fatalf("replayed reset still queued (%d rows)", left)
	}
}

// hostOwedClient attaches the client to an inbound of the node, as an owed reset needs.
func hostOwedClient(t *testing.T, nodeID int, email string) {
	t.Helper()
	db := database.GetDB()
	host := &model.Inbound{
		NodeID: &nodeID, OriginNodeGuid: model.SyntheticNodeGuid(nodeID), Enable: true, Port: 14567, Protocol: model.VLESS, Tag: "hosts-owed",
		Settings: `{"clients":[]}`, StreamSettings: `{"network":"tcp"}`,
	}
	record := &model.ClientRecord{Email: email, SubID: "sub-" + email, Enable: true}
	for _, row := range []any{host, record} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.ClientInbound{ClientId: record.Id, InboundId: host.Id}).Error; err != nil {
		t.Fatal(err)
	}
}
