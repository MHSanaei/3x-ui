package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Exercise the same JSON endpoints as the inbound editor, including the
// restricted node token. No runtime or tunnel is started in this test.
func TestTsubasaInboundAPI(t *testing.T) {
	engine, auth := newAPIAuthBareTestEngine(t)
	api := engine.Group("/panel/api", auth.checkAPIAuth, auth.enforceTokenScope)
	ib := &InboundController{}
	cc := &ClientController{}
	api.POST("/inbounds/add", ib.addInbound)
	api.GET("/inbounds/get/:id", ib.getInbound)
	api.GET("/inbounds/list", ib.getInbounds)
	api.GET("/inbounds/trafficSnapshot", ib.getTrafficSnapshot)
	api.POST("/inbounds/update/:id", ib.updateInbound)
	api.POST("/inbounds/setEnable/:id", ib.setInboundEnable)
	api.POST("/inbounds/:id/resetTraffic", ib.resetInboundTraffic)
	api.POST("/inbounds/del/:id", ib.delInbound)
	api.POST("/clients/update/:email", cc.update)
	api.POST("/clients/resetTraffic/:email", cc.resetTrafficByEmail)
	api.POST("/clients/lastOnline", cc.lastOnline)
	api.POST("/clients/del/:email", cc.delete)
	const operator = "test-operator-tsubasa"
	const node = "test-node-tsubasa"
	for token, scope := range map[string]string{operator: model.ApiScopeAdmin, node: model.ApiScopeNodeSync} {
		if err := database.GetDB().Create(&model.ApiToken{Name: token, Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: scope}).Error; err != nil {
			t.Fatal(err)
		}
	}

	call := func(token, path string, body any, want bool) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		method := http.MethodPost
		if body == nil {
			method = http.MethodGet
		}
		req := httptest.NewRequest(method, "/panel/api/"+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		engine.ServeHTTP(out, req)
		var response struct {
			Success bool
			Msg     string
			Obj     json.RawMessage
		}
		if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil || out.Code != http.StatusOK || response.Success != want {
			t.Fatalf("%s: HTTP %d, success=%v, message=%q, decode=%v", path, out.Code, response.Success, response.Msg, err)
		}
		return response.Obj
	}

	body := map[string]any{
		"protocol": "tsubasa", "port": 18512, "listen": "0.0.0.0", "enable": false,
		"settings": `{"tunnelAddress":"10.42.0.1/24","clients":[{"email":"alice","password":"fixture-password-one","allowedIPs":["10.42.0.2/32"],"enable":true}]}`,
	}
	t.Setenv("XUI_TSUBASA_BINARY", "")
	call(operator, "inbounds/add", body, false)
	t.Setenv("XUI_TSUBASA_BINARY", "/usr/bin/true")
	if !service.TsubasaAvailable() {
		t.Skip("positive cases need a trusted fixture executable on Linux")
	}
	call(node, "inbounds/add", body, false)
	var created model.Inbound
	if err := json.Unmarshal(call(operator, "inbounds/add", body, true), &created); err != nil || created.Id == 0 {
		t.Fatalf("missing created inbound: %v", err)
	}
	id := strconv.Itoa(created.Id)
	detail := func() (model.Inbound, []model.Client) {
		t.Helper()
		var row model.Inbound
		if err := json.Unmarshal(call(operator, "inbounds/get/"+id, nil, true), &row); err != nil || row.TsubasaRevision == "" {
			t.Fatalf("missing edit revision: %v", err)
		}
		clients, err := service.ParseInboundSettingsClients(row.Settings)
		if err != nil {
			t.Fatal(err)
		}
		return row, clients
	}
	row, clients := detail()
	if row.Enable || len(clients) != 1 || clients[0].SubID == "" {
		t.Fatal("create did not retain disabled state and generate a subscription identity")
	}
	subID := clients[0].SubID
	body["tsubasaRevision"] = row.TsubasaRevision
	body["settings"] = `{"tunnelAddress":"10.45.0.1/24","clients":[{"email":"alice","password":"fixture-password-two","allowedIPs":["10.45.0.2/32"],"enable":true,"expiryTime":4102444800000},{"email":"bob","password":"fixture-password-bob","allowedIPs":["10.45.0.3"],"enable":false}]}`
	call(node, "inbounds/update/"+id, body, false)
	call(operator, "inbounds/update/"+id, body, true)
	call(operator, "inbounds/update/"+id, body, false)
	row, clients = detail()
	if len(clients) != 2 || clients[0].SubID != subID || clients[0].Password != "fixture-password-two" ||
		clients[0].ExpiryTime != 4102444800000 || clients[1].Enable || clients[1].SubID == "" || clients[1].SubID == subID {
		t.Fatal("roster edit lost identity, credentials or lifecycle")
	}
	for _, path := range []string{"inbounds/list", "inbounds/trafficSnapshot"} {
		data := string(call(node, path, nil, true))
		if strings.Contains(data, "fixture-password") || strings.Contains(data, "alice") {
			t.Fatalf("node %s contained a local credential or identity", path)
		}
	}
	if data := string(call(node, "clients/lastOnline", map[string]any{}, true)); strings.Contains(data, "alice") ||
		strings.Contains(data, "bob") {
		t.Fatal("node lastOnline contained a local Tsubasa identity")
	}
	call(node, "clients/update/alice", map[string]any{"enable": false}, false)
	call(node, "clients/del/alice", map[string]any{}, false)
	call(node, "inbounds/del/"+id, map[string]any{}, false)
	call(operator, "clients/update/alice", map[string]any{"limitIp": 1}, false)
	// Node tokens may use these routes for their own replicated inbounds,
	// but must not reset either independent local Tsubasa accounting window.
	db := database.GetDB()
	if err := db.Model(&model.Inbound{}).Where("id = ?", created.Id).Updates(map[string]any{"up": 73, "down": 83}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", created.Id, "alice").Updates(map[string]any{"up": 17, "down": 29}).Error; err != nil {
		t.Fatal(err)
	}
	checkUsage := func(inUp, inDown, clientUp, clientDown int64) {
		t.Helper()
		var inbound model.Inbound
		var traffic xray.ClientTraffic
		if err := db.First(&inbound, created.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("inbound_id = ? AND email = ?", created.Id, "alice").First(&traffic).Error; err != nil {
			t.Fatal(err)
		}
		if inbound.Up != inUp || inbound.Down != inDown || traffic.Up != clientUp || traffic.Down != clientDown {
			t.Fatal("unexpected local usage after scoped reset")
		}
	}
	call(node, "clients/resetTraffic/alice", map[string]any{}, false)
	call(node, "inbounds/"+id+"/resetTraffic", map[string]any{}, false)
	checkUsage(73, 83, 17, 29)
	call(operator, "clients/resetTraffic/alice", map[string]any{}, true)
	checkUsage(73, 83, 0, 0)
	call(operator, "inbounds/"+id+"/resetTraffic", map[string]any{}, true)
	checkUsage(0, 0, 0, 0)
	call(operator, "inbounds/setEnable/"+id, map[string]any{"enable": true}, true)
	row, clients = detail()
	if !row.Enable || len(clients) != 2 || !clients[0].Enable || clients[0].LimitIP != 0 {
		t.Fatal("rejected mutations altered the roster or activation failed")
	}
	body["tsubasaRevision"] = row.TsubasaRevision
	body["settings"] = `{"tunnelAddress":"10.45.0.1/24","clients":[]}`
	call(operator, "inbounds/update/"+id, body, true)
	remaining, err := (&service.InboundService{}).ListClientsForInbound(created.Id)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("clearing the roster left %d linked clients: %v", len(remaining), err)
	}
	call(operator, "inbounds/del/"+id, map[string]any{}, true)
}
