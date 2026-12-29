package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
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
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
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
	reconcileStarted := make(chan struct{})
	var recoveredSnapshots atomic.Int32
	fastRequests := make(chan struct{}, 8)
	var slowReconciles atomic.Int32
	var slowID int
	for _, slow := range []bool{true, false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case slow && strings.HasSuffix(r.URL.Path, "/inbounds/catalog"):
				if slowReconciles.Add(1) == 1 {
					close(reconcileStarted)
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			case slow && strings.HasSuffix(r.URL.Path, "/inbounds/list"):
				select {
				case <-release:
					recoveredSnapshots.Add(1)
				default:
				}
			case !slow && strings.HasSuffix(r.URL.Path, "/inbounds/list"):
				select {
				case fastRequests <- struct{}{}:
				default:
				}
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
	wait(reconcileStarted, "blocked reconcile")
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
	recoveryDeadline := time.After(2 * time.Second)
	for {
		_, _, dirty, _, err := (&service.NodeService{}).NodeSyncState(slowID)
		if err != nil {
			t.Fatal(err)
		}
		if !dirty && recoveredSnapshots.Load() > 0 {
			return
		}
		select {
		case <-recoveryDeadline:
			t.Fatalf("slow node did not recover: dirty=%t snapshots after release=%d", dirty, recoveredSnapshots.Load())
		case <-ticker.C:
			j.Run()
		}
	}
}

func TestNodeTrafficSyncDispatchesWhileTrafficWriterIsBusy(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	db := database.GetDB()
	process := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(process))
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
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := service.WaitRemoteDepletionDispatch(ctx); err != nil {
			t.Errorf("join remote depletion dispatch: %v", err)
		}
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

func TestSnapshotPollWarnsForMoveStampAndPreparationDatabaseErrors(t *testing.T) {
	for _, stage := range []string{"move_stamp", "authority"} {
		t.Run(stage, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
			db := database.GetDB()
			var fetched atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
				if strings.HasSuffix(r.URL.Path, "/trafficSnapshot") {
					fetched.Add(1)
					fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
					return
				}
				fmt.Fprint(w, `{"success":true,"obj":[]}`)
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
				Id: 10201, Name: "private endpoint fixture", Enable: true, Status: "online",
				Address: u.Hostname(), Port: port, Scheme: u.Scheme, ApiToken: "fixture", AllowPrivateAddress: true,
			}
			if err := db.Create(&node).Error; err != nil {
				t.Fatal(err)
			}
			mgr := runtime.NewManager(runtime.LocalDeps{})
			remote, err := mgr.RemoteFor(&node)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := remote.ListInboundOptions(t.Context()); err != nil {
				t.Fatal(err)
			}
			const callback = "test_snapshot_read_failure"
			failure := errors.New("private database diagnostic")
			switch stage {
			case "move_stamp":
				row := db.Callback().Row()
				if err := row.Before("gorm:row").Register(callback, func(tx *gorm.DB) {
					if tx.Statement.Table == "inbound_move_jobs" {
						_ = tx.AddError(failure)
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = row.Remove(callback) })
			case "authority":
				query := db.Callback().Query()
				if err := query.Before("gorm:query").Register(callback, func(tx *gorm.DB) {
					if tx.Statement.Table == "nodes" && slices.Contains(tx.Statement.Selects, "config_dirty_at") &&
						snapshotdiag.From(tx.Statement.Context) != nil {
						_ = tx.AddError(failure)
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = query.Remove(callback) })
			}
			job := NewNodeTrafficSyncJob()
			t.Cleanup(job.Close)
			state := &nodePollState{}
			state.snapshotSampling.Select(time.Now()) // A success just used the ordinary slot.
			for range 5 {
				job.syncOne(t.Context(), mgr, &node, false, false, time.Second, xray.NodeOnlinePoll{}, state, 0)
			}
			warnings := 0
			for _, entry := range logger.GetLogs(100, "WARNING") {
				if !strings.Contains(entry, "node_id=10201 trace=") ||
					!strings.Contains(entry, "phase="+stage+" result=database") {
					continue
				}
				warnings++
				if strings.Contains(entry, failure.Error()) || strings.Contains(entry, node.Name) ||
					strings.Contains(entry, "fetch_total_ms=missing") {
					t.Fatalf("unsafe or incomplete warning: %s", entry)
				}
			}
			if warnings != 3 || fetched.Load() != 0 || !state.lastAccounting.IsZero() || state.consecutiveSnapshotFailures != 0 {
				t.Fatalf("warnings=%d fetches=%d accounting=%v transport_failures=%d", warnings, fetched.Load(), state.lastAccounting, state.consecutiveSnapshotFailures)
			}
		})
	}
}

func TestSnapshotWorkerSaturationBoundsHealthyObservationGaps(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	db := database.GetDB()
	if err := db.Create(&model.Setting{Key: "nodeTrafficFetchTimeout", Value: "1"}).Error; err != nil {
		t.Fatal(err)
	}
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	mgr := runtime.NewManager(runtime.LocalDeps{})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })

	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var blocked atomic.Bool
	var timedOut atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
		if strings.HasSuffix(req.URL.Path, "/trafficSnapshot") {
			if blocked.Load() && strings.HasPrefix(req.URL.Path, "/slow/") {
				select {
				case <-req.Context().Done():
					timedOut.Add(1)
					return
				case <-release:
				}
			}
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"obj":[]}`)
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
	const slow = nodeTrafficSyncConcurrency
	const healthy = 2
	nodes := make([]model.Node, 0, slow+healthy)
	for i := range slow + healthy {
		base := "/slow/"
		if i >= slow {
			base = "/healthy/"
		}
		node := model.Node{
			Name: fmt.Sprintf("peer-%d", i), Address: u.Hostname(), Port: port, Scheme: u.Scheme,
			BasePath: base, ApiToken: "fixture", Enable: true, Status: "online", AllowPrivateAddress: true,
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
		if _, err := remote.FetchTrafficSnapshot(t.Context()); err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, node)
	}
	blocked.Store(true)
	job := NewNodeTrafficSyncJob()
	t.Cleanup(func() { unblock(); job.Close() })
	begin := time.Now()
	job.Run()
	job.dispatch.Lock()
	firstInFlight := job.inFlight
	job.dispatch.Unlock()
	if firstInFlight != slow {
		t.Fatalf("fixture did not saturate all worker slots: %d", firstInFlight)
	}
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	var timestamps [healthy]time.Time
	var samples [healthy]int
	var maxFirst, maxGap time.Duration
	for samples[0] < 2 || samples[1] < 2 {
		select {
		case <-deadline.C:
			t.Fatalf("healthy peers starved, samples=%v", samples)
		case <-tick.C:
		}
		job.dispatch.Lock()
		for i, node := range nodes[slow:] {
			if state := job.polls[node.Id]; state != nil && !state.busy && state.lastAccounting.After(timestamps[i]) {
				if samples[i] == 0 {
					maxFirst = max(maxFirst, state.lastAccounting.Sub(begin))
				} else {
					maxGap = max(maxGap, state.lastAccounting.Sub(timestamps[i]))
				}
				timestamps[i] = state.lastAccounting
				samples[i]++
			}
		}
		job.dispatch.Unlock()
		job.Run()
	}
	if timedOut.Load() < 2 || maxFirst > 3500*time.Millisecond || maxGap > 3500*time.Millisecond {
		t.Fatalf("unexpected saturation measurements: timeouts=%d first=%v gap=%v", timedOut.Load(), maxFirst, maxGap)
	}
	t.Logf("saturated fleet (%d slow, %d healthy): max first accounting=%v max healthy gap=%v", slow, healthy, maxFirst, maxGap)

	unblock()
	recovered := make(map[int]bool, slow)
	for len(recovered) < slow {
		job.dispatch.Lock()
		for _, node := range nodes[:slow] {
			if state := job.polls[node.Id]; state != nil && !state.busy && state.lastAccounting.After(begin) {
				recovered[node.Id] = true
			}
		}
		job.dispatch.Unlock()
		if len(recovered) == slow {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("%d/%d slow peers recovered after release", len(recovered), slow)
		case <-tick.C:
			job.Run()
		}
	}
}

func TestNodeTrafficSyncKeepsConfigDirtyAfterInboundPreparationFailure(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	db := database.GetDB()
	mgr := runtime.NewManager(runtime.LocalDeps{})

	var updates, deletes, unexpectedWrites atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog", "/panel/api/inbounds/list":
			fmt.Fprint(w, `{"success":true,"obj":[{"id":41,"tag":"current"},{"id":42,"tag":"deployed-alias","port":18444,"protocol":"vless"},{"id":43,"tag":"obsolete"}]}`)
		case "/panel/api/inbounds/update/41":
			updates.Add(1)
			var settings struct {
				Fallbacks []struct{ Dest string }
			}
			if err := json.Unmarshal([]byte(r.FormValue("settings")), &settings); err != nil ||
				len(settings.Fallbacks) != 1 || settings.Fallbacks[0].Dest != "8080" {
				t.Errorf("push is missing the managed fallback: %+v, %v", settings, err)
			}
			fmt.Fprint(w, `{"success":true}`)
		case "/panel/api/inbounds/del/43":
			deletes.Add(1)
			fmt.Fprint(w, `{"success":true}`)
		case "/panel/api/inbounds/add", "/panel/api/inbounds/update/42", "/panel/api/inbounds/del/41", "/panel/api/inbounds/del/42":
			unexpectedWrites.Add(1)
			// A successful reply would let a fail-open reconcile clear the dirty flag.
			fmt.Fprint(w, `{"success":true}`)
		default:
			// Keep snapshot accounting out of this reconciliation test.
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	node := &model.Node{
		Name: "prep-failure", Guid: "origin-guid", Address: u.Hostname(), Port: port, Scheme: "http",
		BasePath: "/", ApiToken: "fixture", TlsVerifyMode: "verify", AllowPrivateAddress: true,
		Enable: true, Status: "online", ConfigDirty: true, ConfigDirtyAt: 1, InboundsAdoptedAt: 1,
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	inbounds := []model.Inbound{
		{Tag: "current", Port: 18443, OriginNodeGuid: node.Guid},
		{Tag: "renamed", Port: 18444, OriginNodeGuid: node.Guid},
	}
	for i := range inbounds {
		ib := &inbounds[i]
		ib.NodeID, ib.Protocol, ib.Enable = &node.Id, model.VLESS, true
		ib.Settings = `{"clients":[],"decryption":"none"}`
		ib.StreamSettings = `{"network":"tcp","security":"tls"}`
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.InboundFallback{MasterId: inbounds[0].Id, Dest: "8080"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodePendingInboundDelete{NodeId: node.Id, RemoteId: 43, Tag: "obsolete"}).Error; err != nil {
		t.Fatal(err)
	}
	var failPreparation atomic.Bool
	failPreparation.Store(true)
	failure := errors.New("injected fallback query failure")
	const callback = "test:fail_fallback_preparation"
	query := db.Callback().Query()
	if err := query.Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbound_fallbacks" && failPreparation.Load() {
			_ = tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = query.Remove(callback) })

	job := NewNodeTrafficSyncJob()
	t.Cleanup(job.Close)
	state := &nodeConfigPollState{}
	fence := &service.NodeConfigFence{}
	sync := func() {
		t.Helper()
		job.syncConfig(t.Context(), mgr, node, state, fence)
		if err := db.First(node, node.Id).Error; err != nil {
			t.Fatal(err)
		}
	}
	rt, err := mgr.RemoteFor(node)
	if err != nil {
		t.Fatal(err)
	}
	sync()
	if !node.ConfigDirty || updates.Load() != 0 || deletes.Load() != 1 || unexpectedWrites.Load() != 0 {
		t.Fatalf("failed preparation: dirty=%t, updates=%d, obsolete deletes=%d, unexpected writes=%d",
			node.ConfigDirty, updates.Load(), deletes.Load(), unexpectedWrites.Load())
	}
	if aliases := rt.AdoptedInboundAliases(); len(aliases) != 0 {
		t.Fatalf("adopted aliases with failed preparation: %v", aliases)
	}

	failPreparation.Store(false)
	sync()
	aliases := rt.AdoptedInboundAliases()
	if node.ConfigDirty || updates.Load() != 1 || unexpectedWrites.Load() != 0 || !slices.Equal(aliases, []string{"deployed-alias"}) {
		t.Fatalf("after recovery: dirty=%t, updates=%d, unexpected writes=%d, aliases=%v",
			node.ConfigDirty, updates.Load(), unexpectedWrites.Load(), aliases)
	}
}

// Verify syncOne cooldown suppression preserves resets/globals and uses manifest ObservedAt (#7646).
func TestNodeTrafficSyncCooldownAndManifestObservedAt(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	db := database.GetDB()
	process := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(process))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	mgr := runtime.NewManager(runtime.LocalDeps{})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })

	if err := db.Create(&model.Setting{Key: "panelGuid", Value: "master-7646-guid"}).Error; err != nil {
		t.Fatal(err)
	}

	var (
		snapshotReqs  atomic.Int32
		resetReqs     atomic.Int32
		pushGlobalReq atomic.Int32
		serveMode     atomic.Int32 // 0 = oversize (non-split peer), 1 = split with delayed part
		manifestAt    atomic.Int64
		partDoneAt    atomic.Int64
	)
	tok := strings.Repeat("d", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMode.Load() == 0 {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapTrafficSnapshot)
		} else {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapTrafficSnapshot+","+wirecodec.CapTrafficSnapshotStructureParts)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/inbounds/catalog"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
		case strings.HasSuffix(r.URL.Path, "/inbounds/trafficSnapshot"):
			snapshotReqs.Add(1)
			if serveMode.Load() == 0 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", strconv.Itoa((64<<20)+1024))
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Query().Get("structureMode") == "" && r.URL.Query().Get("structurePart") == "" {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", strconv.Itoa((64<<20)+1024))
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Query().Get("structurePart") != "" {
				time.Sleep(120 * time.Millisecond)
				partDoneAt.Store(time.Now().UnixMilli())
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(wirecodec.SnapshotPartTokenHeader, tok)
				_, _ = w.Write([]byte(`{"success":true,"obj":{"id":7,"tag":"split-job-tag","enable":true,"protocol":"vless","port":46401,"settings":"{\"clients\":[]}","originNodeGuid":"split-peer-guid"}}`))
				return
			}
			manifestAt.Store(time.Now().UnixMilli())
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"obj":{"version":1,"revision":"rev-split-1","structureRevision":"` + strings.Repeat("b", 64) + `","structure":{"inboundRefs":[{"id":7,"token":"` + tok + `"}],"attachments":[]},"inboundTraffic":[{"id":7,"tag":"split-job-tag","up":10,"down":20}],"clients":[],"onlineTree":{"split-peer-guid":["alice@test"]},"activeInboundTree":{"split-peer-guid":["split-job-tag"]}}}`))
		case strings.HasSuffix(r.URL.Path, "/inbounds/pushClientTraffics"):
			pushGlobalReq.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		case strings.Contains(r.URL.Path, "/clients/bulkResetTraffic"), strings.Contains(r.URL.Path, "/clients/resetTraffic/"):
			resetReqs.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"obj":{}}`))
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	node := &model.Node{
		Name: "cooldown-peer", Guid: "split-peer-guid", Address: u.Hostname(), Port: port,
		Scheme: "http", BasePath: "/", ApiToken: "fixture", Enable: true, Status: "online",
		AllowPrivateAddress: true, InboundSyncMode: "all",
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	// Seed a pending reset + client traffic so DeliverNodeResets and pushGlobals execute.
	hostOwedClient(t, node.Id, "alice@test")
	if err := db.Create(&model.NodePendingReset{NodeId: node.Id, Email: "alice@test"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: "alice@test", Enable: true, Up: 100}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodeClientTraffic{NodeId: node.Id, Email: "alice@test", Up: 100}).Error; err != nil {
		t.Fatal(err)
	}

	rt, err := mgr.RemoteFor(node)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ListInboundOptions(t.Context()); err != nil {
		t.Fatal(err)
	}

	job := NewNodeTrafficSyncJob()
	t.Cleanup(job.Close)
	state := &nodePollState{}

	// Poll 1: hits 64 MiB size_limit, logs warning, enters cooldown, still delivers resets & pushes globals.
	poll1 := job.inboundService.BeginNodeOnlinePoll(node.Id)
	job.syncOne(t.Context(), mgr, node, false, true, 5*time.Second, poll1, state, 0)
	if snapshotReqs.Load() != 1 || state.consecutiveSnapshotFailures != 1 || state.snapshotSampling.Failures() != 1 {
		t.Fatalf("after Poll 1: reqs=%d consecutive=%d sampling=%d", snapshotReqs.Load(), state.consecutiveSnapshotFailures, state.snapshotSampling.Failures())
	}
	if resetReqs.Load() != 1 || pushGlobalReq.Load() != 1 {
		t.Fatalf("Poll 1 skipped resets/globals: resets=%d globals=%d", resetReqs.Load(), pushGlobalReq.Load())
	}

	// Poll 2 during cooldown: zero snapshot HTTP requests, no streak bump, still fails online poll & runs pushGlobals.
	if err := db.Create(&model.NodePendingReset{NodeId: node.Id, Email: "alice@test"}).Error; err != nil {
		t.Fatal(err)
	}
	poll2 := job.inboundService.BeginNodeOnlinePoll(node.Id)
	job.syncOne(t.Context(), mgr, node, false, true, 5*time.Second, poll2, state, 0)
	if snapshotReqs.Load() != 1 {
		t.Fatalf("cooldown poll issued snapshot HTTP request: total=%d", snapshotReqs.Load())
	}
	if state.consecutiveSnapshotFailures != 1 || state.snapshotSampling.Failures() != 1 {
		t.Fatalf("cooldown poll mutated failure counters: consecutive=%d sampling=%d", state.consecutiveSnapshotFailures, state.snapshotSampling.Failures())
	}
	if resetReqs.Load() != 2 || pushGlobalReq.Load() != 2 {
		t.Fatalf("cooldown poll skipped resets/globals: resets=%d globals=%d", resetReqs.Load(), pushGlobalReq.Load())
	}
	if obs := process.GetNodeOnlineObservations(time.Now())[node.Id]; obs.Failure == "" {
		t.Fatalf("cooldown poll did not mark online poll failed: %+v", obs)
	}

	// Switch peer to split-capable fresh remote and verify ObservedAt reflects manifest receipt, not delayed part finish.
	serveMode.Store(1)
	mgr2 := runtime.NewManager(runtime.LocalDeps{})
	runtime.SetManager(mgr2)
	rt2, err := mgr2.RemoteFor(node)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt2.ListInboundOptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Poll 3 discovers oversize V1 and flips split mode; Poll 4 fetches split manifest + delayed part.
	state2 := &nodePollState{}
	poll3 := job.inboundService.BeginNodeOnlinePoll(node.Id)
	job.syncOne(t.Context(), mgr2, node, false, false, 5*time.Second, poll3, state2, 0)
	poll4 := job.inboundService.BeginNodeOnlinePoll(node.Id)
	job.syncOne(t.Context(), mgr2, node, false, false, 5*time.Second, poll4, state2, 0)
	obs := process.GetNodeOnlineObservations(time.Now())[node.Id]
	if obs.Status != "fresh" || obs.ObservedAt == 0 {
		t.Fatalf("split poll online observation = %+v, want fresh with ObservedAt", obs)
	}
	if obs.ObservedAt >= partDoneAt.Load() || obs.ObservedAt < manifestAt.Load()-5 {
		t.Fatalf("ObservedAt=%d not anchored to manifest receipt (manifestAt=%d, partDoneAt=%d)", obs.ObservedAt, manifestAt.Load(), partDoneAt.Load())
	}
}
