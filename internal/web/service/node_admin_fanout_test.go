package service

import (
	"context"
	"fmt"
	"io"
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
	"github.com/mhsanaei/3x-ui/v3/internal/util/version"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"

	"google.golang.org/protobuf/proto"
)

// fanoutGate holds every node call open until released, so a test sees how many
// nodes an operation reaches at once.
type fanoutGate struct {
	entered atomic.Int32
	release chan struct{}
	once    sync.Once
}

func newFanoutGate() *fanoutGate { return &fanoutGate{release: make(chan struct{})} }

func (g *fanoutGate) hold(ctx context.Context) error {
	g.entered.Add(1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.release:
		return nil
	}
}

func (g *fanoutGate) open() { g.once.Do(func() { close(g.release) }) }

func (g *fanoutGate) waitAll(t *testing.T, want int32, op string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for g.entered.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s reached %d of %d hanging nodes, want all of them at once", op, g.entered.Load(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type gatedNodeRuntime struct {
	fakeNodeRuntime
	gate *fanoutGate
}

func (r *gatedNodeRuntime) ResetInboundTraffic(ctx context.Context, _ *model.Inbound) error {
	return r.gate.hold(ctx)
}

func (r *gatedNodeRuntime) DelInbound(ctx context.Context, _ *model.Inbound) error {
	return r.gate.hold(ctx)
}

func gatedNodes(t *testing.T, gate *fanoutGate, n int) []int {
	t.Helper()
	mgr := useTestRuntimeManager(t)
	ids := make([]int, 0, n)
	for i := range n {
		node := &model.Node{Name: fmt.Sprintf("fanout-%d", i), Address: "127.0.0.1", Port: 2100 + i, ApiToken: "tok", Enable: true, Status: "online"}
		if err := database.GetDB().Create(node).Error; err != nil {
			t.Fatalf("create node: %v", err)
		}
		mgr.SetRuntimeOverride(node.Id, &gatedNodeRuntime{gate: gate})
		ids = append(ids, node.Id)
	}
	return ids
}

// Operations that touch every node walked them one at a time, so a few hanging
// nodes kept the request running for minutes past the panel's write timeout.
func TestResetAllTrafficsReachesNodesConcurrently(t *testing.T) {
	setupConflictDB(t)
	gate := newFanoutGate()
	for i, nodeID := range gatedNodes(t, gate, 3) {
		nodeInbound(t, nodeID, 46300+i, nil)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = (&InboundService{}).ResetAllTraffics()
	}()
	t.Cleanup(func() { gate.open(); <-done })
	gate.waitAll(t, 3, "ResetAllTraffics")
}

func TestDelInboundsPushesNodeDeletesConcurrently(t *testing.T) {
	setupConflictDB(t)
	gate := newFanoutGate()
	var inboundIDs []int
	for i, nodeID := range gatedNodes(t, gate, 3) {
		inboundIDs = append(inboundIDs, nodeInbound(t, nodeID, 46400+i, nil).Id)
	}
	done := make(chan struct{})
	var result BulkDelInboundResult
	var err error
	go func() {
		defer close(done)
		result, _, err = (&InboundService{}).DelInbounds(inboundIDs)
	}()
	t.Cleanup(func() { gate.open(); <-done })
	gate.waitAll(t, 3, "DelInbounds")
	gate.open()
	<-done
	if err != nil || result.Deleted != 3 || len(result.Skipped) != 0 {
		t.Fatalf("DelInbounds = %+v, %v; want 3 deleted", result, err)
	}
}

