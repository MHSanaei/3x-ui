package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// A name that now leads back to this panel says nothing about the node's own server, which returns later
// with its counters and is still owed the deletion.
func TestARefusedServerTeachesTheNodeNothing(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(wirecodec.InstanceHeader, global.PanelInstance)
		_, _ = fmt.Fprint(w, `{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3","panelGuid":"this-panel","uptime":7}}`)
	}))
	t.Cleanup(srv.Close)
	node := reconcileTestNode(t, srv, "node", "all", nil)
	if err := db.Model(node).Updates(map[string]any{"guid": "its-own", "config_dirty": false}).Error; err != nil {
		t.Fatal(err)
	}
	node.Guid = "its-own"
	for _, row := range []any{
		&model.NodeClientTraffic{NodeId: node.Id, Email: "a@x", Up: 500},
		&model.NodePendingInboundDelete{NodeId: node.Id, RemoteId: 4, Tag: "gone"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	svc := &NodeService{}
	patch, err := svc.Probe(t.Context(), node)
	if err == nil {
		t.Fatal("the panel was accepted as its own node")
	}
	patch.Status = "offline"
	if _, err := svc.UpdateHeartbeatForEnrollment(t.Context(), node, patch); err != nil {
		t.Fatal(err)
	}
	after := reloadNode(t, node.Id)
	if after.Guid != "its-own" || after.Status != "offline" || !strings.Contains(after.LastError, "this panel itself") {
		t.Fatalf("stored guid=%q status=%s error=%q", after.Guid, after.Status, after.LastError)
	}
	var counters, owed int64
	if err := db.Model(&model.NodeClientTraffic{}).Count(&counters).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.NodePendingInboundDelete{}).Count(&owed).Error; err != nil {
		t.Fatal(err)
	}
	if counters != 1 || owed != 1 {
		t.Fatalf("%d counters and %d owed deletions are left, want one of each", counters, owed)
	}
}

// Two entries for one server could be saved before, and both worked: the update must not take one offline.
// An entry whose address now leads to another entry's server is still refused.
func TestHeartbeatOfASecondEntryForOneServer(t *testing.T) {
	setupConflictDB(t)
	var process string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(wirecodec.InstanceHeader, process)
		_, _ = fmt.Fprint(w, `{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3","panelGuid":"shared","uptime":7}}`)
	}))
	t.Cleanup(srv.Close)
	first := reconcileTestNode(t, srv, "first", "all", nil)
	nodeInstances.record(first.Id, "shared-process", time.Now())
	t.Cleanup(func() { nodeInstances.forget(first.Id) })
	for _, tc := range []struct {
		name, process, stored, refusal string
	}{
		{"saved for this server", "shared-process", "shared", ""},
		{"saved for another server", "shared-process", "its-own", "already connected as node"},
		{"never reached before", "shared-process", "", "already connected as node"},
		{"saved for the panel itself", global.PanelInstance, "shared", "this panel itself"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			process = tc.process
			second := reconcileTestNode(t, srv, tc.name, "all", nil)
			second.Guid = tc.stored
			if err := database.GetDB().Model(second).Update("guid", tc.stored).Error; err != nil {
				t.Fatal(err)
			}
			patch, err := (&NodeService{}).Probe(t.Context(), second)
			if (err != nil) != (tc.refusal != "") || !strings.Contains(patch.LastError, tc.refusal) {
				t.Fatalf("heartbeat = %v, want refusal %q", err, tc.refusal)
			}
			if learned := patch.Guid != "" || patch.Telemetry != nil; learned != (err == nil) {
				t.Fatalf("the refused answer left guid %q and telemetry %v", patch.Guid, patch.Telemetry)
			}
		})
	}
}

func TestHeartbeatsGoOnAfterTheClockIsSetBack(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	now := time.Now().Unix()
	for _, tc := range []struct {
		name   string
		stored int64
		want   string
	}{
		{"the stored stamp lies hours ahead", now + 7200, "online"},
		{"a newer probe was stored meanwhile", now + 5, "offline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &model.Node{Name: tc.name, Address: "192.0.2.1", Port: 2053, ApiToken: "t", Enable: true, Status: "offline", LastProbeAt: tc.stored}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), node, HeartbeatPatch{Status: "online", ProbedAt: now}); err != nil {
				t.Fatal(err)
			}
			if got := reloadNode(t, node.Id).Status; got != tc.want {
				t.Fatalf("status = %s, want %s", got, tc.want)
			}
		})
	}
}

