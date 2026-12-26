package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type fakeScopedImportPeer struct {
	mu          sync.Mutex
	guid        string
	caps        string
	revision    string
	inbounds    []*model.Inbound
	attachments []runtime.NodeSnapshotAttachment
	clients     []runtime.NodeClientTraffic
	hosts       []*entity.HostGroup
	proofFn     func(inboundID int, req runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof
	onProofCall func()

	writeRPCs atomic.Int32
	proofRPCs atomic.Int32
	snapRPCs  atomic.Int32
	pushCalls []string
}

func (p *fakeScopedImportPeer) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		caps := p.caps
		p.mu.Unlock()
		if caps != "" {
			w.Header().Set(wirecodec.CapsHeader, caps)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/server/status"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": map[string]any{"panelGuid": p.guid}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/inbounds/catalog"):
			p.mu.Lock()
			opts := make([]runtime.RemoteInboundOption, 0, len(p.inbounds))
			for _, ib := range p.inbounds {
				opts = append(opts, runtime.RemoteInboundOption{
					Id:       ib.Id,
					Tag:      ib.Tag,
					Remark:   ib.Remark,
					Protocol: ib.Protocol,
					Port:     ib.Port,
				})
			}
			p.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": opts})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/inbounds/trafficSnapshot"):
			p.snapRPCs.Add(1)
			p.mu.Lock()
			inTraffic := make([]runtime.NodeInboundTraffic, 0, len(p.inbounds))
			for _, ib := range p.inbounds {
				inTraffic = append(inTraffic, runtime.NodeInboundTraffic{ID: ib.Id, Up: ib.Up, Down: ib.Down})
			}
			snap := runtime.NodeTrafficSnapshotV1{
				Version:           1,
				Revision:          p.revision,
				StructureRevision: p.revision,
				Structure: &runtime.NodeSnapshotStructure{
					Inbounds:    p.inbounds,
					Attachments: p.attachments,
				},
				InboundTraffic: inTraffic,
				Clients:        p.clients,
			}
			p.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": snap})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/hosts/list"):
			p.mu.Lock()
			hosts := p.hosts
			p.mu.Unlock()
			if hosts == nil {
				hosts = []*entity.HostGroup{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": hosts})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/scopedImportProof"):
			p.proofRPCs.Add(1)
			if p.onProofCall != nil {
				p.onProofCall()
			}
			parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/scopedImportProof"), "/")
			ibID, _ := strconv.Atoi(parts[len(parts)-1])
			var req runtime.ScopedInboundImportProofRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			p.mu.Lock()
			fn := p.proofFn
			p.mu.Unlock()
			var proof runtime.ScopedInboundImportProof
			if fn != nil {
				proof = fn(ibID, req)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": proof})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/inbounds/list"):
			p.mu.Lock()
			inbs := p.inbounds
			p.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": inbs})
		case r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/inbounds/add") || strings.Contains(r.URL.Path, "/inbounds/update/")):
			p.writeRPCs.Add(1)
			p.mu.Lock()
			p.pushCalls = append(p.pushCalls, r.URL.Path)
			p.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": map[string]any{"id": 99, "tag": "in-c"}})
		default:
			p.writeRPCs.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": map[string]any{}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func makeValidScopedProof(peer *fakeScopedImportPeer, ib *model.Inbound, proofClients []runtime.ScopedImportProofClient, hostCount int) runtime.ScopedInboundImportProof {
	statByEmail := make(map[string]runtime.NodeClientTraffic, len(peer.clients))
	for _, c := range peer.clients {
		statByEmail[c.Email] = c
	}
	digestClients := make([]runtime.ScopedImportProofDigestClient, 0, len(proofClients))
	for _, pc := range proofClients {
		st := statByEmail[pc.Email]
		digestClients = append(digestClients, runtime.ScopedImportProofDigestClient{
			Email:        pc.Email,
			CreatedAt:    pc.CreatedAt,
			SubID:        pc.SubID,
			Enable:       st.Enable,
			Up:           st.Up,
			Down:         st.Down,
			Total:        st.Total,
			ExpiryTime:   st.ExpiryTime,
			Reset:        st.Reset,
			ResetDay:     st.ResetDay,
			ResetWeekday: st.ResetWeekday,
			ResetMax:     st.ResetMax,
			ResetCount:   st.ResetCount,
		})
	}
	adoptableHosts := adoptableHostGroups(peer.hosts)
	projectedHosts, _ := adoptedHostRows(adoptableHosts, ib.Id, 0, maxAdoptedHostRows)
	hostDigest := runtime.ComputeScopedImportHostProjectionDigest(projectedHosts)
	digest := runtime.ComputeScopedInboundProofDigest(runtime.ScopedImportProofDigestInput{
		ReceiverGuid:          peer.guid,
		InboundID:             ib.Id,
		Tag:                   ib.Tag,
		Enable:                ib.Enable,
		Listen:                ib.Listen,
		Port:                  ib.Port,
		Protocol:              string(ib.Protocol),
		Remark:                ib.Remark,
		Up:                    ib.Up,
		Down:                  ib.Down,
		Total:                 ib.Total,
		ExpiryTime:            ib.ExpiryTime,
		Settings:              ib.Settings,
		StreamSettings:        ib.StreamSettings,
		Sniffing:              ib.Sniffing,
		TrafficReset:          ib.TrafficReset,
		TrafficResetDay:       ib.TrafficResetDay,
		LastTrafficResetTime:  ib.LastTrafficResetTime,
		PreserveClientTraffic: ib.PreservesClientTraffic(),
		ShareAddrStrategy:     ib.ShareAddrStrategy,
		ShareAddr:             ib.ShareAddr,
		SubSortIndex:          ib.SubSortIndex,
		ExcludeFromSub:        ib.ExcludeFromSub,
		DisableFlow:           ib.DisableFlow,
		HostCount:             hostCount,
		HostDigest:            hostDigest,
		Clients:               digestClients,
	})
	return runtime.ScopedInboundImportProof{
		Eligible:         true,
		ReceiverGuid:     peer.guid,
		InboundID:        ib.Id,
		Tag:              ib.Tag,
		SnapshotRevision: peer.revision,
		ClientCount:      len(proofClients),
		HostCount:        hostCount,
		MembershipDigest: digest,
		Clients:          proofClients,
	}
}

