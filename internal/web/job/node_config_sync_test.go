package job

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func initNodeConfigSyncTestDB(t *testing.T) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("node_config_sync")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
}

func TestBlockedNodeConfigAllowsRepeatedDurableAccounting(t *testing.T) {
	initNodeConfigSyncTestDB(t)
	db := database.GetDB()
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	mgr := runtime.NewManager(runtime.LocalDeps{})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })

	const email = "shared@fixture"
	const settings = `{"clients":[{"email":"shared@fixture","id":"11111111-1111-4111-8111-111111111111"}]}`
	var usage atomic.Int64
	var updates atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapTrafficSnapshot)
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			fmt.Fprint(w, `{"success":true,"obj":[{"id":41,"port":18443,"tag":"stable","protocol":"vless"}]}`)
		case "/panel/api/inbounds/update/41":
			updates.Add(1)
			entered <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		case "/panel/api/inbounds/trafficSnapshot":
			wire := runtime.NodeTrafficSnapshotV1{
				Version: 1, Revision: "blocked-config",
				InboundTraffic: []runtime.NodeInboundTraffic{{ID: 41, Up: usage.Load()}},
				Clients:        []runtime.NodeClientTraffic{{ID: 1, InboundID: 41, Email: email, Up: usage.Load(), LastOnline: usage.Load(), Enable: false}},
				OnlineEmails:   []string{email, "unverified"},
			}
			if r.URL.Query().Get("revision") == "" {
				wire.Structure = &runtime.NodeSnapshotStructure{
					Inbounds:    []*model.Inbound{{Id: 41, Tag: "stable", Port: 18443, Protocol: model.VLESS, Settings: settings}},
					Attachments: []runtime.NodeSnapshotAttachment{{InboundID: 41, Email: email}},
				}
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": wire}); err != nil {
				t.Error(err)
			}
		default:
			fmt.Fprint(w, `{"success":true,"obj":[]}`)
		}
	}))
	t.Cleanup(server.Close)
	addr := server.Listener.Addr().(*net.TCPAddr)
	node := &model.Node{
		Name: "blocked-config", Scheme: "http", Address: addr.IP.String(), Port: addr.Port,
		BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true, Enable: true,
		Status: "online", ConfigDirty: true, ConfigDirtyAt: 1, InboundsAdoptedAt: 1,
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	inbound := &model.Inbound{
		UserId: 1, NodeID: &node.Id, Tag: "stable", Port: 18443,
		Protocol: model.VLESS, Enable: true, Settings: settings,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	client := &model.ClientRecord{Email: email, UUID: "11111111-1111-4111-8111-111111111111", Enable: true}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{InboundId: inbound.Id, ClientId: client.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true, Total: 500}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodeClientTraffic{NodeId: node.Id, Email: email}).Error; err != nil {
		t.Fatal(err)
	}
	remote, err := mgr.RemoteFor(node)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.ListInboundOptions(t.Context()); err != nil {
		t.Fatal(err)
	}

	job := NewNodeTrafficSyncJob()
	t.Cleanup(func() {
		close(release)
		job.Close()
	})
	job.Run()
	select {
	case <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("configuration update did not reach the peer")
	}
	waitForAccounting := func() {
		t.Helper()
		for until := time.Now().Add(4 * time.Second); ; {
			job.dispatch.Lock()
			polling := job.polls[node.Id].busy
			job.dispatch.Unlock()
			if !polling {
				return
			}
			if time.Now().After(until) {
				t.Fatal("accounting publication did not finish")
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitForAccounting()
	for _, want := range []int64{100, 175} {
		usage.Store(want)
		job.Run()
		waitForAccounting()
		var got xray.ClientTraffic
		if err := db.Where("email = ?", email).Take(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got.Up != want || got.Total != 500 || !got.Enable {
			t.Fatalf("unexpected accounting while config is blocked: got %+v, want %d bytes and unchanged lifecycle", got, want)
		}
	}
	var baseline model.NodeClientTraffic
	if err := db.Where("node_id = ? AND email = ?", node.Id, email).Take(&baseline).Error; err != nil || baseline.Up != 175 {
		t.Fatalf("baseline=%+v err=%v", baseline, err)
	}
	if got := updates.Load(); got != 1 {
		t.Fatalf("concurrent config requests: %d", got)
	}
	active, speed := job.clientSpeedSnapshot(time.Now())
	if len(active) != 1 || active[0] != email || len(speed) != 1 || speed[0].Email != email || speed[0].Up <= 0 {
		t.Fatalf("delta publication during blocked config: active=%v speed=%+v", active, speed)
	}
	rows, err := job.inboundService.GetActiveClientTraffics(active)
	if err != nil || len(rows) != 1 || rows[0].LastOnline != 175 || rows[0].Up != 175 {
		t.Fatalf("active-client metrics during blocked config: rows=%+v err=%v", rows, err)
	}
	if err := db.Take(inbound, inbound.Id).Error; err != nil || inbound.Up != 175 {
		t.Fatalf("inbound counters stalled: inbound=%+v err=%v", inbound, err)
	}
}

func TestNodeConfigCapacityLeavesAccountingAdmissionAvailable(t *testing.T) {
	initNodeConfigSyncTestDB(t)
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{}))
	t.Cleanup(func() { runtime.SetManager(nil) })
	const nodes = nodeConfigSyncConcurrency + 1
	configCalls := make(chan struct{}, nodes)
	accountingCalls := make(chan struct{}, nodes)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			configCalls <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		case "/panel/api/inbounds/list":
			accountingCalls <- struct{}{}
		}
		fmt.Fprint(w, `{"success":true,"obj":[]}`)
	}))
	t.Cleanup(server.Close)
	addr := server.Listener.Addr().(*net.TCPAddr)
	for i := range nodes {
		node := &model.Node{
			Name: fmt.Sprintf("dirty-%d", i), Scheme: "http", Address: addr.IP.String(), Port: addr.Port,
			BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true, Enable: true,
			Status: "online", ConfigDirty: true, ConfigDirtyAt: 1,
		}
		if err := database.GetDB().Create(node).Error; err != nil {
			t.Fatal(err)
		}
	}
	job := NewNodeTrafficSyncJob()
	t.Cleanup(func() {
		close(release)
		job.Close()
	})
	job.Run()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for range nodeConfigSyncConcurrency {
		select {
		case <-configCalls:
		case <-timer.C:
			t.Fatal("configuration lane did not reach capacity")
		}
	}
	for range nodes {
		select {
		case <-accountingCalls:
		case <-timer.C:
			t.Fatal("saturated configuration lane held up accounting")
		}
	}
	job.dispatch.Lock()
	configInFlight := job.configInFlight
	job.dispatch.Unlock()
	if configInFlight != nodeConfigSyncConcurrency || len(configCalls) != 0 {
		t.Fatal("configuration exceeded its admission cap")
	}
}