func TestUpdatePanelsReachesNodesConcurrently(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	gate := newFanoutGate()
	var ids []int
	for i := range 3 {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.HasSuffix(r.URL.Path, "server/updatePanel") {
				_ = gate.hold(r.Context())
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		}))
		t.Cleanup(srv.Close)
		host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
		portNum, _ := strconv.Atoi(port)
		node := &model.Node{
			Name: fmt.Sprintf("panel-%d", i), Scheme: "http", Address: host, Port: portNum, BasePath: "/",
			ApiToken: "tok", Enable: true, Status: "online", AllowPrivateAddress: true, TlsVerifyMode: "verify",
		}
		if err := database.GetDB().Create(node).Error; err != nil {
			t.Fatalf("create node: %v", err)
		}
		ids = append(ids, node.Id)
	}
	done := make(chan struct{})
	var results []NodeUpdateResult
	go func() {
		defer close(done)
		results, _ = (&NodeService{}).UpdatePanelsWithOptions(ids, PanelUpdateOptions{Mode: PanelUpdateLegacy})
	}()
	t.Cleanup(func() { gate.open(); <-done })
	gate.waitAll(t, 3, "UpdatePanels")
	gate.open()
	<-done
	if len(results) != len(ids) {
		t.Fatalf("UpdatePanels returned %d results for %d nodes", len(results), len(ids))
	}
	for i, res := range results {
		if res.Id != ids[i] || !res.OK {
			t.Fatalf("UpdatePanels result %d = %+v, want node %d updated, in request order", i, res, ids[i])
		}
	}
}

type recordedUpdateReq struct {
	mu       sync.Mutex
	called   bool
	hasDev   bool
	devVal   bool
	usedProt bool
}

func (r *recordedUpdateReq) snapshot() (called, hasDev, devVal, usedProt bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.called, r.hasDev, r.devVal, r.usedProt
}

type fakeUpdateNodeOpts struct {
	name        string
	liveVersion string
	liveGUID    string
	dbGUID      string
	statusCode  int
	protoMode   bool
	enable      bool
	status      string
	dbVersion   string
	onStatus    func()
}

