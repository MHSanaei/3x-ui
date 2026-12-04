package job

import (
	"encoding/json"
	"errors"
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
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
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
			switch {
			case slow && strings.HasSuffix(r.URL.Path, "/inbounds/catalog"):
				slowReconciles.Add(1)
				slowRequests <- struct{}{}
				<-release
			case slow && strings.HasSuffix(r.URL.Path, "/inbounds/list"):
				slowRequests <- struct{}{}
			case !slow && strings.HasSuffix(r.URL.Path, "/inbounds/list"):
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

func TestNodeTrafficSyncAdmitsNextNodeAtCapacityAndCancelsOnClose(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })

	const count = nodeTrafficSyncConcurrency + 1
	var calls [count]atomic.Int32
	started := make(chan int, count*2)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)[0]
		index, err := strconv.Atoi(prefix)
		if err != nil || index < 0 || index >= count {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/inbounds/list") {
			calls[index].Add(1)
			started <- index
			if index == 0 {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			} else {
				<-r.Context().Done()
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"success":true,"obj":[]}`)
	}))
	t.Cleanup(server.Close)
	addr, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(addr.Port())
	if err != nil {
		t.Fatal(err)
	}
	for i := range count {
		node := model.Node{
			Name: fmt.Sprintf("poll-%d", i), Address: addr.Hostname(), Port: port, Scheme: "http",
			BasePath: fmt.Sprintf("/%d/", i), ApiToken: "fixture", TlsVerifyMode: "verify",
			Enable: true, Status: "online", AllowPrivateAddress: true,
		}
		if err := database.GetDB().Create(&node).Error; err != nil {
			t.Fatal(err)
		}
	}
	job := NewNodeTrafficSyncJob()
	t.Cleanup(func() { unblock(); job.Close() })
	job.Run()
	deadline := time.After(2 * time.Second)
	for range nodeTrafficSyncConcurrency {
		select {
		case index := <-started:
			if index == count-1 {
				t.Fatal("node past the concurrency cap started on the first tick")
			}
		case <-deadline:
			t.Fatal("initial poll did not fill its slots")
		}
	}
	unblock()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
waiting:
	for {
		select {
		case <-tick.C:
			job.Run()
		case index := <-started:
			if index != count-1 {
				t.Fatalf("round-robin skipped the waiting node and launched %d", index)
			}
			break waiting
		case <-deadline:
			t.Fatal("waiting node did not get the freed slot")
		}
	}

	closed := make(chan struct{})
	go func() { job.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown waited for the network deadline instead of canceling polls")
	}
	for i := range count {
		if got := calls[i].Load(); got != 1 {
			t.Fatalf("node %d received %d polls during admission and shutdown", i, got)
		}
	}
}

func TestNodeTrafficSyncRejectsSnapshotWhenNodeBecomesIneligible(t *testing.T) {
	for _, action := range []string{"disable", "delete"} {
		t.Run(action, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
			service.StartTrafficWriter()
			t.Cleanup(service.StopTrafficWriter)
			runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
			t.Cleanup(func() { runtime.SetManager(nil) })

			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload any = []any{}
				switch r.URL.Path {
				case "/panel/api/inbounds/list":
					payload = []*model.Inbound{{
						Id: 1, Tag: "in-29443", Port: 29443, Protocol: model.VLESS,
						Settings: `{"clients":[]}`, Enable: true,
					}}
				case "/panel/api/hosts/list":
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": payload})
			}))
			t.Cleanup(server.Close)
			addr, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(addr.Port())
			if err != nil {
				t.Fatal(err)
			}
			node := model.Node{
				Name: "snapshot-in-flight", Scheme: "http", Address: addr.Hostname(), Port: port,
				BasePath: "/", ApiToken: "fixture", TlsVerifyMode: "verify",
				Enable: true, Status: "online", AllowPrivateAddress: true,
			}
			if err := database.GetDB().Create(&node).Error; err != nil {
				t.Fatal(err)
			}
			job := NewNodeTrafficSyncJob()
			t.Cleanup(func() { unblock(); job.Close() })
			job.Run()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("snapshot never passed the initial eligibility check")
			}

			nodes := &service.NodeService{}
			if action == "disable" {
				err = nodes.SetEnable(node.Id, false)
			} else {
				err = nodes.Delete(node.Id)
			}
			if err != nil {
				t.Fatal(err)
			}
			unblock()
			job.workers.Wait()

			var adopted int64
			if err := database.GetDB().Model(&model.Inbound{}).Where("node_id = ?", node.Id).Count(&adopted).Error; err != nil {
				t.Fatal(err)
			}
			if adopted != 0 || len(job.clientSamples) != 0 {
				t.Fatalf("obsolete poll adopted %d inbounds or recorded a speed sample", adopted)
			}
		})
	}
}

func TestNodeTrafficSyncRecoversSlowWarmPeerWithoutBlockingAccounting(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	db := database.GetDB()
	if err := db.Create(&model.Setting{Key: "nodeTrafficFetchTimeout", Value: "1"}).Error; err != nil {
		t.Fatal(err)
	}
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })

	const slow, healthy = "slow@example.test", "healthy@example.test"
	reading, timedOut := make(chan struct{}), make(chan struct{})
	var slowRequests atomic.Int32
	for i, email := range []string{slow, healthy} {
		client := model.Client{Email: email, ID: fmt.Sprintf("00000000-0000-4000-8000-00000000000%d", i+1), Enable: true}
		settings, err := json.Marshal(map[string]any{"clients": []model.Client{client}})
		if err != nil {
			t.Fatal(err)
		}
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
			if !strings.HasSuffix(req.URL.Path, "/trafficSnapshot") {
				fmt.Fprint(w, `{"success":true,"obj":[]}`)
				return
			}
			index := requests.Add(1)
			known := req.URL.Query().Get("revision")
			if email == slow {
				slowRequests.Add(1)
				switch index {
				case 2:
					if known != "one" {
						t.Errorf("warm request lost the revision: %q", known)
					}
					close(reading)
					<-req.Context().Done()
					close(timedOut)
					return
				case 3:
					if known != "one" {
						t.Errorf("retry discarded the warm revision: %q", known)
					}
					timer := time.NewTimer(1200 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-req.Context().Done():
						t.Error("recovery expired at the ordinary deadline")
						return
					}
				}
			}
			revision, usage := "one", int64(0)
			if email == healthy && index > 1 {
				usage = 25
			} else if email == slow && index > 2 {
				revision, usage = "two", 100
			}
			snap := runtime.NodeTrafficSnapshotV1{
				Version: 1, Revision: revision, InboundTraffic: []runtime.NodeInboundTraffic{{ID: 1, Up: usage}},
				Clients: []runtime.NodeClientTraffic{{ID: 1, InboundID: 1, Email: email, Enable: true, Up: usage}},
			}
			if known != revision {
				snap.Structure = &runtime.NodeSnapshotStructure{
					Inbounds:    []*model.Inbound{{Id: 1, Tag: "in-443", Port: 443, Protocol: model.VLESS, Enable: true, Settings: string(settings)}},
					Attachments: []runtime.NodeSnapshotAttachment{{InboundID: 1, Email: email}},
				}
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": snap}); err != nil {
				t.Error(err)
			}
		}))
		t.Cleanup(server.Close)
		u, err := url.Parse(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil {
			t.Fatal(err)
		}
		node := model.Node{
			Name: email, Guid: fmt.Sprintf("peer-%d", i), Address: u.Hostname(), Port: port, BasePath: "/", Scheme: u.Scheme,
			Status: "online", Enable: true, ApiToken: "test", AllowPrivateAddress: true,
		}
		if err := db.Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		remote, err := mgr.RemoteFor(&node)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := remote.ListInboundOptions(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	job := NewNodeTrafficSyncJob()
	t.Cleanup(job.Close)
	usage := func(email string) int64 {
		var traffic xray.ClientTraffic
		if err := db.Where("email = ?", email).Take(&traffic).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatal(err)
			}
			return -1
		}
		return traffic.Up
	}
	wait := func(description string, ready func() bool) {
		t.Helper()
		deadline := time.NewTimer(7 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for !ready() {
			select {
			case <-deadline.C:
				t.Fatal(description)
			case <-tick.C:
				job.Run()
			}
		}
	}
	signaled := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	wait("healthy accounting did not progress during the warm stall", func() bool {
		return signaled(reading) && usage(healthy) == 25
	})
	if signaled(timedOut) || usage(slow) != 0 {
		t.Fatal("healthy accounting only progressed after the stall, or the failed attempt changed counters")
	}
	wait("the slow peer never recovered with its changed revision", func() bool { return usage(slow) == 100 })
	wait("no follow-up poll checked the same cumulative counters", func() bool { return slowRequests.Load() >= 4 })
	job.workers.Wait()
	job.Close()
	if usage(slow) != 100 || usage(healthy) != 25 {
		t.Fatalf("accounting duplicated a delta after warm recovery: slow=%d healthy=%d", usage(slow), usage(healthy))
	}
}
