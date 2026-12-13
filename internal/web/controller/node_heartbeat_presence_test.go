package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodeHeartbeatPresenceOptInAndScope(t *testing.T) {
	router, api := newAPIAuthTestEngine(t)
	router.GET("/base/panel/api/server/status", api.checkAPIAuth, api.enforceTokenScope, (&ServerController{}).status)
	for _, tc := range []struct {
		scope     string
		optIn     bool
		advertise bool
		want      bool
	}{
		{model.ApiScopeAdmin, false, true, false},
		{model.ApiScopeMonitor, true, false, false},
		{model.ApiScopeNodeAdmin, true, true, true},
		{model.ApiScopeNodeSync, true, true, true},
	} {
		if err := database.GetDB().Create(&model.ApiToken{Name: tc.scope, Token: crypto.HashTokenSHA256(tc.scope), Enabled: true, Scope: tc.scope}).Error; err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/base/panel/api/server/status", nil)
		req.Header.Set("Authorization", "Bearer "+tc.scope)
		if tc.optIn {
			req.Header.Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
		}
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if advertised := out.Header().Get(xray.NodeOnlineHeader) == xray.NodeOnlineVersion; advertised != tc.advertise {
			t.Fatalf("scope %s opt-in=%t advertised presence=%t", tc.scope, tc.optIn, advertised)
		}
		var response struct {
			Success  bool                   `json:"success"`
			Presence *xray.NodeOnlineReport `json:"nodeOnline"`
		}
		if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil || !response.Success || (response.Presence != nil) != tc.want {
			t.Fatalf("scope %s opt-in=%t got status=%d presence=%t err=%v", tc.scope, tc.optIn, out.Code, response.Presence != nil, err)
		}
	}
}

func TestNodeHeartbeatPresenceServingSizeLimit(t *testing.T) {
	router, api := newAPIAuthTestEngine(t)
	controller := &ServerController{}
	router.GET("/base/panel/api/server/status", api.checkAPIAuth, api.enforceTokenScope, controller.status)
	const token = "presence-size-test"
	err := database.GetDB().Create(&model.ApiToken{Name: token, Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: model.ApiScopeNodeSync}).Error
	if err != nil {
		t.Fatal(err)
	}
	guid := controller.serverService.CurrentStatus().PanelGuid
	if guid == "" {
		t.Fatal("status has no panel GUID")
	}
	for _, tc := range []struct {
		name   string
		overBy int
	}{
		{"under limit", -32},
		{"over limit", 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := xray.NewTestProcess(nil, "")
			t.Cleanup(service.SetXrayProcessForTest(p))
			// Keep a margin for the encoded age to grow while the request runs.
			now := time.Now()
			base, err := json.Marshal(xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
				guid: {Emails: []string{"x"}, Active: []string{}, Coverage: true},
			}})
			if err != nil {
				t.Fatal(err)
			}
			p.RecordXrayOnlineSample([]string{strings.Repeat("x", xray.NodeOnlineMaxReportBytes-len(base)+1+tc.overBy)}, nil, now.UnixMilli(), 20_000)
			req := httptest.NewRequest(http.MethodGet, "/base/panel/api/server/status", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
			out := httptest.NewRecorder()
			router.ServeHTTP(out, req)
			var reply struct {
				Success bool            `json:"success"`
				Report  json.RawMessage `json:"nodeOnline"`
			}
			if err := json.Unmarshal(out.Body.Bytes(), &reply); err != nil || !reply.Success || out.Code != http.StatusOK {
				t.Fatalf("status=%d success=%t decode error=%v", out.Code, reply.Success, err)
			}
			if out.Header().Get(xray.NodeOnlineHeader) != xray.NodeOnlineVersion {
				t.Fatal("size limit removed the v1 capability")
			}
			if tc.overBy > 0 {
				if string(reply.Report) != "null" {
					t.Fatalf("oversized report must be null; received %d bytes", len(reply.Report))
				}
			} else if len(reply.Report) < xray.NodeOnlineMaxReportBytes-32 || len(reply.Report) > xray.NodeOnlineMaxReportBytes {
				t.Fatalf("within-limit report not served intact; received %d bytes", len(reply.Report))
			}
		})
	}
}

func TestTrafficSnapshotDoesNotLeakExpiredOrConnectionOnlyPresence(t *testing.T) {
	router := newInboundInfoTestRouter(t)
	guid := (&service.ServerService{}).CurrentStatus().PanelGuid
	if guid == "" {
		t.Fatal("test panel has no GUID")
	}

	fetch := func() runtime.TrafficSnapshot {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/panel/api/inbounds/trafficSnapshot", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("trafficSnapshot status = %d, want 200", rec.Code)
		}
		var reply struct {
			Success bool                    `json:"success"`
			Obj     runtime.TrafficSnapshot `json:"obj"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || !reply.Success {
			t.Fatalf("decode trafficSnapshot: success=%t err=%v", reply.Success, err)
		}
		return reply.Obj
	}

	now := time.Now().UnixMilli()
	t.Run("expired xray sample omits online tree and leaves OnlineEmails nil", func(t *testing.T) {
		p := xray.NewTestProcess(nil, "")
		t.Cleanup(service.SetXrayProcessForTest(p))
		p.RecordXrayOnlineSample([]string{"stale@example"}, []string{"in-1"}, now-25_000, 20_000)

		snap := fetch()
		if len(snap.OnlineTree) != 0 || snap.OnlineEmails != nil || len(snap.ActiveInboundTree) != 0 {
			t.Fatalf("expired sample escaped via snapshot: tree=%v emails=%#v active=%v", snap.OnlineTree, snap.OnlineEmails, snap.ActiveInboundTree)
		}
	})

	t.Run("connection-only without fresh traffic coverage leaves OnlineEmails nil", func(t *testing.T) {
		p := xray.NewTestProcess(nil, "")
		t.Cleanup(service.SetXrayProcessForTest(p))
		p.RecordXrayOnlineObservations(xray.XrayOnlineSample{
			TrafficEmails:      []string{"old@example"},
			TrafficInboundTags: []string{"in-1"},
			TrafficAt:          now - 25_000,
			HasTrafficCoverage: true,
			ConnectionEmails:   []string{"conn@example"},
			ConnectionAt:       now,
			HasConnections:     true,
		}, now, 20_000)

		snap := fetch()
		if len(snap.OnlineTree) != 0 || snap.OnlineEmails != nil || len(snap.ActiveInboundTree) != 0 {
			t.Fatalf("connection-only sample escaped as complete snapshot: tree=%v emails=%#v active=%v", snap.OnlineTree, snap.OnlineEmails, snap.ActiveInboundTree)
		}
	})

	t.Run("fresh xray sample populates OnlineTree under panel guid", func(t *testing.T) {
		p := xray.NewTestProcess(nil, "")
		t.Cleanup(service.SetXrayProcessForTest(p))
		p.RecordXrayOnlineSample([]string{"live@example"}, []string{"in-1"}, now, 20_000)

		snap := fetch()
		if got := snap.OnlineTree[guid]; len(got) != 1 || got[0] != "live@example" || snap.OnlineEmails != nil {
			t.Fatalf("fresh sample snapshot = tree:%v emails:%#v", snap.OnlineTree, snap.OnlineEmails)
		}
	})
}
