package job

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestAtomicBool_SetThenTakeReturnsTrueOnce(t *testing.T) {
	var a atomicBool
	a.set()
	if !a.takeAndReset() {
		t.Fatal("takeAndReset after set should return true")
	}
	if a.takeAndReset() {
		t.Fatal("second takeAndReset should return false (state was reset)")
	}
}

func TestAtomicBool_ConcurrentSettersExactlyOneTakeWins(t *testing.T) {
	var a atomicBool
	const setters = 100
	const readers = 20

	var wg sync.WaitGroup
	for range setters {
		wg.Go(func() {
			a.set()
		})
	}
	wg.Wait()

	trueCount := 0
	var rwg sync.WaitGroup
	var mu sync.Mutex
	for range readers {
		rwg.Go(func() {
			if a.takeAndReset() {
				mu.Lock()
				trueCount++
				mu.Unlock()
			}
		})
	}
	rwg.Wait()

	if trueCount != 1 {
		t.Fatalf("expected exactly one reader to observe true, got %d", trueCount)
	}
}

// Regression (#6283): a node onboarded in selected mode with an empty tag
// list empties its snapshot via FilterNodeSnapshot before the merge sees it,
// so that sync adopts nothing and must not stamp InboundsAdoptedAt.
func TestSyncCanAdoptInbounds(t *testing.T) {
	cases := []struct {
		name     string
		node     *model.Node
		aliases  []string
		expected bool
	}{
		{"all mode always adopts", &model.Node{InboundSyncMode: "all"}, nil, true},
		{
			"selected with tags adopts",
			&model.Node{InboundSyncMode: "selected", InboundTags: []string{"in-443-tcp"}},
			nil,
			true,
		},
		{
			"selected empty with adopted alias adopts",
			&model.Node{InboundSyncMode: "selected"},
			[]string{"in-443-tcp"},
			true,
		},
		{
			// The reported bug: registering in selected mode and choosing
			// tags afterwards stamped adoption while adopting nothing.
			"selected empty with no aliases adopts nothing",
			&model.Node{InboundSyncMode: "selected"},
			nil,
			false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := syncCanAdoptInbounds(c.node, c.aliases); got != c.expected {
				t.Fatalf("syncCanAdoptInbounds(%+v, %v) = %v, want %v", c.node, c.aliases, got, c.expected)
			}
		})
	}
}