// The probe error is stored, shown and sent to chats; the base path in its URL hides the node's panel.
func TestProbeErrorKeepsTheBasePathOut(t *testing.T) {
	setupConflictDB(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	node := &model.Node{Id: 1, Scheme: "http", Address: u.Hostname(), Port: port, BasePath: "/hidden-path/", ApiToken: "t", AllowPrivateAddress: true}
	patch, err := (&NodeService{}).Probe(context.Background(), node)
	if err == nil || strings.Contains(patch.LastError, "hidden-path") || !strings.Contains(patch.LastError, "connection refused") {
		t.Fatalf("probe error = %q, want the reason without the base path", patch.LastError)
	}
}

// What a node says is stored on its row, listed with every node and sent to chats: Telegram refuses a
// message over 4096 characters whole, and with it the alert.
func TestProbeCutsWhatTheNodeSays(t *testing.T) {
	setupConflictDB(t)
	long := strings.Repeat("é", 200_000)
	for _, tc := range []struct{ name, reply string }{
		{"refusal", fmt.Sprintf(`{"success":false,"msg":%q}`, long)},
		{"core error", fmt.Sprintf(`{"success":true,"obj":{"panelGuid":"g","xray":{"state":"error","errorMsg":%q}}}`, long)},
	} {
		for _, format := range []string{wirecodec.MediaTypeProtobuf, "application/json"} {
			t.Run(tc.name+" as "+format, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					body := []byte(tc.reply)
					if format == wirecodec.MediaTypeProtobuf {
						envelope := &nodepb.Envelope{Msg: long}
						if tc.name == "core error" {
							envelope = &nodepb.Envelope{Success: true, Obj: &nodepb.Envelope_ServerStatus{ServerStatus: &nodepb.ServerStatusResponse{
								Status: &nodepb.ServerStatus{PanelGuid: "g", XrayState: "error", XrayErrorMsg: long},
							}}}
						}
						var err error
						if body, err = proto.Marshal(envelope); err != nil {
							t.Error(err)
						}
					}
					w.Header().Set("Content-Type", format)
					_, _ = w.Write(body)
				}))
				t.Cleanup(srv.Close)
				patch, _ := (&NodeService{}).Probe(t.Context(), reconcileTestNode(t, srv, tc.name+format, "all", nil))
				said := patch.LastError + patch.XrayError
				if !strings.Contains(said, "éé") || !strings.HasSuffix(said, "(truncated)") || len(said) > 1100 {
					t.Fatalf("kept %d bytes ending in %q, want the start of it, marked as cut", len(said), said[max(0, len(said)-20):])
				}
			})
		}
	}
}

// A node that has this panel among its own nodes hands the panel's inbounds back to it.
func TestScopeDropsThisPanelsOwnInbounds(t *testing.T) {
	setupConflictDB(t)
	own, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		t.Fatal(err)
	}
	nodeDescendantsMu.Lock()
	nodeDescendantsCache[1] = []model.NodeSummary{{Guid: own, Instance: global.PanelInstance}}
	nodeDescendantsMu.Unlock()
	t.Cleanup(func() { (&NodeService{}).PruneNodeDescendants(nil) })
	for _, tc := range []struct {
		name, guid, mode string
		want             []string
	}{
		{"node with its own identity", "node-guid", "all", []string{"its", "below"}},
		{"in selected mode", "node-guid", "selected", []string{"its"}},
		{"a clone of this panel", own, "all", []string{"its", "ours", "below"}},
		{"identity not known yet", "", "all", []string{"its", "ours", "below"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{
				{Tag: "its", OriginNodeGuid: tc.guid}, {Tag: "ours", OriginNodeGuid: own}, {Tag: "below", OriginNodeGuid: "third"},
			}}
			node := &model.Node{Id: 1, Guid: tc.guid, InboundSyncMode: tc.mode, InboundTags: []string{"its", "ours"}}
			if err := ScopeNodeSnapshot(t.Context(), node, snap); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, ib := range snap.Inbounds {
				got = append(got, ib.Tag)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("kept %v, want %v", got, tc.want)
			}
		})
	}
}

// The time is shown as when the node was last heard of; one that was down for days looked like a moment ago.
func TestAProbeWithoutAnAnswerIsNoHeartbeat(t *testing.T) {
	setupConflictDB(t)
	node := &model.Node{Name: "n", Address: "192.0.2.1", Port: 2053, ApiToken: "t", Enable: true, Status: "unknown"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	heard := time.Now().Unix() - 600
	for _, probe := range []HeartbeatPatch{
		{Status: "online", ProbedAt: heard},
		{Status: "offline", ProbedAt: heard + 300, LastError: "connection refused"},
		{Status: "offline", ProbedAt: heard + 600, LastError: "connection refused"},
	} {
		if stored, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), node, probe); err != nil || !stored {
			t.Fatalf("the result of %d was not stored: %v", probe.ProbedAt, err)
		}
	}
	if got := reloadNode(t, node.Id); got.LastHeartbeat != heard || got.Status != "offline" {
		t.Fatalf("last heartbeat %d of an %s node, want %d", got.LastHeartbeat, got.Status, heard)
	}
}
