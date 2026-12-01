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

	"gorm.io/gorm"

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

func TestNodeTrafficSyncDispatchesWhileTrafficWriterIsBusy(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	db := database.GetDB()
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })

	fetched := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/panel/api/inbounds/list":
			select {
			case fetched <- struct{}{}:
			default:
			}
		case "/panel/api/clients/onlinesByGuid", "/panel/api/clients/lastOnline",
			"/panel/api/clients/activeInbounds", "/panel/api/clients/clientIpsByGuid":
			fmt.Fprint(w, `{"success":true,"obj":{}}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"obj":[]}`)
	}))
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	healthy := model.Node{
		Name: "healthy", Scheme: "http", Address: address.Hostname(), Port: port,
		BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true, Enable: true, Status: "online",
	}
	writerNode := model.Node{Name: "writer peer", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "offline"}
	for _, node := range []*model.Node{&healthy, &writerNode} {
		if err := db.Create(node).Error; err != nil {
			t.Fatal(err)
		}
	}

	parked, release := make(chan struct{}), make(chan struct{})
	var parkOnce atomic.Bool
	const callback = "test:park-node-traffic-writer"
	if err := db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "nodes" && parkOnce.CompareAndSwap(false, true) {
			close(parked)
			<-release
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })

	j := NewNodeTrafficSyncJob()
	writerDone := make(chan struct{})
	var writerErr error
	go func() {
		defer close(writerDone)
		_, writerErr = (&service.InboundService{}).SetRemoteTraffic(writerNode.Id, &runtime.TrafficSnapshot{}, true, false)
	}()
	var runDone chan struct{}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		<-writerDone
		if runDone != nil {
			<-runDone
		}
		j.Close()
	})

	wait := func(c <-chan struct{}, message string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(3 * time.Second):
			t.Fatal(message)
		}
	}
	wait(parked, "the node merge did not occupy the traffic writer")
	runDone = make(chan struct{})
	go func() {
		defer close(runDone)
		j.Run()
	}()
	wait(fetched, "cache pruning blocked the healthy node's snapshot request behind the writer")
	wait(runDone, "the dispatcher did not return while the writer was blocked")
	unblock()
	wait(writerDone, "the node merge did not finish after the writer was released")
	if writerErr != nil {
		t.Fatal(writerErr)
	}
}
