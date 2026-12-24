package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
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

func (r *gatedNodeRuntime) ResetAllTraffics(ctx context.Context) error { return r.gate.hold(ctx) }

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
	gatedNodes(t, gate, 3)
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
		results, _ = (&NodeService{}).UpdatePanels(ids, false)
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
	called   bool
	hasDev   bool
	devVal   bool
	usedProt bool
}

func startFakeUpdateNode(t *testing.T, name string, liveVersion string, statusCode int, protoMode bool, enable bool, status string, dbVersion string) (*model.Node, *recordedUpdateReq) {
	t.Helper()
	var mu sync.Mutex
	rec := &recordedUpdateReq{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if protoMode {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
		}
		if strings.HasSuffix(r.URL.Path, "server/status") {
			if statusCode != 0 && statusCode != http.StatusOK {
				w.WriteHeader(statusCode)
				return
			}
			if wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
				w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
				wire, _ := proto.Marshal(&nodepb.Envelope{
					Success: true,
					Obj: &nodepb.Envelope_ServerStatus{
						ServerStatus: &nodepb.ServerStatusResponse{
							Status: &nodepb.ServerStatus{PanelVersion: liveVersion},
						},
					},
				})
				_, _ = w.Write(wire)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"success":true,"obj":{"panelVersion":%q}}`, liveVersion)
			return
		}
		if strings.HasSuffix(r.URL.Path, "server/updatePanel") {
			mu.Lock()
			rec.called = true
			if wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type")) {
				rec.usedProt = true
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
			mu.Unlock()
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
		Name: name, Scheme: "http", Address: host, Port: portNum, BasePath: "/",
		ApiToken: "tok", Enable: enable, Status: status, PanelVersion: dbVersion,
		AllowPrivateAddress: true, TlsVerifyMode: "verify",
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node %s: %v", name, err)
	}
	if !enable {
		if err := database.GetDB().Model(node).Update("enable", false).Error; err != nil {
			t.Fatalf("disable node %s: %v", name, err)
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
			devNode, devRec := startFakeUpdateNode(t, "dev-node", "dev+11111111", http.StatusOK, protoMode, true, "online", "3.10.0")
			stableNode, stableRec := startFakeUpdateNode(t, "stable-node", "3.10.0", http.StatusOK, protoMode, true, "online", "dev+99999999")
			aheadStable, aheadRec := startFakeUpdateNode(t, "ahead-stable", "3.15.0", http.StatusOK, protoMode, true, "online", "3.15.0")
			oldNode, oldRec := startFakeUpdateNode(t, "old-340", "3.4.0", http.StatusOK, protoMode, true, "online", "3.4.0")
			unknownNode, unknownRec := startFakeUpdateNode(t, "third-party", "custom-fork-1.0", http.StatusOK, protoMode, true, "online", "custom-fork-1.0")
			emptyLive, emptyRec := startFakeUpdateNode(t, "empty-live", "", http.StatusOK, protoMode, true, "online", "3.10.0")
			probeFail, probeFailRec := startFakeUpdateNode(t, "probe-fail", "3.10.0", http.StatusInternalServerError, protoMode, true, "online", "3.10.0")
			disabledNode, disabledRec := startFakeUpdateNode(t, "disabled", "3.10.0", http.StatusOK, protoMode, false, "online", "3.10.0")
			offlineNode, offlineRec := startFakeUpdateNode(t, "offline", "dev+11111111", http.StatusOK, protoMode, true, "offline", "dev+11111111")

			var stableLookups, devLookups atomic.Int32
			ids := []int{
				devNode.Id, stableNode.Id, aheadStable.Id, oldNode.Id,
				unknownNode.Id, emptyLive.Id, probeFail.Id, disabledNode.Id, offlineNode.Id,
			}
			results, err := (&NodeService{}).UpdatePanelsWithOptions(ids, PanelUpdateOptions{
				Mode: PanelUpdatePreserveChannel,
				ResolveLatest: func(ch version.PanelChannel) (string, error) {
					switch ch {
					case version.ChannelStable:
						stableLookups.Add(1)
						return "v3.14.0", nil
					case version.ChannelDev:
						devLookups.Add(1)
						return "dev+22222222", nil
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

			if !results[0].OK || !devRec.called || !devRec.hasDev || !devRec.devVal || devRec.usedProt != protoMode {
				t.Fatalf("dev node: res=%+v rec=%+v want OK + explicit dev=true proto=%v", results[0], devRec, protoMode)
			}
			if !results[1].OK || !stableRec.called || !stableRec.hasDev || stableRec.devVal || stableRec.usedProt != protoMode {
				t.Fatalf("stable node: res=%+v rec=%+v want OK + explicit dev=false proto=%v", results[1], stableRec, protoMode)
			}
			if results[2].OK || aheadRec.called || !strings.Contains(results[2].Error, "implicit downgrade") {
				t.Fatalf("ahead stable node: res=%+v called=%v want refused downgrade", results[2], aheadRec.called)
			}
			if results[3].OK || oldRec.called || !strings.Contains(results[3].Error, version.MinExplicitUpdateChannelVersion) {
				t.Fatalf("old 3.4.0 node: res=%+v called=%v want refused unsupported version", results[3], oldRec.called)
			}
			if results[4].OK || unknownRec.called {
				t.Fatalf("unknown version node: res=%+v called=%v want refused", results[4], unknownRec.called)
			}
			if results[5].OK || emptyRec.called {
				t.Fatalf("empty live version node: res=%+v called=%v want refused", results[5], emptyRec.called)
			}
			if results[6].OK || probeFailRec.called {
				t.Fatalf("probe-failing node: res=%+v called=%v want refused", results[6], probeFailRec.called)
			}
			if results[7].OK || disabledRec.called || results[7].Error != "node is disabled" {
				t.Fatalf("disabled node: res=%+v called=%v", results[7], disabledRec.called)
			}
			if results[8].OK || offlineRec.called || results[8].Error != "node is offline" {
				t.Fatalf("offline node: res=%+v called=%v", results[8], offlineRec.called)
			}
			if stableLookups.Load() != 1 || devLookups.Load() != 1 {
				t.Fatalf("ResolveLatest counts = (stable=%d, dev=%d), want (1, 1)", stableLookups.Load(), devLookups.Load())
			}
		})
	}
}

func TestUpdatePanelsPreserveChannelIsolatesUnavailableChannelMetadata(t *testing.T) {
	for _, failChannel := range []version.PanelChannel{version.ChannelDev, version.ChannelStable} {
		t.Run("fail_"+string(failChannel), func(t *testing.T) {
			setupConflictDB(t)
			useTestRuntimeManager(t)

			devNode, devRec := startFakeUpdateNode(t, "dev-node", "dev+11111111", http.StatusOK, false, true, "online", "dev+11111111")
			stableNode, stableRec := startFakeUpdateNode(t, "stable-node", "3.10.0", http.StatusOK, false, true, "online", "3.10.0")

			results, err := (&NodeService{}).UpdatePanelsWithOptions([]int{devNode.Id, stableNode.Id}, PanelUpdateOptions{
				Mode: PanelUpdatePreserveChannel,
				ResolveLatest: func(ch version.PanelChannel) (string, error) {
					if ch == failChannel {
						return "", fmt.Errorf("release unavailable")
					}
					if ch == version.ChannelDev {
						return "dev+22222222", nil
					}
					return "v3.14.0", nil
				},
			})
			if err != nil {
				t.Fatalf("UpdatePanelsWithOptions: %v", err)
			}
			if failChannel == version.ChannelDev {
				if results[0].OK || devRec.called {
					t.Fatalf("dev node should fail when dev metadata unavailable: res=%+v called=%v", results[0], devRec.called)
				}
				if !results[1].OK || !stableRec.called || !stableRec.hasDev || stableRec.devVal {
					t.Fatalf("stable node should still update with dev=false: res=%+v rec=%+v", results[1], stableRec)
				}
			} else {
				if !results[0].OK || !devRec.called || !devRec.hasDev || !devRec.devVal {
					t.Fatalf("dev node should still update with dev=true: res=%+v rec=%+v", results[0], devRec)
				}
				if results[1].OK || stableRec.called {
					t.Fatalf("stable node should fail when stable metadata unavailable: res=%+v called=%v", results[1], stableRec.called)
				}
			}
		})
	}
}
