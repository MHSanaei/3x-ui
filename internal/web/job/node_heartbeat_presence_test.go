package job

import (
	"context"
	"encoding/json"
	"errors"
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

func TestNodeHeartbeatPresenceSurvivesSnapshotTimeout(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "presence.db"))
	db := database.GetDB()
	process := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(process))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	manager := runtime.NewManager(runtime.LocalDeps{})
	runtime.SetManager(manager)
	t.Cleanup(func() { runtime.SetManager(nil) })
	requested := make(chan struct{}, 4)
	var beats atomic.Int32
	var warm atomic.Bool
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
		switch {
		case strings.HasSuffix(r.URL.Path, "/server/status"):
			w.Header().Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
			if r.Header.Get(xray.NodeOnlineHeader) == "" {
				beats.Add(1)
				_, _ = w.Write([]byte(`{"success":true,"obj":{"panelGuid":"peer"}}`))
				return
			}
			if r.Header.Get(xray.NodeOnlineHeader) != xray.NodeOnlineVersion {
				t.Errorf("presence request did not negotiate the version")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true, "obj": map[string]string{"panelGuid": "peer"},
				"nodeOnline": xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
					"peer": {Emails: []string{"present", "outside"}, Active: []string{"test"}},
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/trafficSnapshot"):
			if warm.Load() {
				if r.URL.Query().Get("revision") != "warm" {
					t.Error("warm snapshot dropped its known revision")
				}
				requested <- struct{}{}
				<-r.Context().Done()
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": runtime.NodeTrafficSnapshotV1{
				Version: 1, Revision: "warm",
				Structure: &runtime.NodeSnapshotStructure{
					Inbounds:    []*model.Inbound{{Id: 1, Tag: "test", Enable: true}},
					Attachments: []runtime.NodeSnapshotAttachment{{InboundID: 1, Email: "present"}},
				},
				InboundTraffic: []runtime.NodeInboundTraffic{{ID: 1}},
				Clients:        []runtime.NodeClientTraffic{{ID: 1, InboundID: 1, Email: "present", Enable: true}},
			}})
		default:
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
		}
	}))
	t.Cleanup(peer.Close)
	address, err := url.Parse(peer.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	node := &model.Node{Enable: true, Status: "online", Guid: "peer", Scheme: "http", Address: address.Hostname(), Port: port, BasePath: "/", ApiToken: "test", AllowPrivateAddress: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	ib := model.Inbound{UserId: 1, NodeID: &node.Id, Tag: "test", Enable: true}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&service.ClientService{}).SyncInbound(db, ib.Id, []model.Client{{Email: "present", Enable: true}}); err != nil {
		t.Fatal(err)
	}
	remote, err := manager.RemoteFor(node)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.ListInboundOptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.FetchTrafficSnapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	warm.Store(true)
	heartbeat := NewNodeHeartbeatJob()
	accounting := NewNodeTrafficSyncJob()
	t.Cleanup(accounting.Close)
	state := &nodePollState{}
	for range 2 {
		started := time.Now()
		heartbeat.probe(t.Context(), node, database.ConnectionGeneration(), nil)
		publication := time.Since(started)
		before := process.GetNodeOnlineObservations(time.Now())[node.Id]
		if before.Status != "fresh" || before.Synced != 1 || before.Total != 2 {
			t.Fatalf("heartbeat observation: %+v", before)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		accounting.syncOne(ctx, manager, node, false, false, time.Second, process.BeginNodeOnlinePoll(node.Id), state, 0)
		cancel()
		select {
		case <-requested:
		default:
			t.Fatal("the warm compact snapshot request never reached the timed-out transport")
		}
		after := process.GetNodeOnlineObservations(time.Now())[node.Id]
		if after != before || state.consecutiveSnapshotFailures == 0 || !state.lastAccounting.IsZero() {
			t.Fatalf("snapshot failure changed presence or was not recorded: before=%+v after=%+v state=%+v", before, after, state)
		}
		t.Logf("presence_published_ms=%d observed_age_ms=%d accounting_failure_streak=%d", publication.Milliseconds(), time.Since(time.UnixMilli(before.ObservedAt)).Milliseconds(), state.consecutiveSnapshotFailures)
	}
	if beats.Load() != 2 {
		t.Fatal("heartbeat did not continue during persistent snapshot failure")
	}
}

func TestNodeHeartbeatSlowPresenceKeepsLivenessAndLastSample(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "slow-presence.db"))
	db := database.GetDB()
	p := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(p))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	var slow atomic.Bool
	entered := make(chan struct{})
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/server/status") {
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		}
		w.Header().Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
		if r.Header.Get(xray.NodeOnlineHeader) == "" {
			_, _ = w.Write([]byte(`{"success":true,"obj":{"panelGuid":"peer"}}`))
			return
		}
		if slow.Load() {
			_, _ = w.Write([]byte(`{"success":true,"obj":{"panelGuid":"peer"},"nodeOnline":{"hosts":{"peer":{"emails":["`))
			_, _ = w.Write([]byte(strings.Repeat("x", xray.NodeOnlineMaxReportBytes-512)))
			w.(http.Flusher).Flush()
			close(entered)
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"obj":{"panelGuid":"peer"},"nodeOnline":{"hosts":{"peer":{"emails":[],"active":[]}}}}`))
	}))
	t.Cleanup(peer.Close)
	u, err := url.Parse(peer.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	n := model.Node{Enable: true, Status: "online", Guid: "peer", Scheme: u.Scheme, Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true}
	if err := db.Create(&n).Error; err != nil {
		t.Fatal(err)
	}
	j := NewNodeHeartbeatJob()
	t.Cleanup(j.Close)
	j.generation = database.ConnectionGeneration()
	j.health[n.Id] = &nodeHealth{enrollment: &n, ctx: t.Context(), cancel: func() {}}
	if patch := j.probe(t.Context(), &n, database.ConnectionGeneration(), nil); patch.Status != "online" {
		t.Fatalf("initial heartbeat offline: %+v", patch)
	}
	before := p.GetNodeOnlineObservations(time.Now())[n.Id]
	if before.Status != "fresh" {
		t.Fatalf("initial sample: %+v", before)
	}
	slow.Store(true)
	done := make(chan service.HeartbeatPatch, 1)
	go func() { done <- j.probe(t.Context(), &n, database.ConnectionGeneration(), nil) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("presence response did not start")
	}
	if _, status, _, _, err := j.nodeService.NodeSyncState(n.Id); err != nil || status != "online" {
		t.Fatalf("optional report blocked the liveness update: status=%q err=%v", status, err)
	}
	select {
	case patch := <-done:
		if patch.Status != "online" {
			t.Fatalf("optional report changed liveness: %+v", patch)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("presence request did not honor its budget")
	}
	if after := p.GetNodeOnlineObservations(time.Now())[n.Id]; after != before {
		t.Fatalf("optional timeout changed last valid sample: before=%+v after=%+v", before, after)
	}
	counts := j.health[n.Id].presence.counts
	if counts["publish/published_complete"] != 1 || counts["http/deadline"] != 1 || len(counts) != 2 {
		t.Fatalf("presence diagnostics did not distinguish HTTP timeout from publication: %v", counts)
	}
}

func TestNodeHeartbeatRenegotiatesPresenceWithoutRestart(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "presence-transition.db"))
	db := database.GetDB()
	p := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(p))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	var phase atomic.Uint64
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/server/status") {
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		}
		current := phase.Load()
		body := map[string]any{"success": true, "obj": map[string]any{"panelGuid": "peer", "uptime": 100 + current}}
		if current != 2 {
			w.Header().Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
			if r.Header.Get(xray.NodeOnlineHeader) == xray.NodeOnlineVersion {
				emails := []string{"present", "outside"}
				if current == 3 {
					emails = []string{}
				}
				body["nodeOnline"] = xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
					"peer": {Emails: emails, Active: []string{}},
				}}
			}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(peer.Close)
	u, err := url.Parse(peer.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	node := model.Node{Enable: true, Status: "online", Guid: "peer", Scheme: u.Scheme, Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{UserId: 1, NodeID: &node.Id, Tag: "test", Enable: true}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&service.ClientService{}).SyncInbound(db, inbound.Id, []model.Client{{Email: "present", Enable: true}}); err != nil {
		t.Fatal(err)
	}
	j := NewNodeHeartbeatJob()
	t.Cleanup(j.Close)
	j.generation = database.ConnectionGeneration()
	j.nodes = map[int]*model.Node{node.Id: &node}
	j.reconcileHealth(false)
	beatWith := func(ctx context.Context, step uint64, capable bool, after func(service.HeartbeatPatch)) {
		t.Helper()
		phase.Store(step)
		patch := j.probe(ctx, &node, j.generation, after)
		if patch.Status != "online" || patch.Guid != "peer" || patch.UptimeSecs != 100+step || patch.SupportsOnline != capable {
			t.Fatalf("heartbeat %d changed the enrollment or liveness: %+v", step, patch)
		}
	}
	beat := func(step uint64, capable bool) {
		t.Helper()
		beatWith(t.Context(), step, capable, nil)
	}
	beat(2, false)
	if state := j.health[node.Id].presence; state.counts["legacy_scope/legacy_no_fence"] != 1 || !state.lastFailure.at.IsZero() {
		t.Fatalf("ordinary legacy heartbeat became a failure: %+v", state)
	}

	sample := func() xray.NodeOnlineObservation { return p.GetNodeOnlineObservations(time.Now())[node.Id] }
	beat(1, true)
	initial := sample()
	if initial.Status != "fresh" || initial.Synced != 1 || initial.Total != 2 {
		t.Fatalf("initial presence: %+v", initial)
	}
	oldSnapshot := p.BeginNodeOnlinePoll(node.Id)
	late, err := j.inboundService.BeginNodePresencePoll(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const failScopeRead = "test:presence_source_capture"
	if err := db.Callback().Row().Before("gorm:row").Register(failScopeRead, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "InboundMoveJob" {
			_ = tx.AddError(errors.New("injected source capture failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	beat(2, false)
	state := &j.health[node.Id].presence
	if err := db.Callback().Row().Remove(failScopeRead); err != nil {
		t.Fatal(err)
	}
	if got := state.lastFailure.attempt; got.Phase != "legacy_scope" || got.Outcome != "db_read" || got.WriterWait != 0 {
		t.Fatalf("failed source capture was not recorded before writer submission: %+v", got)
	}
	beatWith(ctx, 2, false, func(service.HeartbeatPatch) { cancel() })
	if got := state.lastFailure.attempt; got.Phase != "legacy_writer_wait" || got.Outcome != "canceled" || got.Recheck != 0 {
		t.Fatalf("canceled downgrade was not attributed to writer admission: %+v", got)
	}
	beatWith(t.Context(), 2, false, func(service.HeartbeatPatch) { p.BeginNodeOnlinePresencePoll(node.Id) })
	if got := state.lastFailure.attempt; got.Phase != "legacy_publish" || got.Outcome != xray.PresenceSuperseded {
		t.Fatalf("superseded downgrade was not recorded: %+v", got)
	}
	beatWith(t.Context(), 2, false, func(service.HeartbeatPatch) {
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("guid", "changed").Error; err != nil {
			t.Fatal(err)
		}
	})
	if got := state.lastFailure.attempt; got.Phase != "legacy_recheck" || got.Outcome != "scope_changed" {
		t.Fatalf("stale downgrade binding was not rejected in recheck: %+v", got)
	}
	if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("guid", "peer").Error; err != nil {
		t.Fatal(err)
	}
	var restore func()
	beatWith(t.Context(), 2, false, func(service.HeartbeatPatch) {
		restore = service.SetXrayProcessForTest(xray.NewTestProcess(nil, ""))
	})
	restore()
	if got := state.lastFailure.attempt; got.Phase != "legacy_publish" || got.Outcome != xray.PresenceProcessChanged {
		t.Fatalf("process replacement was not recorded: %+v", got)
	}
	beat(2, false)
	if state.counts["legacy_publish/legacy_allowed"] != 1 || state.lastFailure.recoveredAt.IsZero() {
		t.Fatalf("successful downgrade was not recorded as recovery: %+v", state)
	}
	oldSnapshot.Fail(p, "fetch")
	if got := sample(); got != initial {
		t.Fatalf("capability transition changed the last observation: %+v", got)
	}
	oldReport := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{"peer": {Emails: []string{}, Active: []string{}}}}
	if _, err := j.inboundService.PublishNodePresence(t.Context(), &node, late, node.Guid, oldReport, sent); err != nil {
		t.Fatal(err)
	}
	if got := sample(); got != initial {
		t.Fatalf("obsolete presence republished after capability loss: %+v", got)
	}
	stamp, err := service.ReadNodeMovePollStamp(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	legacy := &runtime.TrafficSnapshot{
		Inbounds:     []*model.Inbound{{Id: inbound.Id, Tag: inbound.Tag, Enable: true, Settings: `{"clients":[{"email":"present","enable":true}]}`}},
		OnlineEmails: []string{"present"},
	}
	observed := time.Now()
	if _, err := j.inboundService.MergeOnlineNodeTraffic(t.Context(), &node, legacy, false, false, p.BeginNodeOnlinePoll(node.Id), observed, stamp); err != nil {
		t.Fatal(err)
	}
	fallback := sample()
	if fallback.Status != "fresh" || fallback.Synced != 1 || fallback.Total != 1 || fallback.ObservedAt != observed.UnixMilli() {
		t.Fatalf("legacy snapshot could not publish after capability loss: %+v", fallback)
	}
	snapshot := p.BeginNodeOnlinePoll(node.Id)
	beat(3, true)
	restored := sample()
	if restored.Status != "fresh" || restored.Synced != 0 || restored.Total != 0 {
		t.Fatalf("restored presence did not publish measured zero: %+v", restored)
	}
	snapshot.Fail(p, "fetch")
	if got := sample(); got != restored {
		t.Fatalf("legacy snapshot overrode the restored presence source: %+v", got)
	}
}

func TestNodeHeartbeatPresenceSplitBudgetAndSourceDeadline(t *testing.T) {
	t.Run("publish_context_caps_at_source_age", func(t *testing.T) {
		sent := time.Now()
		nearExpired := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
			"peer": {AgeMs: xray.NodeOnlineMaxAge.Milliseconds() - 300},
		}}
		ctx, cancel := presencePublishContext(t.Context(), sent, nearExpired, nodeHeartbeatPresencePublishTimeout)
		defer cancel()
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("publish context missing deadline")
		}
		want := sent.Add(300 * time.Millisecond)
		if deadline.After(want.Add(5 * time.Millisecond)) {
			t.Fatalf("publish deadline %v exceeded original source expiry %v", deadline, want)
		}
		// Fresh report gets the full publish budget independent of the 1.5s HTTP budget.
		fresh := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
			"peer": {AgeMs: 0},
		}}
		freshCtx, cancelFresh := presencePublishContext(t.Context(), sent, fresh, nodeHeartbeatPresencePublishTimeout)
		defer cancelFresh()
		freshDeadline, ok := freshCtx.Deadline()
		if !ok || time.Until(freshDeadline) <= nodeHeartbeatPresenceTimeout {
			t.Fatalf("fresh report did not receive separate publish budget: remaining=%v", time.Until(freshDeadline))
		}
	})

	t.Run("slow_http_still_publishes_with_fresh_budget", func(t *testing.T) {
		dbtest.InitDB(t, filepath.Join(t.TempDir(), "split-budget.db"))
		db := database.GetDB()
		p := xray.NewTestProcess(nil, "")
		t.Cleanup(service.SetXrayProcessForTest(p))
		service.StartTrafficWriter()
		t.Cleanup(service.StopTrafficWriter)

		peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
			if r.Header.Get(xray.NodeOnlineHeader) == "" {
				_, _ = w.Write([]byte(`{"success":true,"obj":{"panelGuid":"peer"}}`))
				return
			}
			// Simulate an HTTP response consuming ~150ms before publication begins.
			select {
			case <-time.After(150 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true, "obj": map[string]string{"panelGuid": "peer"},
				"nodeOnline": xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
					"peer": {AgeMs: 200, Emails: []string{"present"}, Active: []string{"test"}},
				}},
			})
		}))
		t.Cleanup(peer.Close)
		u, err := url.Parse(peer.URL)
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil {
			t.Fatal(err)
		}
		n := model.Node{Enable: true, Status: "online", Guid: "peer", Scheme: u.Scheme, Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true}
		if err := db.Create(&n).Error; err != nil {
			t.Fatal(err)
		}
		ib := model.Inbound{UserId: 1, NodeID: &n.Id, Tag: "test", Enable: true}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.ClientService{}).SyncInbound(db, ib.Id, []model.Client{{Email: "present", Enable: true}}); err != nil {
			t.Fatal(err)
		}
		j := NewNodeHeartbeatJob()
		t.Cleanup(j.Close)
		j.generation = database.ConnectionGeneration()
		j.health[n.Id] = &nodeHealth{enrollment: &n, ctx: t.Context(), cancel: func() {}}

		if patch := j.probe(t.Context(), &n, j.generation, nil); patch.Status != "online" {
			t.Fatalf("probe failed: %+v", patch)
		}
		obs := p.GetNodeOnlineObservations(time.Now())[n.Id]
		if obs.Status != "fresh" || obs.Synced != 1 || obs.Total != 1 {
			t.Fatalf("split-budget presence observation = %+v", obs)
		}
		if age := time.Since(time.UnixMilli(obs.ObservedAt)); age < 200*time.Millisecond {
			t.Fatalf("original source AgeMs was bumped instead of preserved: age=%v", age)
		}
		if !j.broadcast {
			t.Fatal("completed presence publication did not mark websocket view dirty")
		}
		j.broadcast = false
		j.recordPresenceAttempt(&n, j.generation, service.NodePresenceAttempt{Phase: "publish", Outcome: xray.PresenceExpired})
		if !j.broadcast {
			t.Fatal("expired presence attempt with relay/display update did not mark websocket view dirty")
		}
	})
}

func TestNodeHeartbeatDelayedWriteRespectsEnrollmentCancelAndIndependentPeer(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "hb-delayed.db"))
	db := database.GetDB()
	p := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(p))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)

	newPeer := func(guid, email string) (*httptest.Server, model.Node) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
			if r.Header.Get(xray.NodeOnlineHeader) == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"obj":     map[string]any{"panelGuid": guid, "uptime": 321},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true, "obj": map[string]string{"panelGuid": guid},
				"nodeOnline": xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
					guid: {Emails: []string{email}, Active: []string{"tag-" + guid}},
				}},
			})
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
		n := model.Node{
			Name: guid, Enable: true, Status: "online", Guid: guid, Scheme: u.Scheme,
			Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true,
		}
		if err := db.Create(&n).Error; err != nil {
			t.Fatal(err)
		}
		ib := model.Inbound{UserId: 1, NodeID: &n.Id, Tag: "tag-" + guid, Enable: true}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.ClientService{}).SyncInbound(db, ib.Id, []model.Client{{Email: email, Enable: true}}); err != nil {
			t.Fatal(err)
		}
		return srv, n
	}

	_, peerA := newPeer("peer-a", "client-a")
	_, peerB := newPeer("peer-b", "client-b")

	j := NewNodeHeartbeatJob()
	t.Cleanup(j.Close)
	j.generation = database.ConnectionGeneration()
	j.health[peerA.Id] = &nodeHealth{enrollment: &peerA, ctx: t.Context(), cancel: func() {}}
	j.health[peerB.Id] = &nodeHealth{enrollment: &peerB, ctx: t.Context(), cancel: func() {}}

	// Sub-scenario 1: Peer A blocked in heartbeat persistence; Peer B finishes independently; canceling Peer A exits cleanly.
	peerAPaused := make(chan struct{})
	releasePeerA := make(chan struct{})
	unblockA := sync.OnceFunc(func() { close(releasePeerA) })
	var pauseAOnce sync.Once
	type peerACtxKey struct{}
	const hook = "test:pause_peer_a_hb"
	if err := db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "nodes" && tx.Statement.Context.Value(peerACtxKey{}) != nil {
			pauseAOnce.Do(func() {
				close(peerAPaused)
				select {
				case <-releasePeerA:
				case <-tx.Statement.Context.Done():
					tx.AddError(tx.Statement.Context.Err())
				}
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(hook) })

	ctxA, cancelA := context.WithCancel(context.WithValue(t.Context(), peerACtxKey{}, true))
	var peerAStatus atomic.Int32
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		j.probe(ctxA, &peerA, j.generation, func(service.HeartbeatPatch) { peerAStatus.Add(1) })
	}()
	defer func() { cancelA(); unblockA(); <-doneA }()

	select {
	case <-peerAPaused:
	case <-time.After(5 * time.Second):
		t.Fatal("peer A never reached heartbeat persistence")
	}

	// Peer B must persist its heartbeat and publish fresh presence while Peer A is paused.
	var peerBStatus atomic.Int32
	if patch := j.probe(t.Context(), &peerB, j.generation, func(service.HeartbeatPatch) { peerBStatus.Add(1) }); patch.Status != "online" {
		t.Fatalf("independent peer B probe failed: %+v", patch)
	}
	if peerBStatus.Load() != 1 {
		t.Fatalf("independent peer B status callback=%d, want 1", peerBStatus.Load())
	}
	obsB := p.GetNodeOnlineObservations(time.Now())[peerB.Id]
	if obsB.Status != "fresh" || obsB.Synced != 1 {
		t.Fatalf("independent peer B presence not fresh: %+v", obsB)
	}

	// Cancel Peer A while blocked: no status callback and no presence publication for Peer A.
	cancelA()
	select {
	case <-doneA:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled peer A probe did not exit promptly")
	}
	if peerAStatus.Load() != 0 {
		t.Fatalf("canceled peer A emitted %d status callbacks", peerAStatus.Load())
	}
	if obsA := p.GetNodeOnlineObservations(time.Now())[peerA.Id]; obsA.Status == "fresh" {
		t.Fatalf("canceled peer A published presence: %+v", obsA)
	}

	// Sub-scenario 2: Stale enrollment after endpoint edit must skip persistence, status callback, and presence.
	_ = db.Callback().Update().Remove(hook)
	if err := db.Model(&model.Node{}).Where("id = ?", peerA.Id).Update("address", "192.0.2.88").Error; err != nil {
		t.Fatal(err)
	}
	j.probe(t.Context(), &peerA, j.generation, func(service.HeartbeatPatch) { peerAStatus.Add(1) })
	if peerAStatus.Load() != 0 {
		t.Fatalf("stale enrollment emitted %d status callbacks", peerAStatus.Load())
	}
	if obsA := p.GetNodeOnlineObservations(time.Now())[peerA.Id]; obsA.Status == "fresh" {
		t.Fatalf("stale enrollment published presence: %+v", obsA)
	}
}

func TestNodeHeartbeatJobBoundedLanesAndStaleProbeOrder(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "hb-lanes.db"))
	db := database.GetDB()
	p := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(p))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)

	newPeer := func(guid, email string) model.Node {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
			if r.Header.Get(xray.NodeOnlineHeader) == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"obj":     map[string]any{"panelGuid": guid, "uptime": 200},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true, "obj": map[string]string{"panelGuid": guid},
				"nodeOnline": xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
					guid: {Emails: []string{email}, Active: []string{"tag-" + guid}},
				}},
			})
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
		n := model.Node{
			Name: guid, Enable: true, Status: "online", Guid: guid, Scheme: u.Scheme,
			Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "fixture", AllowPrivateAddress: true,
		}
		if err := db.Create(&n).Error; err != nil {
			t.Fatal(err)
		}
		ib := model.Inbound{UserId: 1, NodeID: &n.Id, Tag: "tag-" + guid, Enable: true}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.ClientService{}).SyncInbound(db, ib.Id, []model.Client{{Email: email, Enable: true}}); err != nil {
			t.Fatal(err)
		}
		return n
	}

	peerA := newPeer("lane-a", "email-a")
	peerB := newPeer("lane-b", "email-b")
	peerC := newPeer("lane-c", "email-c")

	// Occupy both bounded lanes with peerA and peerB; peerC waits queued until one lane frees.
	blockedA, blockedB := make(chan struct{}), make(chan struct{})
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	unblockA := sync.OnceFunc(func() { close(releaseA) })
	unblockB := sync.OnceFunc(func() { close(releaseB) })
	var onceA, onceB sync.Once
	const hook = "test:pause_bounded_lanes"
	if err := db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table != "nodes" {
			return
		}
		// Match by updated GUID so only peerA and peerB pause while peerC commits freely.
		updates, _ := tx.Statement.Dest.(map[string]any)
		switch updates["guid"] {
		case peerA.Guid:
			onceA.Do(func() {
				close(blockedA)
				select {
				case <-releaseA:
				case <-tx.Statement.Context.Done():
					tx.AddError(tx.Statement.Context.Err())
				}
			})
		case peerB.Guid:
			onceB.Do(func() {
				close(blockedB)
				select {
				case <-releaseB:
				case <-tx.Statement.Context.Done():
					tx.AddError(tx.Statement.Context.Err())
				}
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		unblockA()
		unblockB()
		_ = db.Callback().Update().Remove(hook)
	})

	j := NewNodeHeartbeatJob()
	j.limit = 2
	t.Cleanup(j.Close)
	j.Run()

	for name, ch := range map[string]chan struct{}{"peerA": blockedA, "peerB": blockedB} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not occupy bounded lane", name)
		}
	}
	// While both lanes are occupied, peerC must remain queued (not yet fresh).
	if obsC := p.GetNodeOnlineObservations(time.Now())[peerC.Id]; obsC.Status == "fresh" {
		t.Fatalf("queued peerC completed while all %d lanes were occupied: %+v", j.limit, obsC)
	}

	// Free one lane: queued peerC must drain and publish fresh presence even while peerB stays paused.
	unblockA()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if obsC := p.GetNodeOnlineObservations(time.Now())[peerC.Id]; obsC.Status == "fresh" && obsC.Synced == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if obsC := p.GetNodeOnlineObservations(time.Now())[peerC.Id]; obsC.Status != "fresh" || obsC.Synced != 1 {
		t.Fatalf("queued peerC did not drain after one lane freed: %+v", obsC)
	}
	unblockB()
	_ = db.Callback().Update().Remove(hook)

	// Stale probe arriving behind a newer stored last_heartbeat must skip status callback and presence.
	if err := db.Model(&model.Node{}).Where("id = ?", peerA.Id).Update("last_heartbeat", time.Now().Unix()+60).Error; err != nil {
		t.Fatal(err)
	}
	var staleStatus atomic.Int32
	j.probe(t.Context(), &peerA, j.generation, func(service.HeartbeatPatch) { staleStatus.Add(1) })
	if staleStatus.Load() != 0 {
		t.Fatalf("stale older probe emitted %d status callbacks", staleStatus.Load())
	}
}
