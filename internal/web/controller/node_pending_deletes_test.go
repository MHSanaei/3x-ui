package controller

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestNodePendingDeletesAuthAndValidation(t *testing.T) {
	engine, auth := newAPIAuthTestEngine(t)
	group := engine.Group("/panel/api/nodes", auth.checkAPIAuth, auth.enforceTokenScope)
	NewNodeController(group)

	db := database.GetDB()
	for _, tok := range []struct {
		name  string
		raw   string
		scope string
	}{
		{"admin", "tok-admin", model.ApiScopeAdmin},
		{"monitor", "tok-monitor", model.ApiScopeMonitor},
		{"node-sync", "tok-sync", model.ApiScopeNodeSync},
		{"node-admin", "tok-nadmin", model.ApiScopeNodeAdmin},
	} {
		if err := db.Create(&model.ApiToken{
			Name: tok.name, Token: crypto.HashTokenSHA256(tok.raw), Enabled: true, Scope: tok.scope,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	node := model.Node{
		Name: "edge-offline-disabled", Scheme: "http", Address: "127.0.0.1", Port: 2053, BasePath: "/",
		ApiToken: "secret-node-token", Enable: false, Status: "offline", AllowPrivateAddress: true,
	}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&node).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}

	if err := db.Create(&model.NodePendingClientDelete{
		NodeId:        node.Id,
		Email:         "quarantined@example.test",
		ClientId:      77,
		Generation:    "gen-secret-77",
		Identity:      strings.Repeat("a", 64),
		RemoteVersion: "remote-ver-secret",
		QueuedAt:      1700000000000,
		LastAttemptAt: time.UnixMilli(1700000060000).UnixNano(),
		RecoveryState: "receiver_identity_mismatch",
	}).Error; err != nil {
		t.Fatal(err)
	}

	nodePath := "/panel/api/nodes/pendingDeletes/" + strconv.Itoa(node.Id)
	doReq := func(path, bearer string, headers map[string]string, withMTLS bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if withMTLS {
			req.TLS = &tls.ConnectionState{
				VerifiedChains: [][]*x509.Certificate{{{}}},
			}
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	// 1. Anonymous & bad tokens denied; scoped non-admin tokens and mTLS-only denied even with forged MasterPush.
	if rec := doReq(nodePath, "", nil, false); rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous status = %d, want 404", rec.Code)
	}
	if rec := doReq(nodePath, "wrong-token", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad bearer status = %d, want 401", rec.Code)
	}
	for _, tc := range []struct {
		name     string
		bearer   string
		headers  map[string]string
		withMTLS bool
	}{
		{"monitor", "tok-monitor", nil, false},
		{"node-sync", "tok-sync", nil, false},
		{"node-admin", "tok-nadmin", nil, false},
		{"mtls-only", "", nil, true},
		{"mtls-node-admin", "tok-nadmin", nil, true},
		{"forged-master-push-sync", "tok-sync", map[string]string{wirecodec.MasterPushHeader: "1"}, false},
		{"forged-master-push-monitor", "tok-monitor", map[string]string{wirecodec.MasterPushHeader: "1"}, false},
		{"forged-binding-probe", "tok-sync", map[string]string{wirecodec.MasterPushHeader: "1"}, false},
	} {
		path := nodePath
		if tc.name == "forged-binding-probe" {
			path += "?deleteBinding=1"
		}
		rec := doReq(path, tc.bearer, tc.headers, tc.withMTLS)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s status = %d body=%s, want 403", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 2. Admin token permitted on offline/disabled node with Cache-Control: no-store and no secret leakage.
	rec := doReq(nodePath, "tok-admin", nil, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	bodyStr := rec.Body.String()
	for _, forbidden := range []string{"secret-node-token", "remote-ver-secret", "gen-secret-77", strings.Repeat("a", 16)} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("response leaked secret %q: %s", forbidden, bodyStr)
		}
	}
	var env struct {
		Success bool                           `json:"success"`
		Msg     string                         `json:"msg"`
		Obj     service.NodePendingDeletesPage `json:"obj"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || !env.Success {
		t.Fatalf("decode admin response: err=%v body=%s", err, bodyStr)
	}
	if env.Obj.NodeId != node.Id || len(env.Obj.Items) != 1 || env.Obj.Items[0].Email != "quarantined@example.test" ||
		env.Obj.Summary == nil || env.Obj.Summary.TotalPending != 1 || env.Obj.Summary.CountsByReason.ReceiverIdentityMismatch != 1 {
		t.Fatalf("unexpected admin response payload: %+v", env.Obj)
	}

	// 3. Invalid/absent IDs and malformed pagination return sanitized errors with Cache-Control: no-store
	// and never reflect sensitive cursor values back into the response message.
	sensitiveCursor := "secret-cursor-email@example.test" + strings.Repeat("x", 500)
	for _, tc := range []struct {
		name    string
		path    string
		wantMsg string
	}{
		{"zero_id", "/panel/api/nodes/pendingDeletes/0", "invalid node ID"},
		{"neg_id", "/panel/api/nodes/pendingDeletes/-5", "invalid node ID"},
		{"alpha_id", "/panel/api/nodes/pendingDeletes/abc", "invalid node ID"},
		{"absent_id", "/panel/api/nodes/pendingDeletes/999999", "node not found"},
		{"empty_limit", nodePath + "?limit=", "invalid pagination parameters"},
		{"zero_limit", nodePath + "?limit=0", "invalid pagination parameters"},
		{"neg_limit", nodePath + "?limit=-2", "invalid pagination parameters"},
		{"huge_limit", nodePath + "?limit=101", "invalid pagination parameters"},
		{"bad_limit", nodePath + "?limit=abc", "invalid pagination parameters"},
		{"bad_summary", nodePath + "?includeSummary=notabool", "invalid pagination parameters"},
		{"oversized_cursor", nodePath + "?afterEmail=" + url.QueryEscape(sensitiveCursor), "invalid pagination parameters"},
	} {
		r := doReq(tc.path, "tok-admin", nil, false)
		if r.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s missing Cache-Control: no-store", tc.name)
		}
		var errEnv struct {
			Success bool   `json:"success"`
			Msg     string `json:"msg"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &errEnv); err != nil {
			t.Fatalf("%s decode: %v (%s)", tc.name, err, r.Body.String())
		}
		if errEnv.Success || !strings.Contains(errEnv.Msg, tc.wantMsg) {
			t.Fatalf("%s = (%v, %q), want failure containing %q", tc.name, errEnv.Success, errEnv.Msg, tc.wantMsg)
		}
		if strings.Contains(r.Body.String(), "secret-cursor-email") {
			t.Fatalf("%s reflected raw cursor in error response: %s", tc.name, r.Body.String())
		}
	}
}
