package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestProbeParsesNetIO(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"obj":{"cpu":5,"mem":{"current":1,"total":2},"netIO":{"up":1000,"down":2000},"panelGuid":"g","uptime":42}}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	port, _ := strconv.Atoi(u.Port())
	n := &model.Node{Scheme: "http", Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "t", AllowPrivateAddress: true}

	patch, err := (&NodeService{}).probe(context.Background(), n, "", false)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if patch.NetUp != 1000 || patch.NetDown != 2000 {
		t.Fatalf("net throughput not parsed from status: up=%d down=%d", patch.NetUp, patch.NetDown)
	}
}

func TestUpdateHeartbeatStoresNetMetrics(t *testing.T) {
	_ = setupSettingMtlsDB(t)
	s := &NodeService{}

	n := &model.Node{Name: "netn", Address: "1.2.3.4", Port: 2053, Scheme: "https", ApiToken: "t"}
	if err := database.GetDB().Create(n).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	patch := HeartbeatPatch{Status: "online", ProbedAt: time.Now().Unix(), NetUp: 111, NetDown: 222}
	if err := s.UpdateHeartbeat(n.Id, patch); err != nil {
		t.Fatalf("UpdateHeartbeat: %v", err)
	}

	var got model.Node
	if err := database.GetDB().First(&got, n.Id).Error; err != nil {
		t.Fatalf("reload node: %v", err)
	}
	if got.NetUp != 111 || got.NetDown != 222 {
		t.Fatalf("net columns not persisted: up=%d down=%d", got.NetUp, got.NetDown)
	}
	if len(s.AggregateNodeMetric(n.Id, "netUp", 2, 60)) == 0 {
		t.Fatal("expected netUp history points after an online heartbeat")
	}
}

func availabilityNodeFixture(t *testing.T, body string) (*NodeService, *model.Node, func(string)) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "node.db"))
	var response atomic.Value
	response.Store(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response.Load().(string)))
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
	n := &model.Node{Name: "sample", Scheme: "http", Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "t", Enable: true, AllowPrivateAddress: true, TlsVerifyMode: "skip"}
	if err := database.GetDB().Create(n).Error; err != nil {
		t.Fatal(err)
	}
	old := nodeMetrics
	nodeMetrics = newMetricHistory()
	t.Cleanup(func() { nodeMetrics = old })
	return &NodeService{}, n, func(s string) { response.Store(s) }
}

