package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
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
