package job

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodeHeartbeatDispatchKeepsHealthyPresenceFresh(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "heartbeat-dispatch.db"))
	db := database.GetDB()
	process := xray.NewTestProcess(nil, "")
	t.Cleanup(service.SetXrayProcessForTest(process))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{}))
	t.Cleanup(func() { runtime.SetManager(nil) })

	presenceBlocked, presenceCanceled := make(chan struct{}, 1), make(chan struct{}, 1)
	descendantBlocked, descendantCanceled := make(chan struct{}, 1), make(chan struct{}, 1)
	var healthyBeats, healthyPolls, slowPolls atomic.Int64
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.SplitN(r.URL.Path, "/", 3)[1]
		if strings.HasSuffix(r.URL.Path, "/server/descendants") {
			if name == "slow-descendants" {
				descendantBlocked <- struct{}{}
				<-r.Context().Done()
				descendantCanceled <- struct{}{}
			}
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		}
		w.Header().Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
		body := map[string]any{"success": true, "obj": map[string]any{"panelGuid": name, "uptime": 100}}
		if r.Header.Get(xray.NodeOnlineHeader) == xray.NodeOnlineVersion {
			var age int64
			switch name {
			case "slow-presence":
				if slowPolls.Add(1) == 1 {
					presenceBlocked <- struct{}{}
					<-r.Context().Done()
					presenceCanceled <- struct{}{}
				}
			case "healthy":
				age = 12000 - 1000*healthyPolls.Add(1)
			}
			body["nodeOnline"] = xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
				name: {AgeMs: age, Emails: []string{name}, Active: []string{"test"}},
			}}
		} else if name == "healthy" {
			healthyBeats.Add(1)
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
	nodes := make(map[string]int)
	for i, name := range []string{"slow-presence", "slow-descendants", "healthy", "last-wave"} {
		n := model.Node{
			Name: name, Enable: true, Status: "online", Guid: name, Scheme: u.Scheme,
			Address: u.Hostname(), Port: port, BasePath: "/" + name + "/", ApiToken: "fixture", AllowPrivateAddress: true,
		}
		if err := db.Create(&n).Error; err != nil {
			t.Fatal(err)
		}
		nodes[name] = n.Id
		ib := model.Inbound{UserId: 1, NodeID: &n.Id, Tag: fmt.Sprintf("n%d-test", n.Id), Port: 42001 + i, Enable: true}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.ClientService{}).SyncInbound(db, ib.Id, []model.Client{{Email: name, Enable: true}}); err != nil {
			t.Fatal(err)
		}
	}
	j := NewNodeHeartbeatJob()
	j.limit = 2
	t.Cleanup(j.Close)
	j.Run()
	awaitHeartbeatSignal(t, presenceBlocked, "slow presence did not start")
	awaitHeartbeatSignal(t, descendantBlocked, "slow descendant refresh did not start")
	last := awaitHeartbeatPresence(t, j, process, nodes["last-wave"], 0)
	if last.Status != "fresh" || last.Synced != 1 {
		t.Fatalf("last wave presence: %+v", last)
	}
	first := awaitHeartbeatPresence(t, j, process, nodes["healthy"], 0)
	latest := first
	for range 3 {
		j.Run()
		latest = awaitHeartbeatPresence(t, j, process, nodes["healthy"], latest.ObservedAt)
	}
	select {
	case <-descendantCanceled:
		t.Fatal("healthy refreshes waited for slow descendants to finish")
	default:
	}
	horizon := time.UnixMilli(first.ObservedAt).Add(xray.NodeOnlineMaxAge + time.Millisecond)
	if got := process.GetNodeOnlineObservations(horizon)[nodes["healthy"]]; got.Status != "fresh" || got.Synced != 1 ||
		got.ObservedAt != latest.ObservedAt || !slices.Contains(process.GetOnlineClients(), "healthy") {
		t.Fatalf("healthy presence did not survive the first sample's expiry: %+v", got)
	}
	if healthyBeats.Load() != 4 || healthyPolls.Load() != 4 || slowPolls.Load() != 1 {
		t.Fatalf("unexpected probe counts: healthy status=%d presence=%d slow presence=%d", healthyBeats.Load(), healthyPolls.Load(), slowPolls.Load())
	}
	var healthy model.Node
	if err := db.First(&healthy, nodes["healthy"]).Error; err != nil || healthy.Status != "online" || healthy.LastHeartbeat == 0 {
		t.Fatalf("healthy liveness was not stored: status=%q err=%v", healthy.Status, err)
	}
	if err := db.Model(&model.Node{}).Where("id = ?", nodes["slow-presence"]).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	j.Run()
	awaitHeartbeatSignal(t, presenceCanceled, "disabling the peer did not cancel its poll")
	j.Close()
	awaitHeartbeatSignal(t, descendantCanceled, "closing the scheduler did not cancel descendants")
	if got := process.GetNodeOnlineObservations(time.Now())[nodes["slow-presence"]]; got.ObservedAt != 0 {
		t.Fatalf("canceled peer published obsolete presence: %+v", got)
	}
}

func awaitHeartbeatSignal(t *testing.T, signal <-chan struct{}, failure string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal(failure)
	}
}

func awaitHeartbeatPresence(t *testing.T, j *NodeHeartbeatJob, p *xray.Process, id int, newerThan int64) xray.NodeOnlineObservation {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		j.dispatch.Lock()
		probes, descendants := len(j.probes.active), len(j.descendants.active)
		_, busy := j.probes.active[id]
		j.dispatch.Unlock()
		if probes > j.limit || descendants > j.limit {
			t.Fatalf("worker bounds exceeded: probes=%d descendants=%d limit=%d", probes, descendants, j.limit)
		}
		if got := p.GetNodeOnlineObservations(time.Now())[id]; !busy && got.ObservedAt > newerThan {
			return got
		}
		select {
		case <-timer.C:
			t.Fatalf("node %d did not publish presence after %d", id, newerThan)
		case <-tick.C:
		}
	}
}
