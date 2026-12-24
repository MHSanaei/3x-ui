package controller

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestNodeTrafficCheckReachesDetailListAndOverview(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	now := time.Now()
	node := &model.Node{
		Name: "edge", Address: "192.0.2.1", Port: 2053, Enable: true,
		Status: "online", XrayState: "running", LastHeartbeat: now.Unix(),
		TrafficCheckInterval: 60, TrafficFailureThreshold: 4, TrafficProbeTag: "edge-v6",
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"get/" + strconv.Itoa(node.Id), "list", "overview"} {
		t.Run(route, func(t *testing.T) {
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/nodes/"+route, nil))
			for _, want := range []string{
				`"trafficCheckInterval":60`, `"trafficFailureThreshold":4`, `"trafficProbeTag":"edge-v6"`,
				`"trafficCheck":{"tag":"edge-v6","status":"unknown"`,
				`"lastSuccess":0`, `"lastCheck":0`, `"failures":0`,
			} {
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
					t.Fatalf("missing %s in %d response: %s", want, w.Code, w.Body.String())
				}
			}
		})
	}

	if err := database.GetDB().Model(node).Update("traffic_check_interval", 0).Error; err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/nodes/get/"+strconv.Itoa(node.Id), nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"trafficCheck":null`) {
		t.Fatalf("disabled check in %d response: %s", w.Code, w.Body.String())
	}
}
