package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"

	"github.com/gin-gonic/gin"
)

func TestNodeControllerUpdatePanelContracts(t *testing.T) {
	newHostTestDB(t)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{}))
	t.Cleanup(func() { runtime.SetManager(nil) })

	var gotHasDev, gotDevVal bool
	var updateCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "server/status") {
			_, _ = w.Write([]byte(`{"success":true,"obj":{"panelVersion":"dev+11111111"}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "server/updatePanel") {
			updateCalls++
			vals, _ := url.ParseQuery(string(raw))
			gotHasDev = vals.Has("dev")
			gotDevVal = vals.Get("dev") == "true"
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	portNum, _ := strconv.Atoi(port)
	node := &model.Node{
		Name: "edge-1", Scheme: "http", Address: host, Port: portNum, BasePath: "/",
		ApiToken: "tok", Enable: true, Status: "online", PanelVersion: "dev+11111111",
		AllowPrivateAddress: true, TlsVerifyMode: "verify",
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
	})
	engine.POST("/panel/api/nodes/updatePanel", (&NodeController{}).updatePanel)

	postUpdate := func(body string) hostEnvelope {
		req := httptest.NewRequest(http.MethodPost, "/panel/api/nodes/updatePanel", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
		}
		var env hostEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode envelope: %v", err)
		}
		return env
	}

	// Conflicting preserveChannel + explicit dev must be refused before any dispatch.
	for _, bad := range []string{
		fmt.Sprintf(`{"ids":[%d],"preserveChannel":true,"dev":true}`, node.Id),
		fmt.Sprintf(`{"ids":[%d],"preserveChannel":true,"dev":false}`, node.Id),
	} {
		env := postUpdate(bad)
		if env.Success {
			t.Fatalf("conflicting payload %s succeeded, want failure", bad)
		}
		if updateCalls != 0 {
			t.Fatalf("conflicting payload dispatched %d calls, want 0", updateCalls)
		}
	}

	// Omitted dev preserves legacy omission on the wire.
	gotHasDev, gotDevVal = true, true
	env := postUpdate(fmt.Sprintf(`{"ids":[%d]}`, node.Id))
	if !env.Success || gotHasDev {
		t.Fatalf("omitted dev: success=%v hasDev=%v, want success=true hasDev=false", env.Success, gotHasDev)
	}

	// Explicit dev=false sends dev=false (not omitted).
	gotHasDev, gotDevVal = false, true
	env = postUpdate(fmt.Sprintf(`{"ids":[%d],"dev":false}`, node.Id))
	if !env.Success || !gotHasDev || gotDevVal {
		t.Fatalf("explicit dev=false: success=%v hasDev=%v dev=%v, want true/true/false", env.Success, gotHasDev, gotDevVal)
	}

	// Explicit dev=true sends dev=true.
	gotHasDev, gotDevVal = false, false
	env = postUpdate(fmt.Sprintf(`{"ids":[%d],"dev":true}`, node.Id))
	if !env.Success || !gotHasDev || !gotDevVal {
		t.Fatalf("explicit dev=true: success=%v hasDev=%v dev=%v, want true/true/true", env.Success, gotHasDev, gotDevVal)
	}
	var results []service.NodeUpdateResult
	if err := json.Unmarshal(env.Obj, &results); err != nil || len(results) != 1 || !results[0].OK {
		t.Fatalf("results = %+v, err=%v; want 1 OK", results, err)
	}

	// preserveChannel=true routes into live-probe channel validation (rejects unsupported <3.4.1 without dispatching).
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "server/status") {
			_, _ = w.Write([]byte(`{"success":true,"obj":{"panelVersion":"3.4.0"}}`))
			return
		}
		t.Errorf("unexpected update dispatch to unsupported node: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(oldSrv.Close)
	oldHost, oldPort, _ := strings.Cut(strings.TrimPrefix(oldSrv.URL, "http://"), ":")
	oldPortNum, _ := strconv.Atoi(oldPort)
	oldNode := &model.Node{
		Name: "edge-old", Scheme: "http", Address: oldHost, Port: oldPortNum, BasePath: "/",
		ApiToken: "tok", Enable: true, Status: "online", PanelVersion: "3.4.0",
		AllowPrivateAddress: true, TlsVerifyMode: "verify",
	}
	if err := database.GetDB().Create(oldNode).Error; err != nil {
		t.Fatal(err)
	}
	env = postUpdate(fmt.Sprintf(`{"ids":[%d],"preserveChannel":true}`, oldNode.Id))
	if !env.Success {
		t.Fatalf("preserveChannel envelope failed: %+v", env)
	}
	var preserveRes []service.NodeUpdateResult
	if err := json.Unmarshal(env.Obj, &preserveRes); err != nil || len(preserveRes) != 1 || preserveRes[0].OK || !strings.Contains(preserveRes[0].Error, "3.4.1") {
		t.Fatalf("preserveChannel result = %+v, err=%v; want refused <3.4.1", preserveRes, err)
	}
}

func TestGetPanelUpdateInfoInvalidChannelRejected(t *testing.T) {
	newHostTestDB(t)
	engine := gin.New()
	engine.GET("/panel/api/server/getPanelUpdateInfo", (&ServerController{}).getPanelUpdateInfo)

	env := doPanelUpdateReq(t, engine, http.MethodGet, "/panel/api/server/getPanelUpdateInfo?channel=bogus")
	if env.Success {
		t.Fatalf("invalid channel should fail: %+v", env)
	}
}