func startFakeUpdateNode(t *testing.T, opts fakeUpdateNodeOpts) (*model.Node, *recordedUpdateReq) {
	t.Helper()
	rec := &recordedUpdateReq{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if opts.protoMode {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
		}
		if strings.HasSuffix(r.URL.Path, "server/status") {
			if opts.onStatus != nil {
				opts.onStatus()
			}
			if opts.statusCode != 0 && opts.statusCode != http.StatusOK {
				w.WriteHeader(opts.statusCode)
				return
			}
			if wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
				w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
				wire, _ := proto.Marshal(&nodepb.Envelope{
					Success: true,
					Obj: &nodepb.Envelope_ServerStatus{
						ServerStatus: &nodepb.ServerStatusResponse{
							Status: &nodepb.ServerStatus{PanelVersion: opts.liveVersion, PanelGuid: opts.liveGUID},
						},
					},
				})
				_, _ = w.Write(wire)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"success":true,"obj":{"panelVersion":%q,"panelGuid":%q}}`, opts.liveVersion, opts.liveGUID)
			return
		}
		if strings.HasSuffix(r.URL.Path, "server/updatePanel") {
			rec.mu.Lock()
			rec.called = true
			rec.hasDev = false
			rec.devVal = false
			rec.usedProt = wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type"))
			if rec.usedProt {
				var pbReq nodepb.UpdatePanelRequest
				if err := proto.Unmarshal(raw, &pbReq); err == nil && pbReq.Dev != nil {
					rec.hasDev = true
					rec.devVal = *pbReq.Dev
				}
			} else if len(raw) > 0 {
				if vals, err := url.ParseQuery(string(raw)); err == nil && vals.Has("dev") {
					rec.hasDev = true
					rec.devVal = vals.Get("dev") == "true"
				}
			}
			rec.mu.Unlock()
			if wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
				w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
				wire, _ := proto.Marshal(&nodepb.Envelope{Success: true})
				_, _ = w.Write(wire)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	portNum, _ := strconv.Atoi(port)
	node := &model.Node{
		Name: opts.name, Scheme: "http", Address: host, Port: portNum, BasePath: "/",
		Guid: opts.dbGUID, ApiToken: "tok", Enable: opts.enable, Status: opts.status,
		PanelVersion: opts.dbVersion, AllowPrivateAddress: true, TlsVerifyMode: "verify",
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node %s: %v", opts.name, err)
	}
	if !opts.enable {
		if err := database.GetDB().Model(node).Update("enable", false).Error; err != nil {
			t.Fatalf("disable node %s: %v", opts.name, err)
		}
		node.Enable = false
	}
	return node, rec
}

func TestUpdatePanelsPreserveChannelMixedFleetAndGuards(t *testing.T) {
	for _, protoMode := range []bool{false, true} {
		mode := "form"
		if protoMode {
			mode = "protobuf"
		}
		t.Run(mode, func(t *testing.T) {
			setupConflictDB(t)
			useTestRuntimeManager(t)

			// Stale DB panelVersion is deliberately opposite of live report to verify live probe authority.
			devNode, devRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "dev-node", liveVersion: "dev+11111111", liveGUID: "g-dev", dbGUID: "g-dev", statusCode: http.StatusOK, protoMode: protoMode, enable: true, status: "online", dbVersion: "3.10.0"})
			stableNode, stableRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "stable-node", liveVersion: "3.10.0", liveGUID: "g-st", dbGUID: "g-st", statusCode: http.StatusOK, protoMode: protoMode, enable: true, status: "online", dbVersion: "dev+99999999"})
			aheadStable, aheadRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "ahead-stable", liveVersion: "3.15.0", liveGUID: "g-ah", dbGUID: "g-ah", statusCode: http.StatusOK, protoMode: protoMode, enable: true, status: "online", dbVersion: "3.15.0"})
			old340, old340Rec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "old-340", liveVersion: "3.4.0", statusCode: http.StatusOK, protoMode: protoMode, enable: true, status: "online", dbVersion: "3.4.0"})
			old331, old331Rec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "old-331", liveVersion: "3.3.1", statusCode: http.StatusOK, protoMode: protoMode, enable: true, status: "online", dbVersion: "3.3.1"})
			unknownNode, unknownRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "third-party", liveVersion: "custom-fork-1.0", statusCode: http.StatusOK, protoMode: protoMode, enable: true, status: "online", dbVersion: "custom-fork-1.0"})
			emptyLive, emptyRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "empty-live", liveVersion: "", statusCode: http.StatusOK, protoMode: protoMode, enable: true, status: "online", dbVersion: "3.10.0"})
			probeFail, probeFailRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "probe-fail", liveVersion: "3.10.0", statusCode: http.StatusInternalServerError, protoMode: protoMode, enable: true, status: "online", dbVersion: "3.10.0"})
			disabledNode, disabledRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "disabled", liveVersion: "3.10.0", statusCode: http.StatusOK, protoMode: protoMode, enable: false, status: "online", dbVersion: "3.10.0"})
			offlineNode, offlineRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "offline", liveVersion: "dev+11111111", statusCode: http.StatusOK, protoMode: protoMode, enable: true, status: "offline", dbVersion: "dev+11111111"})

			var stableLookups, devLookups atomic.Int32
			publishedStable := "v3.14.0"
			ids := []int{
				devNode.Id, stableNode.Id, aheadStable.Id, old340.Id, old331.Id,
				unknownNode.Id, emptyLive.Id, probeFail.Id, disabledNode.Id, offlineNode.Id,
			}
			results, err := (&NodeService{}).UpdatePanelsWithOptions(ids, PanelUpdateOptions{
				Mode: PanelUpdatePreserveChannel,
				ResolveLatest: func(_ context.Context, ch version.PanelChannel) (string, error) {
					switch ch {
					case version.ChannelStable:
						stableLookups.Add(1)
						return publishedStable, nil
					case version.ChannelDev:
						devLookups.Add(1)
						return "", fmt.Errorf("dev lookup should not be required")
					default:
						return "", fmt.Errorf("unexpected channel %q", ch)
					}
				},
			})
			if err != nil {
				t.Fatalf("UpdatePanelsWithOptions: %v", err)
			}
			if len(results) != len(ids) {
				t.Fatalf("len(results) = %d, want %d", len(results), len(ids))
			}

			c, hd, dv, up := devRec.snapshot()
			if !results[0].OK || !c || !hd || !dv || up != protoMode {
				t.Fatalf("dev node: res=%+v rec=(%v,%v,%v,%v) want OK + explicit dev=true proto=%v", results[0], c, hd, dv, up, protoMode)
			}
			c, hd, dv, up = stableRec.snapshot()
			if !results[1].OK || !c || !hd || dv || up != protoMode {
				t.Fatalf("stable node: res=%+v rec=(%v,%v,%v,%v) want OK + explicit dev=false proto=%v", results[1], c, hd, dv, up, protoMode)
			}
			if c, _, _, _ := aheadRec.snapshot(); results[2].OK || c || !strings.Contains(results[2].Error, "implicit downgrade") {
				t.Fatalf("ahead stable node: res=%+v called=%v want refused downgrade", results[2], c)
			}
			if c, _, _, _ := old340Rec.snapshot(); results[3].OK || c || !strings.Contains(results[3].Error, version.MinExplicitUpdateChannelVersion) {
				t.Fatalf("ambiguous 3.4.0 node: res=%+v called=%v want refused", results[3], c)
			}
			if c, _, _, _ := old331Rec.snapshot(); results[4].OK || c || !strings.Contains(results[4].Error, version.MinExplicitUpdateChannelVersion) {
				t.Fatalf("old 3.3.1 node: res=%+v called=%v want refused", results[4], c)
			}
			if c, _, _, _ := unknownRec.snapshot(); results[5].OK || c {
				t.Fatalf("unknown version node: res=%+v called=%v want refused", results[5], c)
			}
			if c, _, _, _ := emptyRec.snapshot(); results[6].OK || c {
				t.Fatalf("empty live version node: res=%+v called=%v want refused", results[6], c)
			}
			if c, _, _, _ := probeFailRec.snapshot(); results[7].OK || c {
				t.Fatalf("probe-failing node: res=%+v called=%v want refused", results[7], c)
			}
			if c, _, _, _ := disabledRec.snapshot(); results[8].OK || c || results[8].Error != "node is disabled" {
				t.Fatalf("disabled node: res=%+v called=%v", results[8], c)
			}
			if c, _, _, _ := offlineRec.snapshot(); results[9].OK || c || results[9].Error != "node is offline" {
				t.Fatalf("offline node: res=%+v called=%v", results[9], c)
			}
			if stableLookups.Load() != 1 || devLookups.Load() != 0 {
				t.Fatalf("ResolveLatest counts = (stable=%d, dev=%d), want (1, 0)", stableLookups.Load(), devLookups.Load())
			}

			// Fresh stable publication immediately unblocks a previously-ahead stable node (no stale cache).
			publishedStable = "v3.15.0"
			retryRes, err := (&NodeService{}).UpdatePanelsWithOptions([]int{aheadStable.Id}, PanelUpdateOptions{
				Mode: PanelUpdatePreserveChannel,
				ResolveLatest: func(_ context.Context, ch version.PanelChannel) (string, error) {
					return publishedStable, nil
				},
			})
			if err != nil || len(retryRes) != 1 || !retryRes[0].OK {
				t.Fatalf("ahead stable after v3.15.0 published = %+v, %v; want OK", retryRes, err)
			}
		})
	}
}

func TestUpdatePanelsPreserveChannelDevOutageIsolation(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)

	devNode, devRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "dev-node", liveVersion: "dev+11111111", statusCode: http.StatusOK, enable: true, status: "online", dbVersion: "dev+11111111"})
	stableNode, stableRec := startFakeUpdateNode(t, fakeUpdateNodeOpts{name: "stable-node", liveVersion: "3.10.0", statusCode: http.StatusOK, enable: true, status: "online", dbVersion: "3.10.0"})

	// Master GitHub outage: dev node still dispatches dev=true while stable node fails downgrade precheck.
	results, err := (&NodeService{}).UpdatePanelsWithOptions([]int{devNode.Id, stableNode.Id}, PanelUpdateOptions{
		Mode: PanelUpdatePreserveChannel,
		ResolveLatest: func(_ context.Context, _ version.PanelChannel) (string, error) {
			return "", fmt.Errorf("github unreachable")
		},
	})
	if err != nil {
		t.Fatalf("UpdatePanelsWithOptions: %v", err)
	}
	c, hd, dv, _ := devRec.snapshot()
	if !results[0].OK || !c || !hd || !dv {
		t.Fatalf("dev node should succeed during master GitHub outage: res=%+v rec=(%v,%v,%v)", results[0], c, hd, dv)
	}
	if sc, _, _, _ := stableRec.snapshot(); results[1].OK || sc {
		t.Fatalf("stable node should fail when stable metadata unavailable: res=%+v called=%v", results[1], sc)
	}
}

func TestUpdatePanelsVerifiedDispatchFencesEnrollmentAndGUID(t *testing.T) {
	t.Run("mismatched_reported_guid_refused_without_cap_publication", func(t *testing.T) {
		setupConflictDB(t)
		mgr := useTestRuntimeManager(t)
		node, rec := startFakeUpdateNode(t, fakeUpdateNodeOpts{
			name: "guid-mismatch", liveVersion: "dev+11111111", liveGUID: "guid-other", dbGUID: "guid-enrolled",
			statusCode: http.StatusOK, protoMode: true, enable: true, status: "online", dbVersion: "dev+11111111",
		})
		if _, err := mgr.RemoteFor(node); err != nil {
			t.Fatal(err)
		}
		res, err := (&NodeService{}).UpdatePanelsWithOptions([]int{node.Id}, PanelUpdateOptions{Mode: PanelUpdatePreserveChannel})
		if err != nil || len(res) != 1 || res[0].OK || !strings.Contains(res[0].Error, "identity changed") {
			t.Fatalf("result = %+v, err=%v; want identity changed refusal", res, err)
		}
		if called, _, _, _ := rec.snapshot(); called {
			t.Fatal("mismatched GUID must not dispatch updatePanel")
		}
		if mgr.NodeSupportsProtobuf(node) {
			t.Fatal("mismatched peer capabilities were published to prior binding")
		}
	})

	t.Run("empty_guid_legacy_interop_allowed", func(t *testing.T) {
		setupConflictDB(t)
		useTestRuntimeManager(t)
		node, rec := startFakeUpdateNode(t, fakeUpdateNodeOpts{
			name: "empty-guid", liveVersion: "dev+11111111", liveGUID: "", dbGUID: "",
			statusCode: http.StatusOK, enable: true, status: "online", dbVersion: "dev+11111111",
		})
		res, err := (&NodeService{}).UpdatePanelsWithOptions([]int{node.Id}, PanelUpdateOptions{Mode: PanelUpdatePreserveChannel})
		if err != nil || len(res) != 1 || !res[0].OK {
			t.Fatalf("empty GUID interop = %+v, %v; want OK", res, err)
		}
		if called, hasDev, devVal, _ := rec.snapshot(); !called || !hasDev || !devVal {
			t.Fatalf("expected explicit dev=true dispatch, got (%v,%v,%v)", called, hasDev, devVal)
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, node *model.Node)
	}{
		{
			name: "disabled_during_preflight",
			mutate: func(t *testing.T, node *model.Node) {
				if err := database.GetDB().Model(node).Update("enable", false).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "rebound_during_preflight",
			mutate: func(t *testing.T, node *model.Node) {
				if err := database.GetDB().Model(node).Update("api_token", "rotated-token").Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "guid_changed_during_preflight",
			mutate: func(t *testing.T, node *model.Node) {
				if err := database.GetDB().Model(node).Update("guid", "guid-new").Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "db_restored_during_preflight",
			mutate: func(t *testing.T, _ *model.Node) {
				dbtest.InitDB(t, filepath.Join(t.TempDir(), "restored.db"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			mgr := useTestRuntimeManager(t)
			entered := make(chan struct{})
			release := make(chan struct{})
			node, rec := startFakeUpdateNode(t, fakeUpdateNodeOpts{
				name: "fenced-" + tc.name, liveVersion: "3.10.0", liveGUID: "guid-1", dbGUID: "guid-1",
				statusCode: http.StatusOK, protoMode: true, enable: true, status: "online", dbVersion: "3.10.0",
				onStatus: func() {
					close(entered)
					<-release
				},
			})
			if _, err := mgr.RemoteFor(node); err != nil {
				t.Fatal(err)
			}
			var results []NodeUpdateResult
			var callErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				results, callErr = (&NodeService{}).UpdatePanelsWithOptions([]int{node.Id}, PanelUpdateOptions{
					Mode: PanelUpdatePreserveChannel,
					ResolveLatest: func(_ context.Context, _ version.PanelChannel) (string, error) {
						return "v3.14.0", nil
					},
				})
			}()
			<-entered
			tc.mutate(t, node)
			close(release)
			<-done

			if callErr != nil || len(results) != 1 || results[0].OK {
				t.Fatalf("%s: res=%+v err=%v, want refused", tc.name, results, callErr)
			}
			if called, _, _, _ := rec.snapshot(); called {
				t.Fatalf("%s: dispatched updatePanel after local mutation", tc.name)
			}
			if mgr.NodeSupportsProtobuf(node) {
				t.Fatalf("%s: published capabilities after local mutation", tc.name)
			}
		})
	}

	t.Run("db_restored_identical_enrollment_at_remote_acquire_boundary", func(t *testing.T) {
		setupConflictDB(t)
		mgr := useTestRuntimeManager(t)
		node, rec := startFakeUpdateNode(t, fakeUpdateNodeOpts{
			name: "fenced-boundary", liveVersion: "3.10.0", liveGUID: "guid-same", dbGUID: "guid-same",
			statusCode: http.StatusOK, protoMode: true, enable: true, status: "online", dbVersion: "3.10.0",
		})
		var original model.Node
		if err := database.GetDB().First(&original, node.Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.RemoteFor(&original); err != nil {
			t.Fatal(err)
		}

		var restoredRow model.Node
		origHook := beforeVerifiedPanelUpdateRemoteHook
		beforeVerifiedPanelUpdateRemoteHook = func() {
			// Restore a new DB generation containing an identical enrollment row (same ID/GUID/token/CreatedAt).
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "restored-identical.db"))
			restoredRow = original
			if err := database.GetDB().Create(&restoredRow).Error; err != nil {
				t.Errorf("seed identical restored row: %v", err)
			}
		}
		t.Cleanup(func() { beforeVerifiedPanelUpdateRemoteHook = origHook })

		results, err := (&NodeService{}).UpdatePanelsWithOptions([]int{original.Id}, PanelUpdateOptions{
			Mode: PanelUpdatePreserveChannel,
			ResolveLatest: func(_ context.Context, _ version.PanelChannel) (string, error) {
				return "v3.14.0", nil
			},
		})
		if err != nil || len(results) != 1 || results[0].OK || !strings.Contains(results[0].Error, "database state changed") {
			t.Fatalf("boundary restore: res=%+v err=%v; want database state changed refusal", results, err)
		}
		if called, _, _, _ := rec.snapshot(); called {
			t.Fatal("boundary restore must not dispatch updatePanel")
		}
		// Ensure neither the old binding nor any replacement Remote received stale probe caps.
		if mgr.NodeSupportsProtobuf(&restoredRow) {
			t.Fatal("boundary restore published stale capabilities onto replacement Remote")
		}
	})
}

func TestUpdatePanelsReportsDockerNodeRefusalAlongsideHealthySibling(t *testing.T) {
	const dockerRefusal = "Update Failed (this panel runs from a Docker image and cannot update itself: update the image and recreate the container on the host, with 'docker compose pull && docker compose up -d', or 'git pull && docker compose up -d --build' if you build it from the repository)"

	for _, tc := range []struct {
		name      string
		protoMode bool
		dev       bool
	}{
		{name: "json_stable", protoMode: false, dev: false},
		{name: "json_dev", protoMode: false, dev: true},
		{name: "protobuf_stable", protoMode: true, dev: false},
		{name: "protobuf_dev", protoMode: true, dev: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			mgr := useTestRuntimeManager(t)

			makeNode := func(name string, refuse bool) (*model.Node, *atomic.Int32) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					rawBody, _ := io.ReadAll(r.Body)
					if tc.protoMode {
						w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
					}
					if strings.HasSuffix(r.URL.Path, "server/getWebCertFiles") {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"success":true,"obj":{}}`))
						return
					}
					if !strings.HasSuffix(r.URL.Path, "server/updatePanel") {
						t.Errorf("%s: unexpected path %s", name, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
						return
					}
					calls.Add(1)
					if tc.protoMode {
						if !wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
							t.Errorf("%s: Accept = %q, want protobuf", name, r.Header.Get("Accept"))
						}
						if tc.dev {
							if !wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type")) {
								t.Errorf("%s: Content-Type = %q, want protobuf", name, r.Header.Get("Content-Type"))
							}
							var pbReq nodepb.UpdatePanelRequest
							if err := proto.Unmarshal(rawBody, &pbReq); err != nil || pbReq.Dev == nil || !*pbReq.Dev {
								t.Errorf("%s: invalid protobuf dev request: err=%v req=%+v", name, err, &pbReq)
							}
						}
						env := &nodepb.Envelope{
							Success: true,
							Obj:     &nodepb.Envelope_UpdatePanel{UpdatePanel: &nodepb.UpdatePanelResult{RunId: "42"}},
						}
						if refuse {
							env = &nodepb.Envelope{Success: false, Msg: dockerRefusal}
						}
						wire, err := proto.Marshal(env)
						if err != nil {
							t.Errorf("%s: marshal protobuf: %v", name, err)
							return
						}
						w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
						_, _ = w.Write(wire)
						return
					}
					if wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
						t.Errorf("%s: Accept = %q, want json", name, r.Header.Get("Accept"))
					}
					if tc.dev && !strings.Contains(string(rawBody), "dev=true") {
						t.Errorf("%s: body = %q, want dev=true", name, string(rawBody))
					}
					w.Header().Set("Content-Type", "application/json")
					if refuse {
						_, _ = fmt.Fprintf(w, `{"success":false,"msg":%q}`, dockerRefusal)
						return
					}
					_, _ = w.Write([]byte(`{"success":true,"obj":{"runId":"42"}}`))
				}))
				t.Cleanup(srv.Close)

				host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
				portNum, _ := strconv.Atoi(port)
				node := &model.Node{
					Name: name, Scheme: "http", Address: host, Port: portNum, BasePath: "/",
					ApiToken: "tok", Enable: true, Status: "online", AllowPrivateAddress: true, TlsVerifyMode: "verify",
				}
				if err := database.GetDB().Create(node).Error; err != nil {
					t.Fatalf("create node %s: %v", name, err)
				}
				if tc.protoMode {
					remote, err := mgr.RemoteFor(node)
					if err != nil {
						t.Fatalf("RemoteFor(%s): %v", name, err)
					}
					if _, err := remote.GetWebCertFiles(t.Context()); err != nil {
						t.Fatalf("prime protobuf caps for %s: %v", name, err)
					}
				}
				return node, &calls
			}

			dockerNode, dockerCalls := makeNode("docker-node", true)
			linuxNode, linuxCalls := makeNode("linux-node", false)

			opts := PanelUpdateOptions{Mode: PanelUpdateLegacy}
			if tc.dev {
				opts = PanelUpdateOptions{Mode: PanelUpdateExplicitChannel, Dev: true}
			}
			results, err := (&NodeService{}).UpdatePanelsWithOptions([]int{dockerNode.Id, linuxNode.Id}, opts)
			if err != nil {
				t.Fatalf("UpdatePanels: %v", err)
			}
			if len(results) != 2 {
				t.Fatalf("len(results) = %d, want 2", len(results))
			}
			if results[0].Id != dockerNode.Id || results[0].OK {
				t.Fatalf("docker node result = %+v, want OK=false", results[0])
			}
			if !strings.Contains(results[0].Error, "Docker image") || !strings.Contains(results[0].Error, "docker compose pull") || !strings.Contains(results[0].Error, "--build") {
				t.Fatalf("docker node error = %q, want actionable Docker guidance", results[0].Error)
			}
			if results[1].Id != linuxNode.Id || !results[1].OK || results[1].Error != "" {
				t.Fatalf("healthy sibling result = %+v, want OK=true", results[1])
			}
			if dockerCalls.Load() != 1 || linuxCalls.Load() != 1 {
				t.Fatalf("updatePanel calls = (%d, %d), want (1, 1)", dockerCalls.Load(), linuxCalls.Load())
			}
		})
	}
}
