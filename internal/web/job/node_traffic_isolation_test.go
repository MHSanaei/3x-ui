package job

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestNodeTrafficSyncAllowsHealthyNextTickDuringSlowReconcile(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })

	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	slowRequests := make(chan struct{}, 8)
	fastRequests := make(chan struct{}, 8)
	var slowReconciles atomic.Int32
	var slowID int
	for _, slow := range []bool{true, false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slow && strings.HasSuffix(r.URL.Path, "/inbounds/list") {
				slowReconciles.Add(1)
				slowRequests <- struct{}{}
				<-release
			} else if !slow && strings.HasSuffix(r.URL.Path, "/inbounds/list") {
				fastRequests <- struct{}{}
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, "{\"success\":true,\"obj\":[]}")
		}))
		t.Cleanup(srv.Close)
		parsed, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(parsed.Port())
		if err != nil {
			t.Fatal(err)
		}
		node := model.Node{
			Name: fmt.Sprintf("slow=%t", slow), Address: parsed.Hostname(), Port: port,
			Scheme: "http", BasePath: "/", ApiToken: "fixture", TlsVerifyMode: "verify",
			AllowPrivateAddress: true, Enable: true, Status: "online", ConfigDirty: slow,
		}
		if err := database.GetDB().Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		if slow {
			slowID = node.Id
		}
	}
	j := NewNodeTrafficSyncJob()
	first := make(chan struct{})
	go func() { defer close(first); j.Run() }()
	t.Cleanup(func() { unblock(); <-first; j.Close() })
	wait := func(ch <-chan struct{}, which string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not start", which)
		}
	}
	wait(slowRequests, "blocked reconcile")
	wait(fastRequests, "first healthy snapshot")

	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
waiting:
	for {
		select {
		case <-ticker.C:
			j.Run()
		case <-fastRequests:
			if got := slowReconciles.Load(); got != 1 {
				t.Fatalf("slow reconcile started %d times while blocked, want 1", got)
			}
			break waiting
		case <-deadline:
			t.Fatal("the next healthy snapshot was blocked behind a different node's reconciliation")
		}
	}
	unblock()
	wait(slowRequests, "recovered node snapshot")
	if _, _, dirty, _, err := (&service.NodeService{}).NodeSyncState(slowID); err != nil || dirty {
		t.Fatalf("reconcile did not clear the recovered node's dirty flag: dirty=%t err=%v", dirty, err)
	}
}