func makeScopedImportNode(t *testing.T, db *gorm.DB, srv *httptest.Server, name, guid string, tags []string, dirtyAt int64) model.Node {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	n := model.Node{
		Name:                name,
		Guid:                guid,
		Scheme:              u.Scheme,
		Address:             u.Hostname(),
		Port:                port,
		BasePath:            "/",
		ApiToken:            "tok-" + name,
		Enable:              true,
		Status:              "online",
		AllowPrivateAddress: true,
		InboundSyncMode:     "selected",
		InboundTags:         tags,
		ConfigDirty:         true,
		ConfigDirtyAt:       dirtyAt,
		InboundsAdoptedAt:   0,
	}
	if err := db.Create(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func TestScopedSelectedInboundImportPositiveAndHandoff(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	c1Email, c2Email := "disjoint-c1@example.test", "disjoint-c2@example.test"
	c1Created, c2Created := int64(1710000001000), int64(1710000002000)
	cSettings := fmt.Sprintf(`{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":%q,"enable":true,"flow":"xtls-rprx-vision","subId":"sub-c1","totalGB":104857600,"expiryTime":1893456000000,"reset":30,"created_at":%d},{"id":"22222222-2222-4222-8222-222222222222","email":%q,"enable":true,"subId":"sub-c2","totalGB":209715200,"created_at":%d}],"decryption":"none","fallbacks":[]}`,
		c1Email, c1Created, c2Email, c2Created)

	ibA := &model.Inbound{Id: 10, Tag: "in-a", Remark: "A", Enable: true, Listen: "0.0.0.0", Port: 44301, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`}
	ibB := &model.Inbound{Id: 11, Tag: "in-b", Remark: "B", Enable: true, Listen: "0.0.0.0", Port: 44302, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`}
	ibC := &model.Inbound{
		Id: 12, Tag: "in-c", Remark: "Populated C", Enable: true, Listen: "0.0.0.0", Port: 44303, Protocol: model.VLESS,
		Up: 7000, Down: 9000, Settings: cSettings, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
	}

	peer := &fakeScopedImportPeer{
		guid:     "peer-guid-scoped-1",
		caps:     wirecodec.NodeCaps,
		revision: strings.Repeat("a", 64),
		inbounds: []*model.Inbound{ibA, ibB, ibC},
		attachments: []runtime.NodeSnapshotAttachment{
			{InboundID: 12, Email: c1Email},
			{InboundID: 12, Email: c2Email},
		},
		clients: []runtime.NodeClientTraffic{
			{ID: 101, InboundID: 12, Email: c1Email, Enable: true, Up: 3000, Down: 4000, Total: 104857600, ExpiryTime: 1893456000000, Reset: 30, ResetCount: 2, LastOnline: 1710000100000},
			{ID: 102, InboundID: 12, Email: c2Email, Enable: true, Up: 4000, Down: 5000, Total: 209715200, ResetCount: 1, LastOnline: 1710000200000},
		},
		hosts: []*entity.HostGroup{
			{GroupId: "hg-c", InboundIds: []int{12}, Remark: "cdn-c", Hosts: []string{"cdn.example.test:443"}},
		},
	}
	proofClients := []runtime.ScopedImportProofClient{
		{Email: c1Email, CreatedAt: c1Created, SubID: "sub-c1"},
		{Email: c2Email, CreatedAt: c2Created, SubID: "sub-c2"},
	}
	peer.proofFn = func(id int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
		return makeValidScopedProof(peer, ibC, proofClients, 1)
	}
	srv := peer.server(t)

	const dirtyAt = int64(1700000000000)
	node1 := makeScopedImportNode(t, db, srv, "edge-1", peer.guid, []string{"in-a", "in-b", "in-c"}, dirtyAt)
	node2 := makeScopedImportNode(t, db, srv, "edge-2", "peer-guid-scoped-2", []string{"in-a"}, dirtyAt)

	// Seed existing master inbounds A and B on node1, plus 211+271 = 482 quarantined tickets.
	for _, existing := range []model.Inbound{
		{UserId: 1, NodeID: &node1.Id, OriginNodeGuid: node1.Guid, Tag: "in-a", Listen: "0.0.0.0", Port: 44301, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`},
		{UserId: 1, NodeID: &node1.Id, OriginNodeGuid: node1.Guid, Tag: "in-b", Listen: "0.0.0.0", Port: 44302, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`},
	} {
		if err := db.Create(&existing).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		for i := range 211 {
			if err := tx.Create(&model.NodePendingClientDelete{
				NodeId: node1.Id, Email: fmt.Sprintf("q1-%03d@example.test", i), Generation: fmt.Sprintf("g1-%d", i),
				Identity: strings.Repeat("1", 64), QueuedAt: 1700000000000 + int64(i), RecoveryState: "receiver_identity_mismatch",
			}).Error; err != nil {
				return err
			}
		}
		for i := range 271 {
			if err := tx.Create(&model.NodePendingClientDelete{
				NodeId: node2.Id, Email: fmt.Sprintf("q2-%03d@example.test", i), Generation: fmt.Sprintf("g2-%d", i),
				Identity: strings.Repeat("2", 64), QueuedAt: 1700000000000 + int64(i), RecoveryState: "receiver_identity_mismatch",
			}).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate failed reconcile having left the node in awaitingObservation phase.
	fence := &NodeConfigFence{}
	awaitPhase := &nodeConfigPhase{awaitingObservation: true}
	fence.phase.Store(awaitPhase)
	mgr := runtime.NewManager(runtime.LocalDeps{})

	// Capture an in-flight pre-import scheduled poll with lower counters before the scoped import commits.
	preImportAuth, err := fence.Capture(t.Context(), &node1)
	if err != nil {
		t.Fatal(err)
	}
	preImportMove, err := ReadNodeMovePollStamp(t.Context(), node1.Id)
	if err != nil {
		t.Fatal(err)
	}
	preImportSnap := &runtime.TrafficSnapshot{
		StructuralRevision: strings.Repeat("0", 64),
		Inbounds: []*model.Inbound{
			{
				Id: 12, Tag: "in-c", Protocol: model.VLESS, Port: 44303, Settings: cSettings,
				ClientStats: []xray.ClientTraffic{{InboundId: 12, Email: c1Email, Enable: true, Up: 2000, Down: 3500}},
			},
		},
	}

	res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node1.Id, NodeScopedInboundImportRequest{
		RemoteInboundID: 12,
		Tag:             "in-c",
	}, fence)
	if err != nil {
		t.Fatalf("ImportSelectedNodeInboundWithFence: %v", err)
	}
	if res.Outcome != ScopedImportOutcomeImported || res.CentralInboundId <= 0 || res.ClientCount != 2 {
		t.Fatalf("unexpected import result: %+v", res)
	}
	if peer.writeRPCs.Load() != 0 {
		t.Fatalf("scoped import triggered %d remote write RPCs, want 0", peer.writeRPCs.Load())
	}

	// Verify durable materialization: inbound, hosts, clients (with exact CreatedAt/SubID/Flow),
	// ClientTraffic, NodeClientTraffic baselines, and persisted NodeDeliveredFp.
	var adoptedIb model.Inbound
	if err := db.Where("id = ?", res.CentralInboundId).First(&adoptedIb).Error; err != nil {
		t.Fatal(err)
	}
	if adoptedIb.Tag != "in-c" || adoptedIb.NodeDeliveredFp == "" || adoptedIb.OriginNodeGuid != peer.guid {
		t.Fatalf("adopted inbound = %+v", adoptedIb)
	}
	var hostCount int64
	if err := db.Model(&model.Host{}).Where("inbound_id = ?", adoptedIb.Id).Count(&hostCount).Error; err != nil || hostCount != 1 {
		t.Fatalf("adopted hostCount = %d err=%v, want 1", hostCount, err)
	}
	var rec1 model.ClientRecord
	if err := db.Where("email = ?", c1Email).First(&rec1).Error; err != nil {
		t.Fatal(err)
	}
	if rec1.CreatedAt != c1Created || rec1.SubID != "sub-c1" || rec1.UUID != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("adopted client record 1 = %+v", rec1)
	}
	var st1 xray.ClientTraffic
	if err := db.Where("email = ?", c1Email).First(&st1).Error; err != nil || st1.Up != 3000 || st1.Down != 4000 || st1.ResetCount != 2 || st1.InboundId != adoptedIb.Id {
		t.Fatalf("adopted traffic 1 = %+v err=%v", st1, err)
	}
	var base1 model.NodeClientTraffic
	if err := db.Where("node_id = ? AND email = ?", node1.Id, c1Email).First(&base1).Error; err != nil || base1.Up != 3000 || base1.Down != 4000 || base1.ResetCount != 2 {
		t.Fatalf("adopted baseline 1 = %+v err=%v", base1, err)
	}

	// Verify dirty flag, dirtyAt, adoptedAt=0, awaitingObservation phase, and all 482 tickets remain untouched.
	var nodeAfter model.Node
	if err := db.Where("id = ?", node1.Id).First(&nodeAfter).Error; err != nil {
		t.Fatal(err)
	}
	if !nodeAfter.ConfigDirty || nodeAfter.ConfigDirtyAt != dirtyAt || nodeAfter.InboundsAdoptedAt != 0 {
		t.Fatalf("node state mutated: dirty=%t dirtyAt=%d adoptedAt=%d", nodeAfter.ConfigDirty, nodeAfter.ConfigDirtyAt, nodeAfter.InboundsAdoptedAt)
	}
	if fence.phase.Load() != awaitPhase {
		t.Fatal("scoped import altered awaitingObservation phase pointer")
	}
	var pendingTotal int64
	if err := db.Model(&model.NodePendingClientDelete{}).Count(&pendingTotal).Error; err != nil || pendingTotal != 482 {
		t.Fatalf("pending delete count = %d err=%v, want 482 untouched", pendingTotal, err)
	}

	// Repeat action is idempotent (already_present) with zero writes.
	res2, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node1.Id, NodeScopedInboundImportRequest{
		RemoteInboundID: 12,
		Tag:             "in-c",
	}, fence)
	if err != nil || res2.Outcome != ScopedImportOutcomeAlreadyPresent || res2.CentralInboundId != adoptedIb.Id {
		t.Fatalf("repeat import = (%+v, %v), want already_present id=%d", res2, err, adoptedIb.Id)
	}

	// A pre-import scheduled poll with older lower counters must be fenced out as stale and
	// never move the newly seeded NodeClientTraffic baseline backward.
	if _, err := svc.MergeScheduledNodeTraffic(t.Context(), &node1, preImportSnap, xray.NodeOnlinePoll{}, time.Now(), preImportMove, preImportAuth, false, nil); !errors.Is(err, ErrStaleNodeAccountingSnapshot) {
		t.Fatalf("pre-import stale poll err = %v, want ErrStaleNodeAccountingSnapshot", err)
	}
	if err := db.Where("node_id = ? AND email = ?", node1.Id, c1Email).First(&base1).Error; err != nil || base1.Up != 3000 || base1.Down != 4000 {
		t.Fatalf("baseline rolled back after stale pre-import poll: %+v err=%v", base1, err)
	}

	// Next dirty fenced usage poll counts ONLY incremental delta (+1000/+1000), never doubling initial usage.
	peer.mu.Lock()
	peer.clients[0].Up = 4000
	peer.clients[0].Down = 6000
	peer.revision = strings.Repeat("b", 64)
	peer.mu.Unlock()
	rt, err := ScheduledRemote(t.Context(), mgr, &nodeAfter)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := fence.Capture(t.Context(), &nodeAfter)
	if err != nil {
		t.Fatal(err)
	}
	snapNext, err := rt.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	moveStamp, err := ReadNodeMovePollStamp(t.Context(), node1.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MergeScheduledNodeTraffic(t.Context(), &nodeAfter, snapNext, xray.NodeOnlinePoll{}, time.Now(), moveStamp, auth, false, nil); err != nil {
		t.Fatalf("dirty fenced usage poll after scoped import: %v", err)
	}
	if err := db.Where("email = ?", c1Email).First(&st1).Error; err != nil || st1.Up != 4000 || st1.Down != 6000 {
		t.Fatalf("after fenced delta poll st1 = (up:%d down:%d err:%v), want 4000/6000 (no double count)", st1.Up, st1.Down, err)
	}

	// Settle pending queues and run ordinary reconcile on the live manager: RecordAdoptedInbound
	// prevents rewriting unchanged C while A and B still reconcile cleanly.
	if err := db.Where("node_id = ?", node1.Id).Delete(&model.NodePendingClientDelete{}).Error; err != nil {
		t.Fatal(err)
	}
	peer.mu.Lock()
	peer.pushCalls = nil
	peer.mu.Unlock()
	cleared, _, err := svc.ReconcileScheduledNode(t.Context(), mgr, &nodeAfter, fence)
	if err != nil || !cleared {
		t.Fatalf("reconcile after settlement: cleared=%t err=%v", cleared, err)
	}
	peer.mu.Lock()
	pushes := append([]string(nil), peer.pushCalls...)
	peer.mu.Unlock()
	for _, p := range pushes {
		if strings.Contains(p, "/inbounds/update/12") {
			t.Fatalf("unchanged adopted inbound C was rewritten during reconcile: pushes=%v", pushes)
		}
	}

	// Simulate restart (fresh runtime.Manager without in-memory pushedFP): persisted NodeDeliveredFp
	// still matches the built wire payload, so durable alias adoption skips rewriting unchanged C.
	freshMgr := runtime.NewManager(runtime.LocalDeps{})
	freshRT, err := ScheduledRemote(t.Context(), freshMgr, &nodeAfter)
	if err != nil {
		t.Fatal(err)
	}
	builtC, err := svc.buildInboundForNodePush(db, &adoptedIb)
	if err != nil {
		t.Fatal(err)
	}
	if wantFP := runtime.InboundWireFingerprint(builtC, node1.Id); adoptedIb.NodeDeliveredFp != wantFP {
		t.Fatalf("persisted NodeDeliveredFp = %q, want %q", adoptedIb.NodeDeliveredFp, wantFP)
	}
	freshRT.AdoptInboundAlias(builtC, runtime.RemoteInboundOption{Id: 12, Tag: "in-c"})
	if pushed, err := freshRT.ReconcileInbound(t.Context(), builtC, true); err != nil || pushed {
		t.Fatalf("fresh manager alias reconcile for unchanged C: pushed=%t err=%v, want skip", pushed, err)
	}

	// Clean observation + clean adoption converges without duplicates or inflated counters and stamps adoptedAt.
	var cleanNode model.Node
	if err := db.Where("id = ?", node1.Id).First(&cleanNode).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		cleanAuth, err := fence.Capture(t.Context(), &cleanNode)
		if err != nil {
			t.Fatal(err)
		}
		cleanRT, err := ScheduledRemote(t.Context(), freshMgr, &cleanNode)
		if err != nil {
			t.Fatal(err)
		}
		cleanSnap, err := cleanRT.FetchTrafficSnapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ms, err := ReadNodeMovePollStamp(t.Context(), node1.Id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.MergeScheduledNodeTraffic(t.Context(), &cleanNode, cleanSnap, xray.NodeOnlinePoll{}, time.Now(), ms, cleanAuth, true, nil); err != nil {
			t.Fatalf("clean merge: %v", err)
		}
	}
	var cCount int64
	if err := db.Model(&model.Inbound{}).Where("node_id = ? AND tag = ?", node1.Id, "in-c").Count(&cCount).Error; err != nil || cCount != 1 {
		t.Fatalf("inbound C count after clean adoption = %d err=%v, want 1", cCount, err)
	}
	if err := db.Where("email = ?", c1Email).First(&st1).Error; err != nil || st1.Up != 4000 || st1.Down != 6000 {
		t.Fatalf("after clean adoption st1 = (up:%d down:%d err:%v), want 4000/6000", st1.Up, st1.Down, err)
	}
	if err := db.Where("id = ?", node1.Id).First(&cleanNode).Error; err != nil || cleanNode.InboundsAdoptedAt <= 0 {
		t.Fatalf("expected clean path to stamp InboundsAdoptedAt, got %+v err=%v", cleanNode, err)
	}
}

func TestScopedSelectedInboundImportNegativeMatrix(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	makeBase := func(t *testing.T, tag string, port int, email, uuid, subID string) (*fakeScopedImportPeer, *model.Inbound, model.Node, *NodeConfigFence, *runtime.Manager) {
		t.Helper()
		settings := fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"enable":true,"subId":%q,"created_at":1710000000000}],"decryption":"none","fallbacks":[]}`, uuid, email, subID)
		ib := &model.Inbound{
			Id: 50, Tag: tag, Remark: tag, Enable: true, Listen: "0.0.0.0", Port: port, Protocol: model.VLESS,
			Up: 100, Down: 200, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
		}
		peer := &fakeScopedImportPeer{
			guid:        "guid-" + tag,
			caps:        wirecodec.NodeCaps,
			revision:    strings.Repeat("c", 64),
			inbounds:    []*model.Inbound{ib},
			attachments: []runtime.NodeSnapshotAttachment{{InboundID: 50, Email: email}},
			clients:     []runtime.NodeClientTraffic{{ID: 500, InboundID: 50, Email: email, Enable: true, Up: 100, Down: 200}},
		}
		peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
			return makeValidScopedProof(peer, ib, []runtime.ScopedImportProofClient{{Email: email, CreatedAt: 1710000000000, SubID: subID}}, 0)
		}
		srv := peer.server(t)
		node := makeScopedImportNode(t, db, srv, "n-"+tag, peer.guid, []string{tag}, 1700000000000)
		return peer, ib, node, &NodeConfigFence{}, runtime.NewManager(runtime.LocalDeps{})
	}

	assertNotImported := func(t *testing.T, nodeID int, tag string, res *NodeScopedInboundImportResult, err error, wantOutcome, wantReason string) {
		t.Helper()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != wantOutcome || (wantReason != "" && res.Reason != wantReason) {
			t.Fatalf("got (%s, %s), want (%s, %s)", res.Outcome, res.Reason, wantOutcome, wantReason)
		}
		var cnt int64
		if err := db.Model(&model.Inbound{}).Where("node_id = ? AND tag = ?", nodeID, tag).Count(&cnt).Error; err != nil || cnt != 0 {
			t.Fatalf("failed negative case unexpectedly persisted inbound %s (cnt=%d err=%v)", tag, cnt, err)
		}
	}

	t.Run("legacy_peer_without_proof_cap", func(t *testing.T) {
		peer, _, node, fence, mgr := makeBase(t, "neg-cap", 45001, "cap@example.test", "10000000-0000-4000-8000-000000000001", "sub-cap")
		peer.caps = wirecodec.CapTrafficSnapshot
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-cap"}, fence)
		assertNotImported(t, node.Id, "neg-cap", res, err, ScopedImportOutcomeDeferred, "peer_upgrade_required")
		if peer.proofRPCs.Load() != 0 {
			t.Fatalf("legacy peer should not be called for proof, got %d", peer.proofRPCs.Load())
		}
	})

	t.Run("normalized_only_attachment_without_stats", func(t *testing.T) {
		peer, _, node, fence, mgr := makeBase(t, "neg-norm", 45002, "norm@example.test", "10000000-0000-4000-8000-000000000002", "sub-norm")
		// Extra normalized attachment with no stats row and no Settings entry: expand() drops it,
		// so only preserving raw Attachments catches this hidden pending user.
		peer.attachments = append(peer.attachments, runtime.NodeSnapshotAttachment{InboundID: 50, Email: "hidden-pending@example.test"})
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-norm"}, fence)
		assertNotImported(t, node.Id, "neg-norm", res, err, ScopedImportOutcomeDeferred, "incomplete_membership")
	})

	t.Run("settings_only_client_without_attachment", func(t *testing.T) {
		peer, _, node, fence, mgr := makeBase(t, "neg-setonly", 45003, "setonly@example.test", "10000000-0000-4000-8000-000000000003", "sub-setonly")
		peer.attachments = []runtime.NodeSnapshotAttachment{}
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-setonly"}, fence)
		assertNotImported(t, node.Id, "neg-setonly", res, err, ScopedImportOutcomeDeferred, "incomplete_membership")
	})

	t.Run("stale_proof_digest_mismatch", func(t *testing.T) {
		peer, ib, node, fence, mgr := makeBase(t, "neg-stale", 45004, "stale@example.test", "10000000-0000-4000-8000-000000000004", "sub-stale")
		peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
			p := makeValidScopedProof(peer, ib, []runtime.ScopedImportProofClient{{Email: "stale@example.test", CreatedAt: 1710000000000, SubID: "sub-stale"}}, 0)
			p.MembershipDigest = strings.Repeat("0", 64)
			return p
		}
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-stale"}, fence)
		assertNotImported(t, node.Id, "neg-stale", res, err, ScopedImportOutcomeDeferred, "stale_snapshot")
	})

	t.Run("pending_delete_unicode_case_overlap", func(t *testing.T) {
		_, _, node, fence, mgr := makeBase(t, "neg-qdel", 45005, "Alice-É@example.test", "10000000-0000-4000-8000-000000000005", "sub-qdel")
		if err := db.Create(&model.NodePendingClientDelete{
			NodeId: node.Id, Email: "alice-é@example.test", Generation: "g-case", Identity: strings.Repeat("e", 64), QueuedAt: 1700000000000, RecoveryState: "receiver_identity_mismatch",
		}).Error; err != nil {
			t.Fatal(err)
		}
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-qdel"}, fence)
		assertNotImported(t, node.Id, "neg-qdel", res, err, ScopedImportOutcomeConflict, "pending_delete_overlap")
	})

	t.Run("canonical_orphan_subid_and_credential_collisions", func(t *testing.T) {
		if err := db.Create(&model.ClientRecord{
			Email: "orphan-existing@example.test", UUID: "10000000-0000-4000-8000-000000000099", SubID: "sub-taken-99",
		}).Error; err != nil {
			t.Fatal(err)
		}
		_, _, nodeEmail, fence1, mgr1 := makeBase(t, "neg-canon", 45006, "orphan-existing@example.test", "10000000-0000-4000-8000-000000000006", "sub-u6")
		res1, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr1, nodeEmail.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-canon"}, fence1)
		assertNotImported(t, nodeEmail.Id, "neg-canon", res1, err, ScopedImportOutcomeConflict, "canonical_client_conflict")

		_, _, nodeSub, fence2, mgr2 := makeBase(t, "neg-sub", 45007, "fresh-sub@example.test", "10000000-0000-4000-8000-000000000007", "sub-taken-99")
		res2, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr2, nodeSub.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-sub"}, fence2)
		assertNotImported(t, nodeSub.Id, "neg-sub", res2, err, ScopedImportOutcomeConflict, "sub_id_conflict")

		_, _, nodeUUID, fence3, mgr3 := makeBase(t, "neg-uuid", 45008, "fresh-uuid@example.test", "10000000-0000-4000-8000-000000000099", "sub-u8")
		res3, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr3, nodeUUID.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-uuid"}, fence3)
		assertNotImported(t, nodeUUID.Id, "neg-uuid", res3, err, ScopedImportOutcomeConflict, "credential_conflict")
	})

	t.Run("pending_reset_depletion_retirement_former_replica_and_tombstone", func(t *testing.T) {
		for idx, tc := range []struct {
			name       string
			seed       func(nodeID int, email string) error
			wantReason string
		}{
			{"reset", func(nodeID int, email string) error {
				return db.Create(&model.NodePendingReset{NodeId: nodeID, Email: email}).Error
			}, "pending_reset_overlap"},
			{"depletion", func(nodeID int, email string) error {
				return db.Create(&model.NodePendingDepletion{NodeID: nodeID, Email: email, ClientID: 1}).Error
			}, "pending_depletion_overlap"},
			{"retirement", func(nodeID int, email string) error {
				return db.Create(&model.NodePendingReplicaRetirement{NodeId: nodeID, Email: email, Generation: "ret-1", Identity: strings.Repeat("d", 64), QueuedAt: 1}).Error
			}, "pending_retirement_overlap"},
			{"former_replica", func(nodeID int, email string) error {
				return db.Create(&model.NodeClientReplica{NodeId: nodeID, ClientId: 904, Email: email, Identity: strings.Repeat("d", 64)}).Error
			}, "former_replica_overlap"},
		} {
			tag := "neg-q-" + tc.name
			email := tc.name + "@example.test"
			_, _, node, fence, mgr := makeBase(t, tag, 45010+idx, email, fmt.Sprintf("10000000-0000-4000-8000-00000000010%d", idx), "sub-"+tc.name)
			if err := tc.seed(node.Id, email); err != nil {
				t.Fatal(err)
			}
			res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: tag}, fence)
			assertNotImported(t, node.Id, tag, res, err, ScopedImportOutcomeConflict, tc.wantReason)
		}

		// Tombstone check.
		tombEmail := "tombstone-c@example.test"
		tombstoneClientEmail(tombEmail)
		t.Cleanup(func() { withdrawClientTombstones(tombEmail) })
		_, _, node, fence, mgr := makeBase(t, "neg-tomb", 45019, tombEmail, "10000000-0000-4000-8000-000000000119", "sub-tomb")
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-tomb"}, fence)
		assertNotImported(t, node.Id, "neg-tomb", res, err, ScopedImportOutcomeConflict, "tombstone_conflict")
	})

	t.Run("phase_transition_and_selection_shrink_during_fetch", func(t *testing.T) {
		peer, _, node, fence, mgr := makeBase(t, "neg-phase", 45020, "phase@example.test", "10000000-0000-4000-8000-000000000020", "sub-phase")
		peer.onProofCall = func() {
			// Simulate concurrent failed reconcile rotating phase pointer to a new awaitingObservation.
			fence.phase.Store(&nodeConfigPhase{awaitingObservation: true})
		}
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-phase"}, fence)
		assertNotImported(t, node.Id, "neg-phase", res, err, ScopedImportOutcomeDeferred, "concurrent_change")

		peer2, _, node2, fence2, mgr2 := makeBase(t, "neg-shrink", 45021, "shrink@example.test", "10000000-0000-4000-8000-000000000021", "sub-shrink")
		peer2.onProofCall = func() {
			_ = db.Model(&model.Node{}).Where("id = ?", node2.Id).Update("inbound_tags", `[]`).Error
		}
		res2, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr2, node2.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-shrink"}, fence2)
		assertNotImported(t, node2.Id, "neg-shrink", res2, err, ScopedImportOutcomeDeferred, "concurrent_change")
	})

	t.Run("foreign_provenance_sibling_and_unsupported_protocol", func(t *testing.T) {
		peer, _, node, fence, mgr := makeBase(t, "neg-prov", 45022, "prov@example.test", "10000000-0000-4000-8000-000000000022", "sub-prov")
		peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
			return runtime.ScopedInboundImportProof{Eligible: false, Reason: "unprovable_or_foreign_provenance", InboundID: 50, Tag: "neg-prov"}
		}
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-prov"}, fence)
		assertNotImported(t, node.Id, "neg-prov", res, err, ScopedImportOutcomeConflict, "unprovable_or_foreign_provenance")

		peer2, _, node2, fence2, mgr2 := makeBase(t, "neg-sib", 45023, "sib@example.test", "10000000-0000-4000-8000-000000000023", "sub-sib")
		peer2.inbounds = append(peer2.inbounds, &model.Inbound{Id: 51, Tag: "other-ib", Port: 45024, Protocol: model.VLESS, Settings: `{"clients":[{"id":"10000000-0000-4000-8000-000000000023","email":"sib@example.test","enable":true}],"decryption":"none"}`})
		res2, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr2, node2.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-sib"}, fence2)
		assertNotImported(t, node2.Id, "neg-sib", res2, err, ScopedImportOutcomeConflict, "sibling_membership")

		peer3, ib3, node3, fence3, mgr3 := makeBase(t, "neg-wg", 45025, "wg@example.test", "10000000-0000-4000-8000-000000000025", "sub-wg")
		ib3.Protocol = model.WireGuard
		res3, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr3, node3.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-wg"}, fence3)
		assertNotImported(t, node3.Id, "neg-wg", res3, err, ScopedImportOutcomeDeferred, "unsupported_protocol")
		_ = peer3
	})

	t.Run("legacy_settings_only_master_conflict_caught_off_writer", func(t *testing.T) {
		legacyEmail := "legacy-only-master@example.test"
		legacySettings := fmt.Sprintf(`{"clients":[{"id":"10000000-0000-4000-8000-000000000029","email":%q,"enable":true,"subId":"sub-leg-29"}],"decryption":"none"}`, legacyEmail)
		if err := db.Create(&model.Inbound{
			UserId: 1, Tag: "master-legacy-ib", Enable: true, Listen: "0.0.0.0", Port: 45029, Protocol: model.VLESS, Settings: legacySettings,
		}).Error; err != nil {
			t.Fatal(err)
		}
		_, _, node, fence, mgr := makeBase(t, "neg-legacy", 45030, legacyEmail, "10000000-0000-4000-8000-000000000030", "sub-fresh-30")
		res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mgr, node.Id, NodeScopedInboundImportRequest{RemoteInboundID: 50, Tag: "neg-legacy"}, fence)
		assertNotImported(t, node.Id, "neg-legacy", res, err, ScopedImportOutcomeConflict, "legacy_settings_conflict")
	})
}

func TestScopedSelectedInboundImportIndentedAndEscapedWireJSON(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	// Indented JSON with raw &, <, > mirrors json.MarshalIndent output written by ordinary panel ops.
	email := "indented-user@example.test"
	rawSettings, err := json.MarshalIndent(map[string]any{
		"clients": []map[string]any{{
			"id":         "55555555-5555-4555-8555-555555555555",
			"email":      email,
			"enable":     true,
			"subId":      "sub-indent-1",
			"comment":    "a & b <c> > d",
			"created_at": 1710000009000,
		}},
		"decryption": "none",
		"fallbacks":  []any{},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	rawStream, err := json.MarshalIndent(map[string]any{
		"network":  "ws",
		"security": "none",
		"wsSettings": map[string]any{
			"path": "/ws?a=1&b=2<x>",
		},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	rawSniff, err := json.MarshalIndent(map[string]any{
		"enabled":      true,
		"destOverride": []string{"http", "tls"},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	ib := &model.Inbound{
		Id:             77,
		Tag:            "in-indented",
		Remark:         "Indented & Escaped",
		Enable:         true,
		Listen:         "0.0.0.0",
		Port:           47777,
		Protocol:       model.VLESS,
		Up:             100,
		Down:           200,
		Settings:       string(rawSettings),
		StreamSettings: string(rawStream),
		Sniffing:       string(rawSniff),
		TrafficReset:   "never",
	}

	// Verify Protobuf wire normalization also produces the exact same proof digest as raw indented DB text.
	pbRoundTrip := runtime.InboundListFromProto(runtime.InboundListToProto([]*model.Inbound{ib}))[0]
	rawDigest := runtime.ComputeScopedInboundProofDigest(runtime.ScopedImportProofDigestInput{
		ReceiverGuid: "guid-indent", InboundID: ib.Id, Tag: ib.Tag, Enable: ib.Enable,
		Listen: ib.Listen, Port: ib.Port, Protocol: string(ib.Protocol), Remark: ib.Remark,
		Up: ib.Up, Down: ib.Down, Settings: ib.Settings, StreamSettings: ib.StreamSettings,
		Sniffing: ib.Sniffing, TrafficReset: ib.TrafficReset,
	})
	pbDigest := runtime.ComputeScopedInboundProofDigest(runtime.ScopedImportProofDigestInput{
		ReceiverGuid: "guid-indent", InboundID: pbRoundTrip.Id, Tag: pbRoundTrip.Tag, Enable: pbRoundTrip.Enable,
		Listen: pbRoundTrip.Listen, Port: pbRoundTrip.Port, Protocol: string(pbRoundTrip.Protocol), Remark: pbRoundTrip.Remark,
		Up: pbRoundTrip.Up, Down: pbRoundTrip.Down, Settings: pbRoundTrip.Settings, StreamSettings: pbRoundTrip.StreamSettings,
		Sniffing: pbRoundTrip.Sniffing, TrafficReset: pbRoundTrip.TrafficReset,
	})
	if rawDigest != pbDigest {
		t.Fatalf("digest mismatch between indented DB text and protobuf-normalized wire: %s != %s", rawDigest, pbDigest)
	}

	peer := &fakeScopedImportPeer{
		guid:        "guid-indent",
		caps:        wirecodec.NodeCaps,
		revision:    strings.Repeat("e", 64),
		inbounds:    []*model.Inbound{ib},
		attachments: []runtime.NodeSnapshotAttachment{{InboundID: 77, Email: email}},
		clients:     []runtime.NodeClientTraffic{{ID: 770, InboundID: 77, Email: email, Enable: true, Up: 100, Down: 200}},
	}
	peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
		// Receiver hashes raw indented DB strings; peer HTTP response marshals via Inbound.MarshalJSON.
		return makeValidScopedProof(peer, ib, []runtime.ScopedImportProofClient{{Email: email, CreatedAt: 1710000009000, SubID: "sub-indent-1"}}, 0)
	}
	srv := peer.server(t)
	node := makeScopedImportNode(t, db, srv, "indent-node", peer.guid, []string{"in-indented"}, 1700000000000)

	res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), node.Id, NodeScopedInboundImportRequest{
		RemoteInboundID: 77, Tag: "in-indented",
	}, &NodeConfigFence{})
	if err != nil || res.Outcome != ScopedImportOutcomeImported || res.ClientCount != 1 {
		t.Fatalf("indented JSON scoped import = (%+v, %v), want imported with 1 client", res, err)
	}
}

func TestScopedSelectedInboundImportAtomicRollbackOnFault(t *testing.T) {
	for _, faultTable := range []string{"inbounds", "client_traffics"} {
		t.Run("fault_after_"+faultTable, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			db := database.GetDB()
			svc := &InboundService{}

			email := "rb-" + faultTable + "@example.test"
			settings := fmt.Sprintf(`{"clients":[{"id":"33333333-3333-4333-8333-333333333333","email":%q,"enable":true,"subId":"sub-rb","created_at":1710000000000}],"decryption":"none","fallbacks":[]}`, email)
			ib := &model.Inbound{
				Id: 60, Tag: "rb-c", Remark: "RB", Enable: true, Listen: "0.0.0.0", Port: 46001, Protocol: model.VLESS,
				Up: 500, Down: 600, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
			}
			peer := &fakeScopedImportPeer{
				guid:        "guid-rb",
				caps:        wirecodec.NodeCaps,
				revision:    strings.Repeat("d", 64),
				inbounds:    []*model.Inbound{ib},
				attachments: []runtime.NodeSnapshotAttachment{{InboundID: 60, Email: email}},
				clients:     []runtime.NodeClientTraffic{{ID: 600, InboundID: 60, Email: email, Enable: true, Up: 500, Down: 600}},
			}
			peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
				return makeValidScopedProof(peer, ib, []runtime.ScopedImportProofClient{{Email: email, CreatedAt: 1710000000000, SubID: "sub-rb"}}, 0)
			}
			srv := peer.server(t)
			node := makeScopedImportNode(t, db, srv, "rb-node", peer.guid, []string{"rb-c"}, 1700000000000)

			const cbName = "test:scoped_import_fault"
			if err := db.Callback().Create().After("gorm:create").Register(cbName, func(tx *gorm.DB) {
				if tx.Statement != nil && tx.Statement.Table == faultTable {
					_ = tx.AddError(errors.New("simulated write fault"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Create().Remove(cbName) })

			_, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), node.Id, NodeScopedInboundImportRequest{
				RemoteInboundID: 60, Tag: "rb-c",
			}, &NodeConfigFence{})
			if err == nil {
				t.Fatalf("expected fault error after %s insert", faultTable)
			}
			var ibCnt, clCnt, trCnt, baseCnt int64
			_ = db.Model(&model.Inbound{}).Where("tag = ?", "rb-c").Count(&ibCnt).Error
			_ = db.Model(&model.ClientRecord{}).Where("email = ?", email).Count(&clCnt).Error
			_ = db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Count(&trCnt).Error
			_ = db.Model(&model.NodeClientTraffic{}).Where("email = ?", email).Count(&baseCnt).Error
			if ibCnt != 0 || clCnt != 0 || trCnt != 0 || baseCnt != 0 {
				t.Fatalf("partial state leaked after rollback: inbounds=%d clients=%d traffics=%d baselines=%d", ibCnt, clCnt, trCnt, baseCnt)
			}
		})
	}
}

func TestReceiverScopedInboundImportProofInvariants(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	inboundSvc := &InboundService{}

	if err := db.Where("key = ?", "panelGuid").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "panelGuid", Value: "recv-guid-proof-1"}).Error; err != nil {
		t.Fatal(err)
	}

	currentRev := func(t *testing.T) string {
		t.Helper()
		snap, err := inboundSvc.GetNodeTrafficSnapshot(t.Context(), 1, "", "0", true)
		if err != nil || snap == nil || snap.Revision == "" {
			t.Fatalf("GetNodeTrafficSnapshot: snap=%+v err=%v", snap, err)
		}
		return snap.Revision
	}

	email := "local-proof@example.test"
	settings := fmt.Sprintf(`{"clients":[{"id":"44444444-4444-4444-8444-444444444444","email":%q,"enable":true,"subId":"sub-local-p","created_at":1710000005000}],"decryption":"none","fallbacks":[]}`, email)
	ib := model.Inbound{
		UserId: 1, Tag: "recv-c", Remark: "Recv C", Enable: true, Listen: "0.0.0.0", Port: 47001, Protocol: model.VLESS,
		Up: 250, Down: 350, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
	}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	rec := model.ClientRecord{
		Email: email, UUID: "44444444-4444-4444-8444-444444444444", SubID: "sub-local-p",
		CreatedAt: 1710000005000, ReplicaProvenance: model.ClientReplicaProvenanceLocal,
	}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: email, Enable: true, Up: 250, Down: 350}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Host{GroupId: "hg-recv", InboundId: ib.Id, Address: "host.example.test", Port: 443}).Error; err != nil {
		t.Fatal(err)
	}

	// 1. Provably local, complete, disjoint inbound succeeds against its live snapshot revision.
	liveRev := currentRev(t)
	proof, err := inboundSvc.GetScopedInboundImportProof(t.Context(), 1, ib.Id, ib.Tag, liveRev)
	if err != nil || !proof.Eligible || proof.ClientCount != 1 || proof.HostCount != 1 || proof.MembershipDigest == "" || proof.SnapshotRevision != liveRev {
		t.Fatalf("valid receiver proof = (%+v, %v)", proof, err)
	}

	// 1b. Mismatched or stale revision (including edits to last_traffic_reset_time / preserve_client_traffic) fails closed.
	pStale, err := inboundSvc.GetScopedInboundImportProof(t.Context(), 1, ib.Id, ib.Tag, strings.Repeat("0", 64))
	if err != nil || pStale.Eligible || pStale.Reason != "stale_snapshot" {
		t.Fatalf("mismatched revision proof = (%+v, %v), want stale_snapshot", pStale, err)
	}
	if err := db.Model(&ib).Updates(map[string]any{"last_traffic_reset_time": int64(1710000099000), "preserve_client_traffic": true}).Error; err != nil {
		t.Fatal(err)
	}
	pDrift, err := inboundSvc.GetScopedInboundImportProof(t.Context(), 1, ib.Id, ib.Tag, liveRev)
	if err != nil || pDrift.Eligible || pDrift.Reason != "stale_snapshot" {
		t.Fatalf("post-edit stale revision proof = (%+v, %v), want stale_snapshot", pDrift, err)
	}

	// 2. Unknown, master_replica, shared, and local_claimed provenance are all rejected.
	for _, prov := range []struct {
		owner string
		kind  string
	}{
		{"", model.ClientReplicaProvenanceUnknown},
		{"other-master-guid", model.ClientReplicaProvenanceMaster},
		{"", model.ClientReplicaProvenanceShared},
		{"", model.ClientReplicaProvenanceLocalClaimed},
	} {
		if err := db.Model(&rec).Updates(map[string]any{"replica_owner_guid": prov.owner, "replica_provenance": prov.kind}).Error; err != nil {
			t.Fatal(err)
		}
		p, err := inboundSvc.GetScopedInboundImportProof(t.Context(), 1, ib.Id, ib.Tag, currentRev(t))
		if err != nil || p.Eligible || p.Reason != "unprovable_or_foreign_provenance" {
			t.Fatalf("provenance (%q,%q) = (%+v, %v), want unprovable_or_foreign_provenance", prov.owner, prov.kind, p, err)
		}
	}
	if err := db.Model(&rec).Updates(map[string]any{"replica_owner_guid": "", "replica_provenance": model.ClientReplicaProvenanceLocal}).Error; err != nil {
		t.Fatal(err)
	}

	// 3. Receiver-side sibling membership on another inbound is rejected.
	otherIb := model.Inbound{UserId: 1, Tag: "recv-other", Enable: true, Listen: "0.0.0.0", Port: 47002, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`}
	if err := db.Create(&otherIb).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: otherIb.Id}).Error; err != nil {
		t.Fatal(err)
	}
	pSib, err := inboundSvc.GetScopedInboundImportProof(t.Context(), 1, ib.Id, ib.Tag, currentRev(t))
	if err != nil || pSib.Eligible || pSib.Reason != "sibling_membership" {
		t.Fatalf("sibling proof = (%+v, %v), want sibling_membership", pSib, err)
	}
	if err := db.Where("client_id = ? AND inbound_id = ?", rec.Id, otherIb.Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}

	// 4. Orphaned ClientTraffic row on candidate inbound is rejected.
	if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: "orphan-stat@example.test", Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	pOrph, err := inboundSvc.GetScopedInboundImportProof(t.Context(), 1, ib.Id, ib.Tag, currentRev(t))
	if err != nil || pOrph.Eligible || pOrph.Reason != "incomplete_membership" {
		t.Fatalf("orphaned stat proof = (%+v, %v), want incomplete_membership", pOrph, err)
	}
	if err := db.Where("email = ?", "orphan-stat@example.test").Delete(&xray.ClientTraffic{}).Error; err != nil {
		t.Fatal(err)
	}

	// 5. Managed fallback parent/child relationships are rejected.
	fb := model.InboundFallback{MasterId: otherIb.Id, ChildId: ib.Id, Path: "/fb"}
	if err := db.Create(&fb).Error; err != nil {
		t.Fatal(err)
	}
	pFB, err := inboundSvc.GetScopedInboundImportProof(t.Context(), 1, ib.Id, ib.Tag, currentRev(t))
	if err != nil || pFB.Eligible || pFB.Reason != "fallback_inbound" {
		t.Fatalf("fallback child proof = (%+v, %v), want fallback_inbound", pFB, err)
	}
	if err := db.Delete(&fb).Error; err != nil {
		t.Fatal(err)
	}

	// 6. Truly empty inbound with 0 Settings, 0 ClientInbound, 0 ClientTraffic is eligible.
	emptyIb := model.Inbound{UserId: 1, Tag: "recv-empty", Enable: true, Listen: "0.0.0.0", Port: 47003, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`, TrafficReset: "never"}
	if err := db.Create(&emptyIb).Error; err != nil {
		t.Fatal(err)
	}
	pEmpty, err := inboundSvc.GetScopedInboundImportProof(t.Context(), 1, emptyIb.Id, emptyIb.Tag, currentRev(t))
	if err != nil || !pEmpty.Eligible || pEmpty.ClientCount != 0 {
		t.Fatalf("truly empty inbound proof = (%+v, %v), want eligible", pEmpty, err)
	}
}

func TestScopedSelectedInboundImportHostContentProofAndCollisions(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	makeHostPeer := func(t *testing.T, id int, tag string, port int, email, uid, sub string, snapHosts, proofHosts []*entity.HostGroup) (*fakeScopedImportPeer, model.Node) {
		t.Helper()
		settings := fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"enable":true,"subId":%q,"created_at":1710000001000}],"decryption":"none","fallbacks":[]}`, uid, email, sub)
		ib := &model.Inbound{
			Id: id, Tag: tag, Remark: tag, Enable: true, Listen: "0.0.0.0", Port: port, Protocol: model.VLESS,
			Up: 100, Down: 200, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
		}
		peer := &fakeScopedImportPeer{
			guid:        "guid-host-" + tag,
			caps:        wirecodec.NodeCaps,
			revision:    strings.Repeat("c", 64),
			inbounds:    []*model.Inbound{ib},
			attachments: []runtime.NodeSnapshotAttachment{{InboundID: id, Email: email}},
			clients:     []runtime.NodeClientTraffic{{ID: id * 10, InboundID: id, Email: email, Enable: true, Up: 100, Down: 200}},
			hosts:       snapHosts,
		}
		proofPeer := &fakeScopedImportPeer{guid: peer.guid, revision: peer.revision, clients: peer.clients, hosts: proofHosts}
		projected, _ := adoptedHostRows(adoptableHostGroups(proofHosts), id, 0, maxAdoptedHostRows)
		peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
			return makeValidScopedProof(proofPeer, ib, []runtime.ScopedImportProofClient{{Email: email, CreatedAt: 1710000001000, SubID: sub}}, len(projected))
		}
		srv := peer.server(t)
		node := makeScopedImportNode(t, db, srv, "node-"+tag, peer.guid, []string{tag}, 1700000000000)
		return peer, node
	}

	// 1. Unchanged multi-address host group succeeds and preserves both addresses.
	multiHosts := []*entity.HostGroup{{
		GroupId: "hg-multi-ok", InboundIds: []int{81}, Remark: "Multi Edge",
		Hosts: []string{"edge1.example.test:443", "edge2.example.test:8443"}, Security: "tls", Sni: "sni.example.test",
	}}
	_, nodeMulti := makeHostPeer(t, 81, "host-multi", 48101, "hm@example.test", "60000000-0000-4000-8000-000000000001", "sub-hm1", multiHosts, multiHosts)
	resMulti, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), nodeMulti.Id, NodeScopedInboundImportRequest{RemoteInboundID: 81, Tag: "host-multi"}, &NodeConfigFence{})
	if err != nil || resMulti.Outcome != ScopedImportOutcomeImported {
		t.Fatalf("multi-address host import = (%+v, %v), want imported", resMulti, err)
	}
	var multiCount int64
	if err := db.Model(&model.Host{}).Where("inbound_id = ?", resMulti.CentralInboundId).Count(&multiCount).Error; err != nil || multiCount != 2 {
		t.Fatalf("multi-address host rows = %d (err=%v), want 2", multiCount, err)
	}

	// 2. Empty host group (0 addresses -> 1 blank-address row) succeeds.
	emptyHosts := []*entity.HostGroup{{
		GroupId: "hg-empty-addr", InboundIds: []int{82}, Remark: "Empty Addr", Hosts: []string{}, Security: "same",
	}}
	_, nodeEmpty := makeHostPeer(t, 82, "host-empty", 48102, "he@example.test", "60000000-0000-4000-8000-000000000002", "sub-he2", emptyHosts, emptyHosts)
	resEmpty, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), nodeEmpty.Id, NodeScopedInboundImportRequest{RemoteInboundID: 82, Tag: "host-empty"}, &NodeConfigFence{})
	if err != nil || resEmpty.Outcome != ScopedImportOutcomeImported {
		t.Fatalf("empty host group import = (%+v, %v), want imported", resEmpty, err)
	}

	// 3. Same-count host content mutation (security/address/SNI/visibility) between hosts/list A and proof B fails closed as stale_snapshot.
	hostsA := []*entity.HostGroup{{
		GroupId: "hg-drift", InboundIds: []int{83}, Remark: "Edge", Hosts: []string{"old.example.test:443"}, Security: "tls", Sni: "a.example.test",
	}}
	hostsB := []*entity.HostGroup{{
		GroupId: "hg-drift", InboundIds: []int{83}, Remark: "Edge", Hosts: []string{"new.example.test:443"}, Security: "none", Sni: "b.example.test", IsHidden: true,
	}}
	_, nodeDrift := makeHostPeer(t, 83, "host-drift", 48103, "hd@example.test", "60000000-0000-4000-8000-000000000003", "sub-hd3", hostsA, hostsB)
	if err := db.Create(&model.NodePendingClientDelete{NodeId: nodeDrift.Id, Email: "unrelated-q@example.test", Generation: "g-d", Identity: strings.Repeat("9", 64), QueuedAt: 1}).Error; err != nil {
		t.Fatal(err)
	}
	resDrift, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), nodeDrift.Id, NodeScopedInboundImportRequest{RemoteInboundID: 83, Tag: "host-drift"}, &NodeConfigFence{})
	if err != nil || resDrift.Outcome != ScopedImportOutcomeDeferred || resDrift.Reason != "stale_snapshot" {
		t.Fatalf("same-count host drift = (%+v, %v), want (deferred, stale_snapshot)", resDrift, err)
	}
	var driftIbs, driftHosts, driftQueues int64
	_ = db.Model(&model.Inbound{}).Where("tag = ?", "host-drift").Count(&driftIbs).Error
	_ = db.Model(&model.Host{}).Where("group_id = ?", "hg-drift").Count(&driftHosts).Error
	_ = db.Model(&model.NodePendingClientDelete{}).Where("node_id = ?", nodeDrift.Id).Count(&driftQueues).Error
	if driftIbs != 0 || driftHosts != 0 || driftQueues != 1 {
		t.Fatalf("host drift mutated state: ibs=%d hosts=%d queues=%d", driftIbs, driftHosts, driftQueues)
	}

	// 4. Existing unrelated master host GroupId collision is rejected as host_group_conflict without altering existing hosts.
	collidingHosts := []*entity.HostGroup{{
		GroupId: "hg-multi-ok", InboundIds: []int{84}, Remark: "Collide", Hosts: []string{"other.example.test:443"}, Security: "same",
	}}
	_, nodeCollide := makeHostPeer(t, 84, "host-collide", 48104, "hc@example.test", "60000000-0000-4000-8000-000000000004", "sub-hc4", collidingHosts, collidingHosts)
	resCollide, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), nodeCollide.Id, NodeScopedInboundImportRequest{RemoteInboundID: 84, Tag: "host-collide"}, &NodeConfigFence{})
	if err != nil || resCollide.Outcome != ScopedImportOutcomeConflict || resCollide.Reason != "host_group_conflict" {
		t.Fatalf("host group collision = (%+v, %v), want (conflict, host_group_conflict)", resCollide, err)
	}
	if err := db.Model(&model.Host{}).Where("group_id = ?", "hg-multi-ok").Count(&multiCount).Error; err != nil || multiCount != 2 {
		t.Fatalf("existing master host group altered on collision: count=%d err=%v", multiCount, err)
	}

	// 5. Real DB GetScopedInboundImportProof host representability checks (not fake digest producer):
	// complete shared group accepted; sparse shared group, same-count differing metadata,
	// client-group host binding, and per-client host rules rejected with zero writes/queue/FP changes.
	if err := db.Where("key = ?", "panelGuid").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "panelGuid", Value: "recv-guid-host-real"}).Error; err != nil {
		t.Fatal(err)
	}
	realEmail := "real-host-user@example.test"
	realUID := "61000000-0000-4000-8000-000000000001"
	realSettings := fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"enable":true,"subId":"sub-rh-1","created_at":1710000001000}],"decryption":"none","fallbacks":[]}`, realUID, realEmail)
	realTarget := model.Inbound{
		UserId: 1, Tag: "real-host-target", Remark: "Real Target", Enable: true, Listen: "0.0.0.0", Port: 48201,
		Protocol: model.VLESS, Settings: realSettings, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
	}
	realSibling := model.Inbound{
		UserId: 1, Tag: "real-host-sibling", Remark: "Real Sibling", Enable: true, Listen: "0.0.0.0", Port: 48202,
		Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
	}
	if err := db.Create(&realTarget).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&realSibling).Error; err != nil {
		t.Fatal(err)
	}
	realRec := model.ClientRecord{
		Email: realEmail, UUID: realUID, SubID: "sub-rh-1", CreatedAt: 1710000001000, ReplicaProvenance: model.ClientReplicaProvenanceLocal,
	}
	if err := db.Create(&realRec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: realRec.Id, InboundId: realTarget.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: realTarget.Id, Email: realEmail, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}

	realRev := func(t *testing.T) string {
		t.Helper()
		snap, sErr := svc.GetNodeTrafficSnapshot(t.Context(), 1, "", "0", true)
		if sErr != nil || snap == nil || snap.Revision == "" {
			t.Fatalf("real snapshot: %+v err=%v", snap, sErr)
		}
		return snap.Revision
	}

	// 5a. Complete consistent shared group (target A+B, sibling A+B, identical metadata) -> accepted.
	for _, h := range []*model.Host{
		{GroupId: "hg-shared-ok", InboundId: realTarget.Id, Remark: "Shared", Address: "a.example.test", Port: 443, Security: "tls", Sni: "s.example.test", RandomCount: 1},
		{GroupId: "hg-shared-ok", InboundId: realTarget.Id, Remark: "Shared", Address: "b.example.test", Port: 8443, Security: "tls", Sni: "s.example.test", RandomCount: 1},
		{GroupId: "hg-shared-ok", InboundId: realSibling.Id, Remark: "Shared", Address: "a.example.test", Port: 443, Security: "tls", Sni: "s.example.test", RandomCount: 1},
		{GroupId: "hg-shared-ok", InboundId: realSibling.Id, Remark: "Shared", Address: "b.example.test", Port: 8443, Security: "tls", Sni: "s.example.test", RandomCount: 1},
	} {
		if err := db.Create(h).Error; err != nil {
			t.Fatal(err)
		}
	}
	pSharedOK, err := svc.GetScopedInboundImportProof(t.Context(), 1, realTarget.Id, realTarget.Tag, realRev(t))
	if err != nil || !pSharedOK.Eligible || pSharedOK.HostCount != 2 {
		t.Fatalf("complete consistent shared group proof = (%+v, %v), want eligible HostCount=2", pSharedOK, err)
	}

	// 5b. Sparse shared group (target has only A, sibling has B) -> rejected as malformed_hosts (no extra endpoint).
	if err := db.Where("group_id = ?", "hg-shared-ok").Delete(&model.Host{}).Error; err != nil {
		t.Fatal(err)
	}
	for _, h := range []*model.Host{
		{GroupId: "hg-sparse", InboundId: realTarget.Id, Remark: "Sparse", Address: "a.example.test", Port: 443, Security: "tls", RandomCount: 1},
		{GroupId: "hg-sparse", InboundId: realSibling.Id, Remark: "Sparse", Address: "b.example.test", Port: 443, Security: "tls", RandomCount: 1},
	} {
		if err := db.Create(h).Error; err != nil {
			t.Fatal(err)
		}
	}
	pSparse, err := svc.GetScopedInboundImportProof(t.Context(), 1, realTarget.Id, realTarget.Tag, realRev(t))
	if err != nil || pSparse.Eligible || pSparse.Reason != "malformed_hosts" {
		t.Fatalf("sparse shared group proof = (%+v, %v), want malformed_hosts", pSparse, err)
	}

	// 5c. Same-count differing row metadata in one group (tls vs none / IsHidden) -> rejected as malformed_hosts.
	if err := db.Where("group_id = ?", "hg-sparse").Delete(&model.Host{}).Error; err != nil {
		t.Fatal(err)
	}
	for _, h := range []*model.Host{
		{GroupId: "hg-diff-meta", InboundId: realTarget.Id, Remark: "Diff", Address: "a.example.test", Port: 443, Security: "tls", IsHidden: false, RandomCount: 1},
		{GroupId: "hg-diff-meta", InboundId: realTarget.Id, Remark: "Diff", Address: "b.example.test", Port: 443, Security: "none", IsHidden: true, RandomCount: 1},
	} {
		if err := db.Create(h).Error; err != nil {
			t.Fatal(err)
		}
	}
	pDiffMeta, err := svc.GetScopedInboundImportProof(t.Context(), 1, realTarget.Id, realTarget.Tag, realRev(t))
	if err != nil || pDiffMeta.Eligible || pDiffMeta.Reason != "malformed_hosts" {
		t.Fatalf("same-count differing metadata proof = (%+v, %v), want malformed_hosts", pDiffMeta, err)
	}

	// Feed the real lossy receiver proof into master ImportSelectedNodeInboundWithFence -> rejected with zero mutations.
	peerLossy := &fakeScopedImportPeer{
		guid:        "recv-guid-host-real",
		caps:        wirecodec.NodeCaps,
		revision:    realRev(t),
		inbounds:    []*model.Inbound{&realTarget},
		attachments: []runtime.NodeSnapshotAttachment{{InboundID: realTarget.Id, Email: realEmail}},
		clients:     []runtime.NodeClientTraffic{{ID: 8201, InboundID: realTarget.Id, Email: realEmail, Enable: true}},
	}
	peerLossy.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
		return *pDiffMeta
	}
	srvLossy := peerLossy.server(t)
	nodeLossy := makeScopedImportNode(t, db, srvLossy, "node-lossy-host", peerLossy.guid, []string{realTarget.Tag}, 1700000000000)
	if err := db.Create(&model.NodePendingClientDelete{NodeId: nodeLossy.Id, Email: "lossy-q@example.test", Generation: "g-lossy", Identity: strings.Repeat("8", 64), QueuedAt: 1}).Error; err != nil {
		t.Fatal(err)
	}
	resLossy, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), nodeLossy.Id, NodeScopedInboundImportRequest{RemoteInboundID: realTarget.Id, Tag: realTarget.Tag}, &NodeConfigFence{})
	if err != nil || resLossy.Outcome != ScopedImportOutcomeConflict || resLossy.Reason != "malformed_hosts" {
		t.Fatalf("master lossy host rejection = (%+v, %v), want (conflict, malformed_hosts)", resLossy, err)
	}
	var lossyAdopted, lossyQueues int64
	_ = db.Model(&model.Inbound{}).Where("node_id = ?", nodeLossy.Id).Count(&lossyAdopted).Error
	_ = db.Model(&model.NodePendingClientDelete{}).Where("node_id = ?", nodeLossy.Id).Count(&lossyQueues).Error
	if lossyAdopted != 0 || lossyQueues != 1 {
		t.Fatalf("lossy host rejection mutated state: adopted=%d queues=%d", lossyAdopted, lossyQueues)
	}

	// 5d. Receiver-only client-group host binding and per-client ClientHostRuleIds -> rejected as malformed_hosts.
	if err := db.Where("group_id = ?", "hg-diff-meta").Delete(&model.Host{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Host{GroupId: "hg-cg-bound", InboundId: realTarget.Id, Remark: "CG", Address: "cg.example.test", Port: 443, Security: "tls", RandomCount: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.HostGroupClientGroup{HostGroupId: "hg-cg-bound", ClientGroupId: 42}).Error; err != nil {
		t.Fatal(err)
	}
	pCG, err := svc.GetScopedInboundImportProof(t.Context(), 1, realTarget.Id, realTarget.Tag, realRev(t))
	if err != nil || pCG.Eligible || pCG.Reason != "malformed_hosts" {
		t.Fatalf("client-group host binding proof = (%+v, %v), want malformed_hosts", pCG, err)
	}
	if err := db.Where("host_group_id = ?", "hg-cg-bound").Delete(&model.HostGroupClientGroup{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&realRec).Update("client_host_rule_ids", model.EncodeClientHostRuleIds([]int{7})).Error; err != nil {
		t.Fatal(err)
	}
	pRule, err := svc.GetScopedInboundImportProof(t.Context(), 1, realTarget.Id, realTarget.Tag, realRev(t))
	if err != nil || pRule.Eligible || pRule.Reason != "malformed_hosts" {
		t.Fatalf("per-client host rule proof = (%+v, %v), want malformed_hosts", pRule, err)
	}
}

func TestScopedSelectedInboundImportSemanticCredentialsAndMalformedRoster(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	// 1. Master ClientRecord stores lowercase UUID; candidate uses UPPERCASE same UUID on distinct email -> credential_conflict.
	upperUUID := "70000000-0000-4000-8000-ABCDEF012345"
	lowerUUID := strings.ToLower(upperUUID)
	if err := db.Create(&model.ClientRecord{
		Email: "existing-lower@example.test", UUID: lowerUUID, SubID: "sub-lower-1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	makeSimple := func(t *testing.T, id int, tag string, port int, settings string, emails []string, proofClients []runtime.ScopedImportProofClient, extraInbounds ...*model.Inbound) (model.Node, *runtime.Manager) {
		t.Helper()
		ib := &model.Inbound{
			Id: id, Tag: tag, Remark: tag, Enable: true, Listen: "0.0.0.0", Port: port, Protocol: model.VLESS,
			Up: 10, Down: 20, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
		}
		atts := make([]runtime.NodeSnapshotAttachment, 0, len(emails))
		stats := make([]runtime.NodeClientTraffic, 0, len(emails))
		for i, em := range emails {
			atts = append(atts, runtime.NodeSnapshotAttachment{InboundID: id, Email: em})
			stats = append(stats, runtime.NodeClientTraffic{ID: id*100 + i, InboundID: id, Email: em, Enable: true, Up: 10, Down: 20})
		}
		peer := &fakeScopedImportPeer{
			guid:        "guid-sem-" + tag,
			caps:        wirecodec.NodeCaps,
			revision:    strings.Repeat("f", 64),
			inbounds:    append([]*model.Inbound{ib}, extraInbounds...),
			attachments: atts,
			clients:     stats,
		}
		peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
			return makeValidScopedProof(peer, ib, proofClients, 0)
		}
		srv := peer.server(t)
		node := makeScopedImportNode(t, db, srv, "sem-"+tag, peer.guid, []string{tag}, 1700000000000)
		return node, runtime.NewManager(runtime.LocalDeps{})
	}

	sUpper := fmt.Sprintf(`{"clients":[{"id":%q,"email":"distinct-upper@example.test","enable":true,"subId":"sub-u-case","created_at":1710000001000}],"decryption":"none"}`, upperUUID)
	n1, m1 := makeSimple(t, 91, "sem-uuid-case", 49101, sUpper, []string{"distinct-upper@example.test"}, []runtime.ScopedImportProofClient{{Email: "distinct-upper@example.test", CreatedAt: 1710000001000, SubID: "sub-u-case"}})
	res1, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), m1, n1.Id, NodeScopedInboundImportRequest{RemoteInboundID: 91, Tag: "sem-uuid-case"}, &NodeConfigFence{})
	if err != nil || res1.Outcome != ScopedImportOutcomeConflict || res1.Reason != "credential_conflict" {
		t.Fatalf("case-variant UUID master conflict = (%+v, %v), want (conflict, credential_conflict)", res1, err)
	}

	// 2. Duplicate candidate UUID differing only in hex case -> shared_credential.
	sDupCase := fmt.Sprintf(`{"clients":[{"id":%q,"email":"dup-a@example.test","enable":true,"subId":"sub-da"},{"id":%q,"email":"dup-b@example.test","enable":true,"subId":"sub-db"}],"decryption":"none"}`,
		"71111111-1111-4111-8111-ABCDEF000001", "71111111-1111-4111-8111-abcdef000001")
	n2, m2 := makeSimple(t, 92, "sem-dup-case", 49102, sDupCase, []string{"dup-a@example.test", "dup-b@example.test"}, nil)
	res2, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), m2, n2.Id, NodeScopedInboundImportRequest{RemoteInboundID: 92, Tag: "sem-dup-case"}, &NodeConfigFence{})
	if err != nil || res2.Outcome != ScopedImportOutcomeConflict || res2.Reason != "shared_credential" {
		t.Fatalf("duplicate candidate case-variant UUID = (%+v, %v), want (conflict, shared_credential)", res2, err)
	}

	// 3. Escaped JSON legacy-only membership on master (\u0040) is caught by typed decoding (not bypassed by raw text).
	escapedSettings := `{"clients":[{"id":"72222222-2222-4222-8222-222222222222","email":"escaped\u0040example.test","enable":true,"subId":"sub-esc-m"}],"decryption":"none"}`
	if err := db.Create(&model.Inbound{UserId: 1, Tag: "master-escaped-ib", Enable: true, Listen: "0.0.0.0", Port: 49103, Protocol: model.VLESS, Settings: escapedSettings}).Error; err != nil {
		t.Fatal(err)
	}
	sEscCand := `{"clients":[{"id":"73333333-3333-4333-8333-333333333333","email":"escaped@example.test","enable":true,"subId":"sub-esc-c","created_at":1710000001000}],"decryption":"none"}`
	n3, m3 := makeSimple(t, 93, "sem-escaped", 49104, sEscCand, []string{"escaped@example.test"}, []runtime.ScopedImportProofClient{{Email: "escaped@example.test", CreatedAt: 1710000001000, SubID: "sub-esc-c"}})
	res3, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), m3, n3.Id, NodeScopedInboundImportRequest{RemoteInboundID: 93, Tag: "sem-escaped"}, &NodeConfigFence{})
	if err != nil || res3.Outcome != ScopedImportOutcomeConflict || res3.Reason != "legacy_settings_conflict" {
		t.Fatalf("escaped legacy membership = (%+v, %v), want (conflict, legacy_settings_conflict)", res3, err)
	}

	// 4. Valid disjoint legacy string-number Settings ("totalGB":"100","limitIp":"2") on master normalize cleanly without blocking import.
	legacyStrNumSettings := `{"clients":[{"id":"74444444-4444-4444-8444-444444444444","email":"other-v2@example.test","enable":true,"totalGB":"100","limitIp":"2","subId":"sub-v2"}],"decryption":"none"}`
	if err := db.Create(&model.Inbound{UserId: 1, Tag: "master-v2-legacy", Enable: true, Listen: "0.0.0.0", Port: 49105, Protocol: model.VLESS, Settings: legacyStrNumSettings}).Error; err != nil {
		t.Fatal(err)
	}
	sDisj := `{"clients":[{"id":"75555555-5555-4555-8555-555555555555","email":"clean-after-v2@example.test","enable":true,"subId":"sub-clean-v2","created_at":1710000001000}],"decryption":"none"}`
	n4, m4 := makeSimple(t, 94, "sem-v2-ok", 49106, sDisj, []string{"clean-after-v2@example.test"}, []runtime.ScopedImportProofClient{{Email: "clean-after-v2@example.test", CreatedAt: 1710000001000, SubID: "sub-clean-v2"}})
	res4, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), m4, n4.Id, NodeScopedInboundImportRequest{RemoteInboundID: 94, Tag: "sem-v2-ok"}, &NodeConfigFence{})
	if err != nil || res4.Outcome != ScopedImportOutcomeImported {
		t.Fatalf("valid disjoint legacy v2 normalization = (%+v, %v), want imported", res4, err)
	}

	// 5. Malformed undecodable sibling Settings on snapshot/receiver fails closed with malformed_settings (no substring guessing).
	malformedSibling := &model.Inbound{
		Id: 99, Tag: "sib-corrupt", Port: 49107, Protocol: model.VLESS,
		Settings: `{"clients":[{"id":"76666666-6666-4666-8666-666666666666","email":"other@example.test","subId":"sub-corrupt-hit"`,
	}
	sCand5 := `{"clients":[{"id":"76666666-6666-4666-8666-666666666666","email":"fresh5@example.test","enable":true,"subId":"sub-corrupt-hit","created_at":1710000001000}],"decryption":"none"}`
	n5, m5 := makeSimple(t, 95, "sem-malformed-sib", 49108, sCand5, []string{"fresh5@example.test"}, []runtime.ScopedImportProofClient{{Email: "fresh5@example.test", CreatedAt: 1710000001000, SubID: "sub-corrupt-hit"}}, malformedSibling)
	res5, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), m5, n5.Id, NodeScopedInboundImportRequest{RemoteInboundID: 95, Tag: "sem-malformed-sib"}, &NodeConfigFence{})
	if err != nil || res5.Outcome != ScopedImportOutcomeDeferred || res5.Reason != "malformed_settings" {
		t.Fatalf("malformed sibling = (%+v, %v), want (deferred, malformed_settings)", res5, err)
	}

	// 6. Receiver-side proof also rejects uppercase/lowercase UUID collision on distinct receiver client records.
	if err := db.Where("key = ?", "panelGuid").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "panelGuid", Value: "recv-guid-sem-uuid"}).Error; err != nil {
		t.Fatal(err)
	}
	recvIb := model.Inbound{
		UserId: 1, Tag: "recv-upper-uuid", Enable: true, Listen: "0.0.0.0", Port: 49109, Protocol: model.VLESS,
		Settings:     fmt.Sprintf(`{"clients":[{"id":%q,"email":"recv-u1@example.test","enable":true,"subId":"sub-ru1","created_at":1710000001000}],"decryption":"none"}`, upperUUID),
		TrafficReset: "never",
	}
	if err := db.Create(&recvIb).Error; err != nil {
		t.Fatal(err)
	}
	recvRec := model.ClientRecord{
		Email: "recv-u1@example.test", UUID: upperUUID, SubID: "sub-ru1", CreatedAt: 1710000001000, ReplicaProvenance: model.ClientReplicaProvenanceLocal,
	}
	if err := db.Create(&recvRec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: recvRec.Id, InboundId: recvIb.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: recvIb.Id, Email: recvRec.Email, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	snap, err := svc.GetNodeTrafficSnapshot(t.Context(), 1, "", "0", true)
	if err != nil {
		t.Fatal(err)
	}
	proofResp, err := svc.GetScopedInboundImportProof(t.Context(), 1, recvIb.Id, recvIb.Tag, snap.Revision)
	if err != nil || proofResp.Eligible || proofResp.Reason != "shared_credential" {
		t.Fatalf("receiver case-variant UUID collision = (%+v, %v), want shared_credential", proofResp, err)
	}

	// 6b. Exact literal password semantics (no TrimSpace bypass or false parity on Trojan credentials).
	if err := db.Create(&model.ClientRecord{Email: "orphan-tr-exact@example.test", Password: "trojan-exact-pass", SubID: "sub-tr-ex"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientRecord{Email: "orphan-tr-padded@example.test", Password: " trojan-padded ", SubID: "sub-tr-pad"}).Error; err != nil {
		t.Fatal(err)
	}
	makeTrojan := func(t *testing.T, id int, tag string, port int, email, pass, sub string) (model.Node, *runtime.Manager) {
		t.Helper()
		settings := fmt.Sprintf(`{"clients":[{"password":%q,"email":%q,"enable":true,"subId":%q,"created_at":1710000001000}],"fallbacks":[]}`, pass, email, sub)
		ib := &model.Inbound{
			Id: id, Tag: tag, Remark: tag, Enable: true, Listen: "0.0.0.0", Port: port, Protocol: model.Trojan,
			Up: 10, Down: 20, Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
		}
		peer := &fakeScopedImportPeer{
			guid:        "guid-tr-" + tag,
			caps:        wirecodec.NodeCaps,
			revision:    strings.Repeat("5", 64),
			inbounds:    []*model.Inbound{ib},
			attachments: []runtime.NodeSnapshotAttachment{{InboundID: id, Email: email}},
			clients:     []runtime.NodeClientTraffic{{ID: id * 10, InboundID: id, Email: email, Enable: true, Up: 10, Down: 20}},
		}
		peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
			return makeValidScopedProof(peer, ib, []runtime.ScopedImportProofClient{{Email: email, CreatedAt: 1710000001000, SubID: sub}}, 0)
		}
		srv := peer.server(t)
		return makeScopedImportNode(t, db, srv, "tr-"+tag, peer.guid, []string{tag}, 1700000000000), runtime.NewManager(runtime.LocalDeps{})
	}
	nTrExact, mTrExact := makeTrojan(t, 96, "tr-exact", 49110, "tr-new-exact@example.test", "trojan-exact-pass", "sub-tr-new1")
	resTrExact, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mTrExact, nTrExact.Id, NodeScopedInboundImportRequest{RemoteInboundID: 96, Tag: "tr-exact"}, &NodeConfigFence{})
	if err != nil || resTrExact.Outcome != ScopedImportOutcomeConflict || resTrExact.Reason != "credential_conflict" {
		t.Fatalf("literal Trojan password collision = (%+v, %v), want (conflict, credential_conflict)", resTrExact, err)
	}
	nTrSpace, mTrSpace := makeTrojan(t, 97, "tr-space", 49111, "tr-new-space@example.test", " trojan-exact-pass ", "sub-tr-new2")
	resTrSpace, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mTrSpace, nTrSpace.Id, NodeScopedInboundImportRequest{RemoteInboundID: 97, Tag: "tr-space"}, &NodeConfigFence{})
	if err != nil || resTrSpace.Outcome != ScopedImportOutcomeDeferred || resTrSpace.Reason != "malformed_settings" {
		t.Fatalf("whitespace-bearing Trojan candidate password = (%+v, %v), want (deferred, malformed_settings)", resTrSpace, err)
	}
	nTrClean, mTrClean := makeTrojan(t, 98, "tr-clean", 49112, "tr-new-clean@example.test", "trojan-padded", "sub-tr-new3")
	resTrClean, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), mTrClean, nTrClean.Id, NodeScopedInboundImportRequest{RemoteInboundID: 98, Tag: "tr-clean"}, &NodeConfigFence{})
	if err != nil || resTrClean.Outcome != ScopedImportOutcomeImported {
		t.Fatalf("distinct literal Trojan password vs padded orphan = (%+v, %v), want imported", resTrClean, err)
	}

	// 7. Shared fence lifecycle & deterministic old-sample / new-binding interleaving (no sleeps):
	// invalid/nonexistent ID never allocates; stale sample cannot replace live applying or
	// zero-lease awaitingObservation fence; DB generation change cannot inherit phase or domains.
	_, errInvalid := svc.ImportSelectedNodeInbound(t.Context(), 999991, NodeScopedInboundImportRequest{RemoteInboundID: 1, Tag: "no-node"})
	if !errors.Is(errInvalid, ErrNodeNotFound) {
		t.Fatalf("nonexistent node err = %v, want ErrNodeNotFound", errInvalid)
	}
	if ExistingNodeConfigFence(&model.Node{Id: 999991}) != nil {
		t.Fatalf("nonexistent node request allocated a shared fence entry")
	}
	nodeOld := &model.Node{Id: 888, CreatedAt: 1000, Enable: true, Guid: "g-old", Scheme: "http", Address: "127.0.0.1", Port: 2053, BasePath: "/"}
	nodeNew := &model.Node{Id: 888, CreatedAt: 2000, Enable: true, Guid: "g-new", Scheme: "http", Address: "127.0.0.1", Port: 2053, BasePath: "/"}
	fNew, relNew := AcquireNodeConfigFence(nodeNew)
	fNew.phase.Store(&nodeConfigPhase{applying: true})

	// Stale sample acquires while new binding is applying: must NOT overwrite or detach fNew.
	fOld, relOld := AcquireNodeConfigFence(nodeOld)
	if fOld == fNew || ExistingNodeConfigFence(nodeNew) != fNew || fNew.IsObservedClean() {
		t.Fatalf("stale sample replaced live applying fence for new enrollment")
	}
	// Transition new binding to zero-lease awaitingObservation; stale sample releases and prunes.
	fNew.phase.Store(&nodeConfigPhase{awaitingObservation: true})
	fNew.legacy = &legacyCounterObservation{node: *nodeNew, domains: map[string]legacyCounterDomain{"y@example.test": {copies: 1}}}
	relNew()
	relOld()
	PruneSharedNodeConfigFences(map[int]*model.Node{nodeNew.Id: nodeNew})
	if ExistingNodeConfigFence(nodeOld) != nil {
		t.Fatalf("stale enrollment entry survived prune after release")
	}
	fNewAgain, relNewAgain := AcquireNodeConfigFence(nodeNew)
	if fNewAgain != fNew || fNewAgain.IsObservedClean() || fNewAgain.legacy == nil {
		t.Fatalf("new enrollment lost original pointer, awaitingObservation phase, or legacy domain after stale interleaving")
	}
	relNewAgain()

	// Scoped import must also stay blocked while the current binding's shared fence is applying.
	fNew.phase.Store(&nodeConfigPhase{applying: true})
	nodeLiveApplying := model.Node{
		Name: "live-applying-node", Guid: "g-apply-live", Scheme: "http", Address: "127.0.0.1", Port: 2053, BasePath: "/",
		ApiToken: "tok-apply", Enable: true, Status: "online", AllowPrivateAddress: true, InboundSyncMode: "selected", InboundTags: []string{"in-c"},
		CreatedAt: 3000,
	}
	if err := db.Create(&nodeLiveApplying).Error; err != nil {
		t.Fatal(err)
	}
	fApply, relApply := AcquireNodeConfigFence(&nodeLiveApplying)
	fApply.phase.Store(&nodeConfigPhase{applying: true})
	resApply, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), nodeLiveApplying.Id, NodeScopedInboundImportRequest{RemoteInboundID: 1, Tag: "in-c"}, nil)
	relApply()
	if err != nil || resApply.Outcome != ScopedImportOutcomeDeferred || resApply.Reason != "config_apply_in_progress" {
		t.Fatalf("scoped import while applying = (%+v, %v), want (deferred, config_apply_in_progress)", resApply, err)
	}

	// DB restore bumps ConnectionGeneration: same numeric ID and enrollment cannot inherit phase or domains.
	setupClientNodeOrderDB(t)
	if ExistingNodeConfigFence(nodeNew) != nil {
		t.Fatalf("restored DB generation exposed stale shared fence via ExistingNodeConfigFence")
	}
	fRestored, relRestored := AcquireNodeConfigFence(nodeNew)
	defer relRestored()
	if fRestored == fNew || !fRestored.IsObservedClean() || fRestored.legacy != nil {
		t.Fatalf("restored DB generation inherited old fence, phase, or legacy domains")
	}
	PruneSharedNodeConfigFences(map[int]*model.Node{})
}

func TestScopedSelectedInboundImportScaleQualification(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	const clientCount = 1000
	clientsJSON := make([]map[string]any, 0, clientCount)
	atts := make([]runtime.NodeSnapshotAttachment, 0, clientCount)
	stats := make([]runtime.NodeClientTraffic, 0, clientCount)
	proofClients := make([]runtime.ScopedImportProofClient, 0, clientCount)
	for i := range clientCount {
		email := fmt.Sprintf("scale-%04d@example.test", i)
		uid := fmt.Sprintf("80000000-0000-4000-8000-%012d", i+1)
		sub := fmt.Sprintf("sub-scale-%04d", i)
		created := int64(1710000000000 + i)
		clientsJSON = append(clientsJSON, map[string]any{
			"id": uid, "email": email, "enable": true, "subId": sub, "created_at": created,
		})
		atts = append(atts, runtime.NodeSnapshotAttachment{InboundID: 120, Email: email})
		stats = append(stats, runtime.NodeClientTraffic{ID: 10000 + i, InboundID: 120, Email: email, Enable: true, Up: int64(100 + i), Down: int64(200 + i)})
		proofClients = append(proofClients, runtime.ScopedImportProofClient{Email: email, CreatedAt: created, SubID: sub})
	}
	rawSettings, err := json.Marshal(map[string]any{"clients": clientsJSON, "decryption": "none"})
	if err != nil {
		t.Fatal(err)
	}
	ibC := &model.Inbound{
		Id: 120, Tag: "in-scale-1k", Remark: "Scale 1k", Enable: true, Listen: "0.0.0.0", Port: 49200, Protocol: model.VLESS,
		Up: 500000, Down: 700000, Settings: string(rawSettings), StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
	}
	peer := &fakeScopedImportPeer{
		guid:        "guid-scale-1k",
		caps:        wirecodec.NodeCaps,
		revision:    strings.Repeat("7", 64),
		inbounds:    []*model.Inbound{ibC},
		attachments: atts,
		clients:     stats,
	}
	peer.proofFn = func(_ int, _ runtime.ScopedInboundImportProofRequest) runtime.ScopedInboundImportProof {
		return makeValidScopedProof(peer, ibC, proofClients, 0)
	}
	srv := peer.server(t)
	dirtyAt := time.Now().UnixMilli()
	node1 := makeScopedImportNode(t, db, srv, "scale-node-1", peer.guid, []string{"in-scale-1k"}, dirtyAt)
	node2 := makeScopedImportNode(t, db, srv, "scale-node-2", "guid-scale-2", []string{"n2-existing"}, dirtyAt)

	// Seed the 482-ticket quarantine fixture (211 on node1 + 271 on node2).
	tickets := make([]model.NodePendingClientDelete, 0, 482)
	for i := range 211 {
		tickets = append(tickets, model.NodePendingClientDelete{
			NodeId: node1.Id, Email: fmt.Sprintf("sq1-%03d@example.test", i), Generation: fmt.Sprintf("sg1-%d", i),
			Identity: strings.Repeat("1", 64), QueuedAt: 1700000000000 + int64(i), RecoveryState: "original_identity_unavailable",
		})
	}
	for i := range 271 {
		tickets = append(tickets, model.NodePendingClientDelete{
			NodeId: node2.Id, Email: fmt.Sprintf("sq2-%03d@example.test", i), Generation: fmt.Sprintf("sg2-%d", i),
			Identity: strings.Repeat("2", 64), QueuedAt: 1700000000000 + int64(i), RecoveryState: "receiver_identity_mismatch",
		})
	}
	if err := db.CreateInBatches(&tickets, 200).Error; err != nil {
		t.Fatal(err)
	}

	// Seed a pre-existing 2-node roster alongside the 482 quarantine tickets so concurrent
	// other-node accounting progress and writer contention are measured realistically.
	n2Email := "node2-live@example.test"
	n2UID := "81000000-0000-4000-8000-000000000001"
	n2Settings := fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"enable":true,"subId":"sub-n2-live","created_at":1710000000000}],"decryption":"none"}`, n2UID, n2Email)
	n2Ib := model.Inbound{
		UserId: 1, NodeID: &node2.Id, OriginNodeGuid: node2.Guid, Tag: "n2-existing", Remark: "N2 Live",
		Enable: true, Listen: "0.0.0.0", Port: 49201, Protocol: model.VLESS, Settings: n2Settings,
		StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`, TrafficReset: "never",
	}
	if err := db.Create(&n2Ib).Error; err != nil {
		t.Fatal(err)
	}
	n2Rec := model.ClientRecord{Email: n2Email, UUID: n2UID, SubID: "sub-n2-live", CreatedAt: 1710000000000}
	if err := db.Create(&n2Rec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: n2Rec.Id, InboundId: n2Ib.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: n2Ib.Id, Email: n2Email, Enable: true, Up: 100, Down: 200}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodeClientTraffic{NodeId: node2.Id, Email: n2Email, Up: 100, Down: 200}).Error; err != nil {
		t.Fatal(err)
	}
	n2Fence := &NodeConfigFence{}
	n2Auth, err := n2Fence.Capture(t.Context(), &node2)
	if err != nil {
		t.Fatal(err)
	}
	n2Move, err := ReadNodeMovePollStamp(t.Context(), node2.Id)
	if err != nil {
		t.Fatal(err)
	}
	n2Snap := &runtime.TrafficSnapshot{
		StructuralRevision: strings.Repeat("9", 64),
		Inbounds: []*model.Inbound{{
			Id: 201, Tag: "n2-existing", OriginNodeGuid: node2.Guid, Protocol: model.VLESS, Listen: "0.0.0.0", Port: 49201,
			Settings: n2Settings, ClientStats: []xray.ClientTraffic{{InboundId: 201, Email: n2Email, Enable: true, Up: 600, Down: 900}},
		}},
	}

	// Trigger concurrent node2 accounting right as node1's proof returns (entering the writer).
	proofEntered := make(chan struct{})
	var proofOnce sync.Once
	peer.onProofCall = func() {
		proofOnce.Do(func() { close(proofEntered) })
	}
	type n2Result struct {
		wait time.Duration
		err  error
	}
	n2Done := make(chan n2Result, 1)
	go func() {
		<-proofEntered
		probeStart := time.Now()
		_, mergeErr := svc.MergeScheduledNodeTraffic(t.Context(), &node2, n2Snap, xray.NodeOnlinePoll{}, time.Now(), n2Move, n2Auth, false, nil)
		n2Done <- n2Result{wait: time.Since(probeStart), err: mergeErr}
	}()

	var memBefore, memAfter goruntime.MemStats
	goruntime.ReadMemStats(&memBefore)
	started := time.Now()
	fence := &NodeConfigFence{}
	res, err := svc.ImportSelectedNodeInboundWithFence(t.Context(), runtime.NewManager(runtime.LocalDeps{}), node1.Id, NodeScopedInboundImportRequest{
		RemoteInboundID: 120, Tag: "in-scale-1k",
	}, fence)
	elapsed := time.Since(started)
	n2Res := <-n2Done
	goruntime.ReadMemStats(&memAfter)
	if err != nil || res.Outcome != ScopedImportOutcomeImported || res.ClientCount != clientCount {
		t.Fatalf("1k-client import = (%+v, %v), want imported %d clients", res, err, clientCount)
	}
	if n2Res.err != nil {
		t.Fatalf("concurrent node2 accounting failed: %v", n2Res.err)
	}
	var n2Traffic xray.ClientTraffic
	if err := db.Where("email = ?", n2Email).First(&n2Traffic).Error; err != nil || n2Traffic.Up != 600 || n2Traffic.Down != 900 {
		t.Fatalf("concurrent node2 accounting did not progress: %+v err=%v", n2Traffic, err)
	}

	var gotLinks, gotTraffics, gotBaselines, gotTickets int64
	_ = db.Table("client_inbounds").Where("inbound_id = ?", res.CentralInboundId).Count(&gotLinks).Error
	_ = db.Model(&xray.ClientTraffic{}).Where("inbound_id = ?", res.CentralInboundId).Count(&gotTraffics).Error
	_ = db.Model(&model.NodeClientTraffic{}).Where("node_id = ?", node1.Id).Count(&gotBaselines).Error
	_ = db.Model(&model.NodePendingClientDelete{}).Count(&gotTickets).Error
	if gotLinks != clientCount || gotTraffics != clientCount || gotBaselines != clientCount || gotTickets != 482 {
		t.Fatalf("scale state mismatch: links=%d traffics=%d baselines=%d tickets=%d", gotLinks, gotTraffics, gotBaselines, gotTickets)
	}
	allocDeltaKB := int64(memAfter.TotalAlloc-memBefore.TotalAlloc) / 1024
	heapInuseKB := int64(memAfter.HeapInuse) / 1024
	t.Logf("fixture=1k-disjoint+482-tickets+2-node-roster (%s): elapsed=%v concurrent_other_node_wait=%v heap_inuse_kb=%d total_alloc_kb=%d",
		db.Name(), elapsed, n2Res.wait, heapInuseKB, allocDeltaKB)
}