func unavailableMetricsOf(t *testing.T, value any) []string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Unavailable []string `json:"unavailableMetrics"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out.Unavailable
}

const (
	unavailableStatusBody = `{"success":true,"obj":{"cpu":0,"uptime":0,"unavailableMetrics":["cpu","uptime"],"mem":{"current":1,"total":2},"netIO":{"up":0,"down":0},"xray":{"state":"running"}}}`
	zeroStatusBody        = `{"success":true,"obj":{"cpu":0,"uptime":0,"mem":{"current":1,"total":2},"netIO":{"up":0,"down":0},"xray":{"state":"running"}}}`
)

func TestProbeKeepsMetricAvailability(t *testing.T) {
	svc, n, _ := availabilityNodeFixture(t, unavailableStatusBody)
	patch, err := svc.Probe(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	if got := unavailableMetricsOf(t, patch.ToUI(true)); !reflect.DeepEqual(got, []string{"cpu", "uptime"}) {
		t.Fatalf("probe availability=%v, want cpu+uptime unavailable", got)
	}
}

func TestNodeHeartbeatSkipsUnavailableNetworkHistory(t *testing.T) {
	body := `{"success":true,"obj":{"unavailableMetrics":["netUp","netDown"],"netIO":{"up":0,"down":0}}}`
	svc, n, setBody := availabilityNodeFixture(t, body)
	for _, available := range []bool{false, true} {
		if available {
			setBody(`{"success":true,"obj":{"netIO":{"up":0,"down":0}}}`)
		}
		patch, err := svc.Probe(context.Background(), n)
		if err != nil {
			t.Fatal(err)
		}
		patch.Status = "online"
		if err := svc.UpdateHeartbeat(n.Id, patch); err != nil {
			t.Fatal(err)
		}
		for _, metric := range []string{"netUp", "netDown"} {
			points := nodeMetrics.aggregate(nodeMetricKey(n.Id, metric), 2, 60)
			if !available && len(points) != 0 {
				t.Fatalf("unavailable %s history=%v", metric, points)
			}
			if available && (len(points) != 1 || points[0]["v"] != float64(0)) {
				t.Fatalf("valid zero %s history=%v", metric, points)
			}
		}
	}
}

func TestUpdateHeartbeatKeepsUnavailableCPUOutOfHistory(t *testing.T) {
	svc, n, setBody := availabilityNodeFixture(t, unavailableStatusBody)
	patch, err := svc.Probe(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	patch.Status = "online"
	if err := svc.UpdateHeartbeat(n.Id, patch); err != nil {
		t.Fatal(err)
	}
	if points := nodeMetrics.aggregate(nodeMetricKey(n.Id, "cpu"), 2, 60); len(points) != 0 {
		t.Fatalf("unavailable CPU became history: %v", points)
	}
	var stored model.Node
	if err := database.GetDB().First(&stored, n.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got := unavailableMetricsOf(t, toNodeView(&stored)); !reflect.DeepEqual(got, []string{"cpu", "uptime"}) {
		t.Fatalf("stored availability=%v", got)
	}
	if points := nodeMetrics.aggregate(nodeMetricKey(n.Id, "mem"), 2, 60); len(points) != 1 || points[0]["v"] != float64(50) {
		t.Fatalf("memory history changed: %v", points)
	}
	setBody(zeroStatusBody)
	patch, err = svc.Probe(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	patch.Status = "online"
	if err := svc.UpdateHeartbeat(n.Id, patch); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&stored, n.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got := unavailableMetricsOf(t, toNodeView(&stored)); len(got) != 0 {
		t.Fatalf("valid zero did not recover: %v", got)
	}
	if points := nodeMetrics.aggregate(nodeMetricKey(n.Id, "cpu"), 2, 60); len(points) != 1 || points[0]["v"] != float64(0) {
		t.Fatalf("valid zero lost: %v", points)
	}
}

func TestNodeAvailabilityColumnKeepsLegacyRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	dbtest.InitDB(t, path)
	n := &model.Node{Name: "legacy", CpuPct: 0, UptimeSecs: 0}
	if err := database.GetDB().Create(n).Error; err != nil {
		t.Fatal(err)
	}
	// Recreate the pre-change schema, then let the normal startup migration run.
	if err := database.GetDB().Migrator().DropColumn(&model.Node{}, "UnavailableMetrics"); err != nil {
		t.Fatal(err)
	}
	if err := database.CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	var stored model.Node
	if err := database.GetDB().First(&stored, n.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Name != "legacy" || stored.CpuPct != 0 || stored.UptimeSecs != 0 || len(stored.UnavailableMetrics) != 0 {
		t.Fatalf("legacy row changed: id=%d availability=%v", stored.Id, stored.UnavailableMetrics)
	}
}

func TestProbeDistinguishesMissingNetworkMetricsFromZero(t *testing.T) {
	svc, n, setBody := availabilityNodeFixture(t, `{"success":true,"obj":{"panelGuid":"legacy"}}`)
	patch, err := svc.Probe(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(patch.UnavailableMetrics, []string{"netUp", "netDown"}) {
		t.Fatalf("legacy metric availability = %v, want missing throughput directions", patch.UnavailableMetrics)
	}
	setBody(`{"success":true,"obj":{"panelGuid":"legacy","netIO":{"up":0}}}`)
	patch, err = svc.Probe(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	if patch.NetUp != 0 || !slices.Equal(patch.UnavailableMetrics, []string{"netDown"}) {
		t.Fatalf("zero upload or missing download was lost: %+v", patch)
	}
	setBody(`{"success":true,"obj":{"panelGuid":"legacy","netIO":{"up":-1,"down":250}}}`)
	patch, err = svc.Probe(context.Background(), n)
	if err != nil || patch.NetDown != 250 || !slices.Equal(patch.UnavailableMetrics, []string{"netUp"}) {
		t.Fatalf("one invalid rate should not hide the valid direction: %+v, %v", patch, err)
	}
	// What an older node reported once its counters had gone back: no database column holds it, nor a page.
	setBody(`{"success":true,"obj":{"panelGuid":"legacy","netIO":{"up":18446744073709551000,"down":250}}}`)
	if patch, err = svc.Probe(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	patch.Status = "online"
	if err := svc.UpdateHeartbeat(n.Id, patch); err != nil {
		t.Fatalf("the heartbeat was lost with one speed: %v", err)
	}
	if stored := reloadNode(t, n.Id); stored.NetUp != 0 || stored.NetDown != 250 || !slices.Equal(stored.UnavailableMetrics, []string{"netUp"}) {
		t.Fatalf("stored up=%d down=%d unavailable=%v, want only the valid direction", stored.NetUp, stored.NetDown, stored.UnavailableMetrics)
	}
}

// A node that could not read its memory did not have it empty.
func TestMemoryHistoryKeepsOnlyReadings(t *testing.T) {
	svc, n, setBody := availabilityNodeFixture(t, `{"success":true,"obj":{"cpu":5,"mem":{"current":0,"total":0},"unavailableMetrics":["mem"]}}`)
	points := func() int {
		t.Helper()
		patch, err := svc.Probe(context.Background(), n)
		if err != nil {
			t.Fatal(err)
		}
		patch.Status = "online"
		if err := svc.UpdateHeartbeat(n.Id, patch); err != nil {
			t.Fatal(err)
		}
		return len(svc.AggregateNodeMetric(n.Id, "mem", 2, 60))
	}
	if got := points(); got != 0 {
		t.Fatalf("%d memory points without a reading", got)
	}
	setBody(`{"success":true,"obj":{"cpu":5,"mem":{"current":1,"total":2}}}`)
	if got := points(); got != 1 {
		t.Fatalf("%d memory points after a reading, want 1", got)
	}
}

func TestProbeCapabilitiesFollowAcceptedHeartbeat(t *testing.T) {
	_ = setupSettingMtlsDB(t)
	var mode atomic.Int32
	var usedProtobuf atomic.Bool
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		usedProtobuf.Store(wirecodec.AcceptsProtobuf(r.Header.Get("Accept")))
		switch mode.Load() {
		case 1:
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
		case 2:
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"obj":{"panelGuid":"stable-peer","uptime":42}}`))
	}))
	defer peer.Close()
	node := reconcileTestNode(t, peer, "caps-peer", "all", nil)
	node.Guid = "stable-peer"
	if err := database.GetDB().Save(node).Error; err != nil {
		t.Fatal(err)
	}
	original := runtime.GetManager()
	manager := runtime.NewManager(runtime.LocalDeps{})
	runtime.SetManager(manager)
	t.Cleanup(func() { runtime.SetManager(original) })
	if _, err := manager.RemoteFor(node); err != nil {
		t.Fatal(err)
	}

	svc := &NodeService{}
	now := time.Now().Unix()
	probe := func(at int64, wantErr bool) HeartbeatPatch {
		t.Helper()
		patch, err := svc.probe(t.Context(), node, "", false)
		if (err != nil) != wantErr {
			t.Fatalf("probe = %v, want error=%t", err, wantErr)
		}
		patch.ProbedAt = at
		if err == nil {
			patch.Status = "online"
		} else {
			patch.Status = "offline"
		}
		return patch
	}
	commit := func(sample *model.Node, patch HeartbeatPatch, want bool) {
		t.Helper()
		ok, err := svc.UpdateHeartbeatForEnrollment(t.Context(), sample, patch)
		if err != nil || ok != want {
			t.Fatalf("heartbeat accepted=%t err=%v, want %t", ok, err, want)
		}
	}
	check := func(want bool) {
		t.Helper()
		if got := manager.NodeSupportsProtobuf(node); got != want {
			t.Fatalf("negotiated protobuf=%t, want %t", got, want)
		}
	}

	mode.Store(1)
	positive := probe(now, false)
	check(false)
	wrongBinding := *node
	wrongBinding.Port++
	commit(&wrongBinding, positive, false)
	wrongBinding = *node
	wrongBinding.ApiToken = "old-token"
	commit(&wrongBinding, positive, false)
	wrongBinding = *node
	wrongBinding.CreatedAt++
	commit(&wrongBinding, positive, false)
	check(false)
	commit(node, positive, true)
	check(true)

	mode.Store(2)
	rejected := probe(now-1, true)
	check(true)
	commit(node, rejected, false)
	check(true)

	mode.Store(0)
	lost := probe(now+1, false) // old binary with no capability header
	check(true)
	commit(node, lost, true)
	check(false)
	_ = probe(now+1, false)
	if usedProtobuf.Load() {
		t.Fatal("probe used Protobuf after the accepted capability loss")
	}
	commit(node, positive, false)
	check(false)

	mode.Store(1)
	commit(node, probe(now+2, false), true)
	check(true)
	restart := probe(now+3, false)
	restart.UptimeSecs = 1
	commit(node, restart, true)
	check(false)
	recovered := probe(now+4, false)
	recovered.UptimeSecs = 2
	commit(node, recovered, true)
	check(true)

	// Interleave a control-plane change after the telemetry CAS but before
	// capability publication. Both mutations invalidate the old cached Remote.
	db := database.GetDB()
	const callback = "test:change_enrollment_after_heartbeat"
	var change func() error
	if err := db.Callback().Update().After("gorm:update").Register(callback, func(tx *gorm.DB) {
		updates, _ := tx.Statement.Dest.(map[string]any)
		if change != nil && tx.RowsAffected == 1 && updates["last_probe_at"] != nil {
			mutate := change
			change = nil
			_ = tx.AddError(mutate())
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(callback) })

	rotated := *node
	rotated.ApiToken = "rotated-token"
	change = func() error { return svc.Update(node.Id, &rotated) }
	commit(node, probe(now+5, false), true)
	check(false)
	commit(node, probe(now+6, false), false)
	node, err := svc.GetById(node.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.RuntimeFor(&node.Id); err != nil {
		t.Fatal(err)
	}
	check(false)

	change = func() error { return svc.SetEnable(node.Id, false) }
	commit(node, probe(now+7, false), true)
	if rt, err := manager.RuntimeFor(&node.Id); rt != nil || err == nil {
		t.Fatalf("runtime acquisition after disable during heartbeat: %T, %v", rt, err)
	}
}

func TestManualProbeDoesNotEnrollDisabledNode(t *testing.T) {
	_ = setupSettingMtlsDB(t)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"success\":true,\"obj\":{\"panelGuid\":\"disabled-peer\",\"netIO\":{\"up\":19,\"down\":23}}}"))
	}))
	defer peer.Close()
	svc := &NodeService{}
	node := reconcileTestNode(t, peer, "disabled", "all", nil)
	original := runtime.GetManager()
	manager := runtime.NewManager(runtime.LocalDeps{})
	runtime.SetManager(manager)
	t.Cleanup(func() { runtime.SetManager(original) })
	if err := svc.SetEnable(node.Id, false); err != nil {
		t.Fatal(err)
	}
	node, err := svc.GetById(node.Id)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := svc.Probe(t.Context(), node)
	if err != nil {
		t.Fatal(err)
	}
	patch.Status = "online"
	if ok, err := svc.UpdateHeartbeatForManualProbe(t.Context(), node, patch); err != nil || !ok {
		t.Fatalf("manual heartbeat accepted=%t err=%v", ok, err)
	}
	stored, err := svc.GetById(node.Id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Enable || stored.Status != "online" || stored.Guid != "disabled-peer" ||
		stored.NetUp != 19 || stored.NetDown != 23 || stored.LastHeartbeat != patch.ProbedAt {
		t.Fatalf("manual heartbeat was not stored on the disabled node: enabled=%t status=%q guid=%q up=%d down=%d heartbeat=%d",
			stored.Enable, stored.Status, stored.Guid, stored.NetUp, stored.NetDown, stored.LastHeartbeat)
	}
	if rt, err := manager.RuntimeFor(&node.Id); rt != nil || err == nil {
		t.Fatalf("runtime acquisition after disabled node probe: %T, %v", rt, err)
	}
}
