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
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"

	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/proto"
)

func TestNodeControllerUpdatePanelContracts(t *testing.T) {
	for _, protoMode := range []bool{false, true} {
		wireName := "form"
		if protoMode {
			wireName = "protobuf"
		}
		t.Run(wireName, func(t *testing.T) {
			newHostTestDB(t)
			mgr := runtime.NewManager(runtime.LocalDeps{})
			runtime.SetManager(mgr)
			t.Cleanup(func() { runtime.SetManager(nil) })

			var mu sync.Mutex
			var gotHasDev, gotDevVal, gotProto bool
			var updateCalls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if protoMode {
					w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
				}
				if strings.HasSuffix(r.URL.Path, "server/getWebCertFiles") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"success":true,"obj":{}}`))
					return
				}
				if strings.HasSuffix(r.URL.Path, "server/status") {
					if wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
						w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
						wire, _ := proto.Marshal(&nodepb.Envelope{
							Success: true,
							Obj: &nodepb.Envelope_ServerStatus{
								ServerStatus: &nodepb.ServerStatusResponse{
									Status: &nodepb.ServerStatus{PanelVersion: "dev+11111111", PanelGuid: "guid-dev"},
								},
							},
						})
						_, _ = w.Write(wire)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"success":true,"obj":{"panelVersion":"dev+11111111","panelGuid":"guid-dev"}}`))
					return
				}
				if strings.HasSuffix(r.URL.Path, "server/updatePanel") {
					mu.Lock()
					updateCalls++
					gotHasDev = false
					gotDevVal = false
					gotProto = wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type"))
					if gotProto {
						var pbReq nodepb.UpdatePanelRequest
						if err := proto.Unmarshal(raw, &pbReq); err == nil && pbReq.Dev != nil {
							gotHasDev = true
							gotDevVal = *pbReq.Dev
						}
					} else if len(raw) > 0 {
						if vals, err := url.ParseQuery(string(raw)); err == nil && vals.Has("dev") {
							gotHasDev = true
							gotDevVal = vals.Get("dev") == "true"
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
				Name: "edge-1", Scheme: "http", Address: host, Port: portNum, BasePath: "/",
				Guid: "guid-dev", ApiToken: "tok", Enable: true, Status: "online", PanelVersion: "dev+11111111",
				AllowPrivateAddress: true, TlsVerifyMode: "verify",
			}
			if err := database.GetDB().Create(node).Error; err != nil {
				t.Fatal(err)
			}
			if protoMode {
				remote, err := mgr.RemoteFor(node)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := remote.GetWebCertFiles(t.Context()); err != nil {
					t.Fatal(err)
				}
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

			// Invalid channel or conflicting channel+dev must be refused before any dispatch.
			for _, bad := range []string{
				fmt.Sprintf(`{"ids":[%d],"channel":"bogus"}`, node.Id),
				fmt.Sprintf(`{"ids":[%d],"channel":"preserve","dev":true}`, node.Id),
				fmt.Sprintf(`{"ids":[%d],"channel":"preserve","dev":false}`, node.Id),
				fmt.Sprintf(`{"ids":[%d],"channel":"stable","dev":false}`, node.Id),
				fmt.Sprintf(`{"ids":[%d],"channel":"dev","dev":true}`, node.Id),
			} {
				env := postUpdate(bad)
				if env.Success {
					t.Fatalf("invalid/conflicting payload %s succeeded, want failure", bad)
				}
				if updateCalls != 0 {
					t.Fatalf("invalid/conflicting payload dispatched %d calls, want 0", updateCalls)
				}
			}

			// Legacy contract: omitted, null, or false dev retains omission (does not downgrade dev nodes).
			for _, legacyOmit := range []string{
				fmt.Sprintf(`{"ids":[%d]}`, node.Id),
				fmt.Sprintf(`{"ids":[%d],"dev":null}`, node.Id),
				fmt.Sprintf(`{"ids":[%d],"dev":false}`, node.Id),
			} {
				env := postUpdate(legacyOmit)
				if !env.Success || gotHasDev {
					t.Fatalf("legacy payload %s: success=%v hasDev=%v, want success=true hasDev=false", legacyOmit, env.Success, gotHasDev)
				}
			}

			// Legacy dev=true continues sending explicit dev=true.
			env := postUpdate(fmt.Sprintf(`{"ids":[%d],"dev":true}`, node.Id))
			if !env.Success || !gotHasDev || !gotDevVal || gotProto != protoMode {
				t.Fatalf("legacy dev=true: success=%v hasDev=%v dev=%v proto=%v", env.Success, gotHasDev, gotDevVal, gotProto)
			}

			// New channel="stable" sends explicit dev=false (distinct from legacy omission).
			env = postUpdate(fmt.Sprintf(`{"ids":[%d],"channel":"stable"}`, node.Id))
			if !env.Success || !gotHasDev || gotDevVal || gotProto != protoMode {
				t.Fatalf("channel=stable: success=%v hasDev=%v dev=%v proto=%v", env.Success, gotHasDev, gotDevVal, gotProto)
			}

			// New channel="dev" sends explicit dev=true.
			env = postUpdate(fmt.Sprintf(`{"ids":[%d],"channel":"dev"}`, node.Id))
			if !env.Success || !gotHasDev || !gotDevVal || gotProto != protoMode {
				t.Fatalf("channel=dev: success=%v hasDev=%v dev=%v proto=%v", env.Success, gotHasDev, gotDevVal, gotProto)
			}

			// New channel="preserve" on a dev node dispatches explicit dev=true without GitHub dependency.
			env = postUpdate(fmt.Sprintf(`{"ids":[%d],"channel":"preserve"}`, node.Id))
			if !env.Success || !gotHasDev || !gotDevVal || gotProto != protoMode {
				t.Fatalf("channel=preserve on dev node: success=%v hasDev=%v dev=%v proto=%v", env.Success, gotHasDev, gotDevVal, gotProto)
			}
			var results []service.NodeUpdateResult
			if err := json.Unmarshal(env.Obj, &results); err != nil || len(results) != 1 || !results[0].OK {
				t.Fatalf("results = %+v, err=%v; want 1 OK", results, err)
			}

			// New channel modes (preserve, stable, dev) refuse unsupported historic 3.4.0 receivers.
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
			for _, ch := range []string{"preserve", "stable", "dev"} {
				env = postUpdate(fmt.Sprintf(`{"ids":[%d],"channel":%q}`, oldNode.Id, ch))
				if !env.Success {
					t.Fatalf("channel=%s envelope failed: %+v", ch, env)
				}
				var res []service.NodeUpdateResult
				if err := json.Unmarshal(env.Obj, &res); err != nil || len(res) != 1 || res[0].OK || !strings.Contains(res[0].Error, "3.4.1") {
					t.Fatalf("channel=%s result = %+v, err=%v; want refused <3.4.1", ch, res, err)
				}
			}
		})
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
