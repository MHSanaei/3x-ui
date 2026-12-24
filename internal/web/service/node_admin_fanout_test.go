package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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

			results, err := (&NodeService{}).UpdatePanels([]int{dockerNode.Id, linuxNode.Id}, tc.dev)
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
