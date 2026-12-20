package controller

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

func TestNodeTrafficSnapshotScopeAndRevision(t *testing.T) {
	router, api := newAPIAuthTestEngine(t)
	NewInboundController(router.Group("/base/panel/api/inbounds", api.checkAPIAuth, api.enforceTokenScope))
	mtls := httptest.NewRequest(http.MethodGet, "/base/panel/api/inbounds/trafficSnapshot", nil)
	mtls.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}
	mtlsResult := httptest.NewRecorder()
	router.ServeHTTP(mtlsResult, mtls)
	if mtlsResult.Code != http.StatusOK {
		t.Fatalf("verified mTLS snapshot rejected: %d %s", mtlsResult.Code, mtlsResult.Body)
	}
	unauthenticated := httptest.NewRecorder()
	router.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, "/base/panel/api/inbounds/trafficSnapshot", nil))
	if unauthenticated.Code != http.StatusNotFound {
		t.Fatalf("unauthenticated snapshot exposed: %d", unauthenticated.Code)
	}

	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin, model.ApiScopeMonitor} {
		if err := database.GetDB().Create(&model.ApiToken{Name: scope, Token: crypto.HashTokenSHA256(scope), Enabled: true, Scope: scope}).Error; err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodGet, "/base/panel/api/inbounds/trafficSnapshot", nil)
		request.Header.Set("Authorization", "Bearer "+scope)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if scope == model.ApiScopeMonitor {
			if response.Code != http.StatusForbidden {
				t.Fatalf("monitor status=%d", response.Code)
			}
			continue
		}
		if response.Code != http.StatusOK {
			t.Fatalf("scope %s rejected: %d %s", scope, response.Code, response.Body)
		}
		var env struct {
			Success bool `json:"success"`
			Obj     struct {
				Version   int             `json:"version"`
				Revision  string          `json:"revision"`
				Structure json.RawMessage `json:"structure"`
			} `json:"obj"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if !env.Success || env.Obj.Version != 1 || len(env.Obj.Revision) != 64 || len(env.Obj.Structure) == 0 {
			t.Fatalf("invalid first snapshot: %s", response.Body)
		}
	}
}

// Verify split structure manifest and bounded part HTTP contract across JSON and Protobuf (#7646).
func TestNodeTrafficSnapshotPartHTTPContract(t *testing.T) {
	router, api := newAPIAuthTestEngine(t)
	NewInboundController(router.Group("/base/panel/api/inbounds", api.checkAPIAuth, api.enforceTokenScope))
	db := database.GetDB()
	if err := db.Create(&model.ApiToken{Name: "sync", Token: crypto.HashTokenSHA256("sync-tok"), Enabled: true, Scope: model.ApiScopeNodeSync}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ApiToken{Name: "mon", Token: crypto.HashTokenSHA256("mon-tok"), Enabled: true, Scope: model.ApiScopeMonitor}).Error; err != nil {
		t.Fatal(err)
	}
	ib := &model.Inbound{UserId: 1, Tag: "http-part-1", Enable: true, Port: 46301, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	otherUserIb := &model.Inbound{UserId: 2, Tag: "http-part-other", Enable: true, Port: 46302, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(otherUserIb).Error; err != nil {
		t.Fatal(err)
	}

	doReq := func(rawQuery, token, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/base/panel/api/inbounds/trafficSnapshot?"+rawQuery, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Auth and monitor scope checks apply identically to part requests.
	if rec := doReq(fmt.Sprintf("structurePart=%d&partToken=%s", ib.Id, strings.Repeat("a", 64)), "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unauthenticated part status = %d, want 404", rec.Code)
	}
	if rec := doReq(fmt.Sprintf("structurePart=%d&partToken=%s", ib.Id, strings.Repeat("a", 64)), "mon-tok", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("monitor part status = %d, want 403", rec.Code)
	}

	// Reject unknown structureMode and malformed or mixed part parameters with HTTP 400.
	badQueries := []string{
		"structureMode=unknown",
		"structurePart=",
		"structurePart=0&partToken=" + strings.Repeat("a", 64),
		"structurePart=abc&partToken=" + strings.Repeat("a", 64),
		fmt.Sprintf("structurePart=+1&partToken=%s", strings.Repeat("a", 64)),
		fmt.Sprintf("structurePart=%d", ib.Id),
		fmt.Sprintf("structurePart=%d&partToken=not-hex", ib.Id),
		fmt.Sprintf("structurePart=%d&partToken=%s&structureMode=parts-v1", ib.Id, strings.Repeat("a", 64)),
		fmt.Sprintf("structurePart=%d&partToken=%s&revision=abc", ib.Id, strings.Repeat("a", 64)),
		fmt.Sprintf("structurePart=%d&partToken=%s&structureRevision=0", ib.Id, strings.Repeat("a", 64)),
		fmt.Sprintf("structurePart=%d&partToken=%s&omitLastOnline=1", ib.Id, strings.Repeat("a", 64)),
	}
	for _, q := range badQueries {
		if rec := doReq(q, "sync-tok", ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("query %q status = %d, want 400 (%s)", q, rec.Code, rec.Body.String())
		}
	}

	// Fetch split manifest and validate refs-only JSON structure.
	manifestRec := doReq("structureMode=parts-v1&omitLastOnline=1", "sync-tok", "")
	if manifestRec.Code != http.StatusOK {
		t.Fatalf("manifest status = %d: %s", manifestRec.Code, manifestRec.Body.String())
	}
	var manifestEnv struct {
		Success bool `json:"success"`
		Obj     struct {
			Structure struct {
				Inbounds    json.RawMessage `json:"inbounds"`
				InboundRefs []struct {
					ID    int    `json:"id"`
					Token string `json:"token"`
				} `json:"inboundRefs"`
			} `json:"structure"`
		} `json:"obj"`
	}
	if err := json.Unmarshal(manifestRec.Body.Bytes(), &manifestEnv); err != nil {
		t.Fatal(err)
	}
	if !manifestEnv.Success || len(manifestEnv.Obj.Structure.Inbounds) != 0 || len(manifestEnv.Obj.Structure.InboundRefs) != 1 {
		t.Fatalf("unexpected split manifest: %s", manifestRec.Body.String())
	}
	ref := manifestEnv.Obj.Structure.InboundRefs[0]
	if ref.ID != ib.Id || len(ref.Token) != 64 {
		t.Fatalf("unexpected ref: %+v", ref)
	}

	// Valid part fetch in JSON and Protobuf echoes Cache-Control: no-store and X-3x-Snapshot-Part-Token.
	partQuery := fmt.Sprintf("structurePart=%d&partToken=%s", ref.ID, ref.Token)
	partJSON := doReq(partQuery, "sync-tok", "")
	if partJSON.Code != http.StatusOK || partJSON.Header().Get("Cache-Control") != "no-store" || partJSON.Header().Get(wirecodec.SnapshotPartTokenHeader) != ref.Token {
		t.Fatalf("part JSON status=%d cache=%q token=%q", partJSON.Code, partJSON.Header().Get("Cache-Control"), partJSON.Header().Get(wirecodec.SnapshotPartTokenHeader))
	}
	if strings.Contains(partJSON.Body.String(), `"clientStats":[`) {
		t.Fatalf("part JSON unexpectedly embedded clientStats: %s", partJSON.Body.String())
	}
	partPB := doReq(partQuery, "sync-tok", wirecodec.MediaTypeProtobuf)
	if partPB.Code != http.StatusOK || !wirecodec.IsProtobufMediaType(partPB.Header().Get("Content-Type")) || partPB.Header().Get(wirecodec.SnapshotPartTokenHeader) != ref.Token {
		t.Fatalf("part PB status=%d ct=%q token=%q", partPB.Code, partPB.Header().Get("Content-Type"), partPB.Header().Get(wirecodec.SnapshotPartTokenHeader))
	}
	if nodepb.HasSingularInboundStats(partPB.Body.Bytes()) {
		t.Fatal("part PB unexpectedly populated client_stats")
	}
	pbEnv, err := nodepb.UnmarshalEnvelopeBounded(partPB.Body.Bytes(), nodepb.DefaultEnvelopeLimits)
	if err != nil || !pbEnv.Success || pbEnv.GetInbound() == nil || pbEnv.GetInbound().Id != int64(ib.Id) {
		t.Fatalf("part PB envelope = %+v (%v)", pbEnv, err)
	}

	// Cross-user inbound ID is invisible and rejected as stale.
	if rec := doReq(fmt.Sprintf("structurePart=%d&partToken=%s", otherUserIb.Id, ref.Token), "sync-tok", ""); rec.Code != http.StatusConflict {
		t.Fatalf("cross-user part status = %d, want 409", rec.Code)
	}

	// Structural edit invalidates part token with HTTP 409 SNAPSHOT_PART_STALE in JSON and Protobuf.
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("remark", "edited").Error; err != nil {
		t.Fatal(err)
	}
	staleJSON := doReq(partQuery, "sync-tok", "")
	var errBody struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
	}
	if staleJSON.Code != http.StatusConflict || json.Unmarshal(staleJSON.Body.Bytes(), &errBody) != nil || errBody.Code != wirecodec.SnapshotPartStaleCode {
		t.Fatalf("stale JSON = %d %s", staleJSON.Code, staleJSON.Body.String())
	}
	stalePB := doReq(partQuery, "sync-tok", wirecodec.MediaTypeProtobuf)
	stalePBEnv, err := nodepb.UnmarshalEnvelopeBounded(stalePB.Body.Bytes(), nodepb.DefaultEnvelopeLimits)
	if stalePB.Code != http.StatusConflict || err != nil || stalePBEnv.Code != wirecodec.SnapshotPartStaleCode {
		t.Fatalf("stale PB = %d %+v (%v)", stalePB.Code, stalePBEnv, err)
	}
}
