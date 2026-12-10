package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestController_MixedRosterInboundEditPreservesManagedOwnership(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, dbDir+"/x-ui.db")
	engine := gin.New()
	engine.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("provenance-secret"))))
	auth := &APIController{}
	api := engine.Group("/panel/api", auth.checkAPIAuth, auth.enforceTokenScope)
	NewInboundController(api.Group("/inbounds"))
	NewClientController(api.Group("/clients"))

	previous := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(previous) })

	db := database.GetDB()
	const adminTok = "admin-provenance-token"
	const syncTok = "sync-provenance-token"
	const masterGuid = "master-guid-controller-test"
	for _, tok := range []model.ApiToken{
		{Name: "admin", Token: crypto.HashTokenSHA256(adminTok), Enabled: true, Scope: model.ApiScopeAdmin},
		{Name: "sync", Token: crypto.HashTokenSHA256(syncTok), Enabled: true, Scope: model.ApiScopeNodeSync},
	} {
		if err := db.Create(&tok).Error; err != nil {
			t.Fatal(err)
		}
	}

	ib := &model.Inbound{
		UserId: 1, Remark: "mixed-orig", Enable: true, Listen: "127.0.0.1",
		Port: 19451, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"none"}`, Tag: "in-19451-tcp",
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}

	doJSON := func(method, path, token string, masterPush bool, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if masterPush {
			req.Header.Set(wirecodec.MasterPushHeader, "1")
			req.Header.Set(wirecodec.MasterGuidHeader, masterGuid)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
			t.Fatalf("%s %s failed (%d): %s", method, path, w.Code, w.Body.String())
		}
		return w
	}

	now := time.Now().UnixMilli()
	// Seed mixed roster: two master-managed clients + one local operator client.
	for _, em := range []string{"managed-keep@example.test", "managed-edit@example.test"} {
		doJSON(http.MethodPost, "/panel/api/clients/add", syncTok, true, map[string]any{
			"client":     map[string]any{"email": em, "subId": "sub-" + em, "enable": true, "created_at": now - 1000},
			"inboundIds": []int{ib.Id},
		})
	}
	doJSON(http.MethodPost, "/panel/api/clients/add", adminTok, false, map[string]any{
		"client":     map[string]any{"email": "local-only@example.test", "subId": "sub-local-only", "enable": true},
		"inboundIds": []int{ib.Id},
	})

	// Remark-only inbound update by local admin must NOT claim untouched managed clients.
	var storedIb model.Inbound
	if err := db.First(&storedIb, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"remark":         {"mixed-renamed"},
		"enable":         {"true"},
		"listen":         {storedIb.Listen},
		"port":           {strconv.Itoa(storedIb.Port)},
		"protocol":       {string(storedIb.Protocol)},
		"settings":       {storedIb.Settings},
		"streamSettings": {storedIb.StreamSettings},
		"sniffing":       {storedIb.Sniffing},
		"tag":            {storedIb.Tag},
	}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/inbounds/update/"+strconv.Itoa(ib.Id), strings.NewReader(form.Encode()))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("inbound update failed (%d): %s", w.Code, w.Body.String())
	}

	for _, em := range []string{"managed-keep@example.test", "managed-edit@example.test"} {
		rec, err := (&service.ClientService{}).GetRecordByEmail(db, em)
		if err != nil {
			t.Fatal(err)
		}
		if rec.ReplicaOwnerGuid != masterGuid || rec.ReplicaProvenance != model.ClientReplicaProvenanceMaster {
			t.Fatalf("remark-only inbound edit stripped %s ownership: (%q, %q)", em, rec.ReplicaOwnerGuid, rec.ReplicaProvenance)
		}
	}

	// Targeted operator update on managed-edit claims ONLY managed-edit, preserving managed-keep.
	doJSON(http.MethodPost, "/panel/api/clients/update/managed-edit@example.test", adminTok, false, map[string]any{
		"email": "managed-edit@example.test", "comment": "claimed-by-local", "enable": true,
	})
	keepRec, _ := (&service.ClientService{}).GetRecordByEmail(db, "managed-keep@example.test")
	editRec, _ := (&service.ClientService{}).GetRecordByEmail(db, "managed-edit@example.test")
	if keepRec.ReplicaOwnerGuid != masterGuid {
		t.Fatalf("managed-keep lost owner after sibling edit: %q", keepRec.ReplicaOwnerGuid)
	}
	if editRec.ReplicaOwnerGuid != "" || editRec.ReplicaProvenance != model.ClientReplicaProvenanceLocalClaimed {
		t.Fatalf("managed-edit provenance = (%q, %q), want ('', local_claimed)", editRec.ReplicaOwnerGuid, editRec.ReplicaProvenance)
	}

	// Detach all three so unattachedAudit has multiple rows; check page 1 vs page 2 summary default.
	for _, em := range []string{"managed-keep@example.test", "managed-edit@example.test", "local-only@example.test"} {
		doJSON(http.MethodPost, "/panel/api/clients/"+em+"/detach", syncTok, true, map[string]any{"inboundIds": []int{ib.Id}})
	}
	p1 := doJSON(http.MethodGet, "/panel/api/clients/unattachedAudit?limit=2", adminTok, false, nil)
	if !strings.Contains(p1.Body.String(), `"summary"`) {
		t.Fatalf("page 1 missing default summary: %s", p1.Body.String())
	}
	p2 := doJSON(http.MethodGet, "/panel/api/clients/unattachedAudit?afterId=1&limit=2", adminTok, false, nil)
	if strings.Contains(p2.Body.String(), `"summary"`) {
		t.Fatalf("page 2 should omit summary by default: %s", p2.Body.String())
	}
}
