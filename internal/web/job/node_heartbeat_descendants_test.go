package job

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/op/go-logging"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func transitiveNodes(t *testing.T) []*model.Node {
	t.Helper()
	tree, err := (&service.NodeService{}).GetNodeTree()
	if err != nil {
		t.Fatalf("GetNodeTree: %v", err)
	}
	var out []*model.Node
	for _, n := range tree {
		if n.Transitive {
			out = append(out, n)
		}
	}
	return out
}

func TestHeartbeatPreservesUnavailableDescendantsUntilParentIsDeleted(t *testing.T) {
	for _, state := range []string{"offline", "disabled", "deleted"} {
		t.Run(state, func(t *testing.T) {
			xuilogger.InitLogger(logging.ERROR)
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
			t.Cleanup(func() { runtime.SetManager(nil) })
			svc := &service.NodeService{}
			t.Cleanup(func() { svc.PruneNodeDescendants(nil) })
			var offline atomic.Bool

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "server/status"):
					if offline.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write([]byte(`{"success":true,"obj":{"panelGuid":"direct-guid","xray":{"state":"running"}}}`))
				case strings.HasSuffix(r.URL.Path, "server/descendants"):
					_, _ = w.Write([]byte(`{"success":true,"obj":[{"guid":"sub-guid","parentGuid":"direct-guid","name":"sub","status":"online","telemetry":{"sampledAt":1,"sampleAgeMillis":0,"cpuPct":25}}]}`))
				default:
					_, _ = w.Write([]byte(`{"success":true}`))
				}
			}))
			t.Cleanup(srv.Close)
			host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
			portNum, _ := strconv.Atoi(port)
			node := &model.Node{
				Name: "direct", Scheme: "http", Address: host, Port: portNum, BasePath: "/", ApiToken: "tok",
				Enable: true, Status: "unknown", AllowPrivateAddress: true, TlsVerifyMode: "verify",
			}
			if err := database.GetDB().Create(node).Error; err != nil {
				t.Fatalf("create node: %v", err)
			}

			hb := NewNodeHeartbeatJob()
			t.Cleanup(hb.Close)
			hb.Run()
			hb.workers.Wait()
			if got := transitiveNodes(t); len(got) != 1 || got[0].Guid != "sub-guid" || got[0].Telemetry == nil {
				t.Fatalf("missing live sub-node after first heartbeat: %v", got)
			}

			switch state {
			case "offline":
				offline.Store(true)
			case "disabled":
				if err := svc.SetEnable(node.Id, false); err != nil {
					t.Fatal(err)
				}
			case "deleted":
				if err := svc.Delete(node.Id); err != nil {
					t.Fatal(err)
				}
			}
			hb.Run()
			hb.workers.Wait()
			got := transitiveNodes(t)
			if state == "deleted" {
				if len(got) != 0 {
					t.Fatalf("deleted parent left sub-nodes: %v", got)
				}
			} else if len(got) != 1 || got[0].Guid != "sub-guid" || got[0].Status != "unknown" || got[0].Telemetry != nil {
				t.Fatalf("%s parent should retain an unavailable sub-node: %+v", state, got)
			}
		})
	}
}
