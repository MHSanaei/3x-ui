package controller

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net"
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

func TestNodeManagementIgnoresUnfinishedTrafficSettings(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/panel/api/server/status":
			_, _ = w.Write([]byte(`{"success":true,"obj":{"xray":{"state":"running"},"panelGuid":"edge"}}`))
		case "/panel/api/inbounds/catalog":
			_, _ = w.Write([]byte(`{"success":true,"obj":[{"id":1,"tag":"remote-in","protocol":"vless","port":443}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	host, port, err := net.SplitHostPort(remote.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	pin := sha256.Sum256(remote.Certificate().Raw)
	for _, test := range []struct{ route, fields, want string }{
		{"test", `"trafficCheckInterval":300,"trafficProbeTag":""`, `"status":"online"`},
		{"certFingerprint", `"trafficCheckInterval":9999`, base64.StdEncoding.EncodeToString(pin[:])},
		{"inbounds", `"trafficFailureThreshold":11,"trafficProbeTag":"missing","trafficCheckInterval":60`, `"tag":"remote-in"`},
	} {
		t.Run(test.route, func(t *testing.T) {
			body := fmt.Sprintf(`{"name":"edge","address":%q,"port":%s,"scheme":"https","allowPrivateAddress":true,"tlsVerifyMode":"skip","apiToken":"token",%s}`, host, port, test.fields)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/panel/api/nodes/"+test.route, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			engine.ServeHTTP(w, req)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), test.want) {
				t.Fatalf("expected %q in %d response: %s", test.want, w.Code, w.Body.String())
			}
		})
	}
}