// A disabled node keeps its dirty generation but must not pass scheduled config
// admission; dispatchConfig skips it before any worker or poll state is created.
func TestDisabledDirtyNodeConfigIsNotDispatched(t *testing.T) {
	initNodeConfigSyncTestDB(t)
	db := database.GetDB()
	node := &model.Node{
		Name: "disabled-dirty", Scheme: "http", Address: "127.0.0.1", Port: 1,
		BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true, Enable: true,
		Status: "online", ConfigDirty: true, ConfigDirtyAt: 7,
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	node.Enable = false
	mgr := runtime.NewManager(runtime.LocalDeps{})
	job := NewNodeTrafficSyncJob()
	t.Cleanup(job.Close)

	job.dispatch.Lock()
	job.dispatchConfig(mgr, []*model.Node{node}, time.Now())
	configInFlight := job.configInFlight
	_, admitted := job.configs[node.Id]
	job.dispatch.Unlock()

	if configInFlight != 0 {
		t.Fatalf("disabled node started %d config workers", configInFlight)
	}
	if admitted {
		t.Fatal("disabled node was admitted to config polling")
	}
	var stored model.Node
	if err := db.First(&stored, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !stored.ConfigDirty || stored.ConfigDirtyAt != 7 {
		t.Fatalf("disabled dispatch changed the dirty generation: %#v", stored)
	}
}

// Adding a tag to a clean node's selection has nothing to push (#7841): the new inbound arrives
// without a write, and the runtime keeps the tag it learned for one served under another name.
func TestNodeSelectionGrowthImportsWithoutPushing(t *testing.T) {
	for _, tc := range []struct{ name, caps string }{
		{"legacy snapshot", ""},
		{"compact snapshot", wirecodec.CapTrafficSnapshot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initNodeConfigSyncTestDB(t)
			db := database.GetDB()
			service.StartTrafficWriter()
			t.Cleanup(service.StopTrafficWriter)
			mgr := runtime.NewManager(runtime.LocalDeps{})
			runtime.SetManager(mgr)
			t.Cleanup(func() { runtime.SetManager(nil) })

			served := []*model.Inbound{
				{Id: 41, Tag: "deployed-alias", Port: 18443, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[]}`},
				{Id: 42, Tag: "fresh", Port: 18444, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[]}`},
			}
			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, tc.caps)
				var obj any = []any{}
				switch {
				case r.URL.Path == "/panel/api/inbounds/catalog", r.URL.Path == "/panel/api/inbounds/list":
					obj = served
				case r.URL.Path == "/panel/api/inbounds/trafficSnapshot":
					if tc.caps == "" {
						http.NotFound(w, r)
						return
					}
					wire := runtime.NodeTrafficSnapshotV1{Version: 1, Revision: "served", Clients: []runtime.NodeClientTraffic{}}
					if r.URL.Query().Get("revision") == "" {
						wire.Structure = &runtime.NodeSnapshotStructure{Inbounds: served, Attachments: []runtime.NodeSnapshotAttachment{}}
					}
					for _, ib := range served {
						wire.InboundTraffic = append(wire.InboundTraffic, runtime.NodeInboundTraffic{ID: ib.Id})
					}
					obj = wire
				case strings.HasPrefix(r.URL.Path, "/panel/api/inbounds/") && r.Method == http.MethodPost:
					writes.Add(1)
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj}); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			addr := server.Listener.Addr().(*net.TCPAddr)
			const transferState = `{"Guid":"growing-guid","tag":"edge","status":"pending","failures":2}`
			node := &model.Node{
				Name: "growing", Guid: "growing-guid", Scheme: "http", Address: addr.IP.String(), Port: addr.Port,
				BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true, Enable: true, TlsVerifyMode: "verify",
				Status: "online", ConfigDirty: true, ConfigDirtyAt: 1, InboundsAdoptedAt: 1,
				InboundSyncMode: "selected", InboundTags: []string{"desired"},
				TrafficCheckInterval: 300, TrafficFailureThreshold: 5, TrafficProbeTag: "edge", TrafficCheckState: transferState,
			}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.Inbound{
				UserId: 1, NodeID: &node.Id, OriginNodeGuid: node.Guid, Tag: "desired", Port: 18443,
				Protocol: model.VLESS, Enable: true, Settings: `{"clients":[]}`,
			}).Error; err != nil {
				t.Fatal(err)
			}

			job := NewNodeTrafficSyncJob()
			t.Cleanup(job.Close)
			fence, polls := &service.NodeConfigFence{}, &nodePollState{}
			poll := func(times int) {
				t.Helper()
				for range times {
					if err := db.First(node, node.Id).Error; err != nil {
						t.Fatal(err)
					}
					job.syncOne(t.Context(), mgr, node, false, false, 5*time.Second,
						job.inboundService.BeginNodeOnlinePoll(node.Id), polls, 0, fence)
				}
			}
			managed := func() (tags []string) {
				t.Helper()
				if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Order("port").Pluck("tag", &tags).Error; err != nil {
					t.Fatal(err)
				}
				return tags
			}

			job.syncConfig(t.Context(), mgr, node, &nodeConfigPollState{}, fence)
			poll(2)
			remote, err := mgr.RemoteFor(node)
			if err != nil {
				t.Fatal(err)
			}
			aliases := remote.AdoptedInboundAliases()
			if got := managed(); node.ConfigDirty || !slices.Equal(got, []string{"desired"}) || !slices.Equal(aliases, []string{"deployed-alias"}) {
				t.Fatalf("before the save: dirty=%t inbounds=%v aliases=%v", node.ConfigDirty, got, aliases)
			}

			if err := (&service.NodeService{}).UpdateFromRequest(node.Id, &service.NodeMutationRequest{
				Name: node.Name, Scheme: node.Scheme, Address: node.Address, Port: node.Port, BasePath: node.BasePath,
				Enable: true, AllowPrivateAddress: true, TlsVerifyMode: node.TlsVerifyMode,
				InboundSyncMode: "selected", InboundTags: []string{"desired", "fresh"},
			}); err != nil {
				t.Fatal(err)
			}
			poll(2)
			if got := managed(); node.ConfigDirty || !slices.Equal(got, []string{"desired", "fresh"}) {
				t.Fatalf("after the save: dirty=%t inbounds=%v, want both without a push", node.ConfigDirty, got)
			}
			if node.TrafficCheckInterval != 300 || node.TrafficFailureThreshold != 5 || node.TrafficProbeTag != "edge" || node.TrafficCheckState != transferState {
				t.Fatalf("adding a selected inbound changed transfer monitoring: interval=%d threshold=%d tag=%q state=%q",
					node.TrafficCheckInterval, node.TrafficFailureThreshold, node.TrafficProbeTag, node.TrafficCheckState)
			}
			if node.InboundsAdoptedAt == 0 || writes.Load() != 0 {
				t.Fatalf("adopted_at=%d, inbound writes=%d, want adopted without a write", node.InboundsAdoptedAt, writes.Load())
			}
		})
	}
}