// A selected node serves a managed inbound under a tag its selection does not list. Only the
// stored row says so once the runtime that learned the tag is gone, as after a master restart.
func TestSelectedNodeKeepsInboundServedUnderAnotherTag(t *testing.T) {
	const peerGuid = "renaming-peer"
	const settings = `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"kept@x","enable":true}]}`
	for _, tc := range []struct {
		name, caps, origin string
		// A stored row on the port of the node's inbound outside the selection.
		shadow *model.Inbound
		// The port of one more inbound outside the selection, which the node lists first.
		twinPort int
		want     []string
	}{
		{name: "legacy snapshot", origin: peerGuid, want: []string{"desired", "steady"}},
		{name: "compact snapshot", caps: wirecodec.CapTrafficSnapshot, origin: peerGuid, want: []string{"desired", "steady"}},
		// The same listener now holds another panel's inbound: not the master's row, and not selected.
		{name: "inbound of another origin", origin: "forwarded-from-elsewhere", want: []string{"steady"}},
		{
			name: "a deselected inbound stays out after a rename", origin: peerGuid,
			shadow: &model.Inbound{Tag: "deselected", OriginNodeGuid: peerGuid, Enable: true},
			want:   []string{"desired", "deselected", "steady"},
		},
		{
			name: "a row the node never reported takes over nothing", origin: peerGuid,
			shadow: &model.Inbound{Tag: "planned"},
			want:   []string{"desired", "planned", "steady"},
		},
		// One port can hold a TCP and a UDP inbound of one protocol.
		{name: "two candidates for the renamed inbound stop the sync", origin: peerGuid, twinPort: 18443, want: []string{"desired", "steady"}},
		{name: "an inbound beside a selected one still reported stays out", origin: peerGuid, twinPort: 18445, want: []string{"desired", "steady"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initNodeConfigSyncTestDB(t)
			db := database.GetDB()
			service.StartTrafficWriter()
			t.Cleanup(service.StopTrafficWriter)
			mgr := runtime.NewManager(runtime.LocalDeps{})
			runtime.SetManager(mgr)
			t.Cleanup(func() { runtime.SetManager(nil) })

			renamed := &model.Inbound{Id: 41, Tag: "renamed-on-node", Port: 18443, Protocol: model.VLESS, Enable: true, Settings: settings}
			outside := &model.Inbound{Id: 42, Tag: "outside-selection", Port: 18444, Protocol: model.VLESS, Enable: true, Up: 7, Settings: `{"clients":[]}`}
			// An empty snapshot is never swept against, so the node keeps reporting one selected tag.
			steady := &model.Inbound{Id: 43, Tag: "steady", Port: 18445, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[]}`}
			served := []*model.Inbound{renamed, outside, steady}
			if tc.twinPort != 0 {
				served = slices.Insert(served, 0, &model.Inbound{
					Id: 44, Tag: "twin-outside-selection", Port: tc.twinPort, Protocol: model.VLESS, Enable: true, Up: 7,
					Settings: `{"clients":[{"id":"22222222-2222-4222-8222-222222222222","email":"twin@x","enable":true}]}`,
				})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, tc.caps)
				var obj any = []any{}
				switch r.URL.Path {
				case "/panel/api/inbounds/list":
					listed := slices.Clone(served)
					withStats := *renamed
					withStats.ClientStats = []xray.ClientTraffic{{InboundId: 41, Email: "kept@x", Enable: true}}
					listed[slices.Index(listed, renamed)] = &withStats
					obj = listed
				case "/panel/api/inbounds/trafficSnapshot":
					if tc.caps == "" {
						http.NotFound(w, r)
						return
					}
					wire := runtime.NodeTrafficSnapshotV1{
						Version: 1, Revision: "renamed",
						InboundTraffic: []runtime.NodeInboundTraffic{{ID: 41}, {ID: 42, Up: 7}, {ID: 43}},
						Clients:        []runtime.NodeClientTraffic{{ID: 1, InboundID: 41, Email: "kept@x", Enable: true}},
					}
					if r.URL.Query().Get("revision") == "" {
						wire.Structure = &runtime.NodeSnapshotStructure{
							Inbounds:    served,
							Attachments: []runtime.NodeSnapshotAttachment{{InboundID: 41, Email: "kept@x"}},
						}
					}
					obj = wire
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj}); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			addr := server.Listener.Addr().(*net.TCPAddr)
			node := &model.Node{
				Name: "renaming", Guid: peerGuid, Scheme: "http", Address: addr.IP.String(), Port: addr.Port,
				BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true, Enable: true, TlsVerifyMode: "verify",
				Status: "online", InboundsAdoptedAt: 1, InboundSyncMode: "selected", InboundTags: []string{"desired", "steady", "planned"},
			}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			if tc.shadow != nil {
				tc.shadow.UserId, tc.shadow.NodeID, tc.shadow.Port, tc.shadow.Protocol = 1, &node.Id, 18444, model.VLESS
				if err := db.Create(tc.shadow).Error; err != nil {
					t.Fatal(err)
				}
			}
			central := &model.Inbound{
				UserId: 1, NodeID: &node.Id, OriginNodeGuid: tc.origin, Tag: "desired", Port: 18443,
				Protocol: model.VLESS, Enable: true, Settings: settings,
			}
			if err := db.Create(central).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.Inbound{
				UserId: 1, NodeID: &node.Id, OriginNodeGuid: peerGuid, Tag: "steady", Port: 18445,
				Protocol: model.VLESS, Enable: true, Settings: `{"clients":[]}`,
			}).Error; err != nil {
				t.Fatal(err)
			}
			if err := (&service.ClientService{}).SyncInbound(db, central.Id, []model.Client{{
				ID: "11111111-1111-4111-8111-111111111111", Email: "kept@x", Enable: true,
			}}); err != nil {
				t.Fatal(err)
			}

			job := NewNodeTrafficSyncJob()
			t.Cleanup(job.Close)
			fence, polls := &service.NodeConfigFence{}, &nodePollState{}
			for range 2 {
				if err := db.First(node, node.Id).Error; err != nil {
					t.Fatal(err)
				}
				job.syncOne(t.Context(), mgr, node, false, false, 5*time.Second,
					job.inboundService.BeginNodeOnlinePoll(node.Id), polls, 0, fence)
			}

			var tags []string
			if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Order("port").Pluck("tag", &tags).Error; err != nil {
				t.Fatal(err)
			}
			var attached []string
			if err := db.Table("client_inbounds ci").Joins("JOIN clients c ON c.id = ci.client_id").
				Where("ci.inbound_id = ?", central.Id).Pluck("c.email", &attached).Error; err != nil {
				t.Fatal(err)
			}
			var accounted int64
			if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Select("COALESCE(SUM(up), 0)").Scan(&accounted).Error; err != nil {
				t.Fatal(err)
			}
			wantAttached := []string{"kept@x"}
			if !slices.Contains(tc.want, "desired") {
				wantAttached = nil
			}
			if !slices.Equal(tags, tc.want) || !slices.Equal(attached, wantAttached) || accounted != 0 {
				t.Fatalf("master holds inbounds %v, clients %v on the renamed one, %d bytes from outside the selection; want %v with %v",
					tags, attached, accounted, tc.want, wantAttached)
			}
		})
	}
}
